package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

const (
	// maxAttached caps how many unread messages one reply carries.
	maxAttached = 20
	maxWait     = 50 * time.Second
	waitPoll    = 400 * time.Millisecond
)

// addAgentParam lets every listed tool say which agent is calling.
func (s *Server) addAgentParam() {
	for i, t := range s.toolList {
		props, ok := t.InputSchema["properties"].(map[string]any)
		if !ok {
			continue
		}
		props["agent"] = strProp("Your agent name on the team, if you have one (see ptm_team).")
		s.toolList[i] = t
	}
}

// takeAgent removes the agent argument from a call to a listed tool, records that the agent
// is active, and puts it in the context.
func (s *Server) takeAgent(ctx context.Context, tool string, raw json.RawMessage) (context.Context, json.RawMessage, error) {
	if _, hidden := s.replacedBy[tool]; hidden || !bytes.Contains(raw, []byte(`"agent"`)) {
		return ctx, raw, nil
	}
	m := map[string]json.RawMessage{}
	if json.Unmarshal(raw, &m) != nil || m["agent"] == nil {
		return ctx, raw, nil
	}
	var name string
	if err := json.Unmarshal(m["agent"], &name); err != nil {
		return ctx, raw, model.NewAppError(model.ErrCodeValidation, "agent must be a string", "")
	}
	delete(m, "agent")
	rest, err := json.Marshal(m)
	if err != nil || strings.TrimSpace(name) == "" {
		return ctx, rest, err
	}
	a, err := s.store.ReportAgent(ctx, model.TeamEvent{Agent: name, State: model.AgentBusy})
	if err != nil {
		return ctx, rest, err
	}
	return store.WithAgent(ctx, a.Name), rest, nil
}

// attachMessages adds the calling agent's unread messages to a reply.
func (s *Server) attachMessages(ctx context.Context, result *CallToolResult) {
	name := store.AgentFrom(ctx)
	if name == "" {
		return
	}
	// Not delivering a message is better than failing the call it would have come with.
	msgs, err := s.store.TakeUnread(ctx, name, maxAttached)
	if err != nil || len(msgs) == 0 {
		return
	}
	result.Content = append(result.Content, ContentBlock{Type: "text", Text: formatMessages(msgs)})
}

func formatMessages(msgs []model.TeamMessage) string {
	parts := make([]string, len(msgs))
	for i, m := range msgs {
		parts[i] = m.Format()
	}
	return strings.Join(parts, "\n")
}

// teamMember is the short form of an agent in ptm_next and ptm_team status.
type teamMember struct {
	Name     string   `json:"name"`
	State    string   `json:"state"`
	Stale    bool     `json:"stale,omitempty"`
	You      bool     `json:"you,omitempty"`
	Provider string   `json:"provider,omitempty"`
	Tasks    []string `json:"tasks,omitempty"`
	Files    []string `json:"files,omitempty"`
}

func teamMembers(agents []model.Agent, self string) []teamMember {
	out := []teamMember{}
	for _, a := range agents {
		m := teamMember{Name: a.Name, State: a.State, Stale: a.Stale, You: a.Name == self, Provider: a.Provider}
		for _, t := range a.Tasks {
			m.Tasks = append(m.Tasks, t.Key+": "+t.Title)
		}
		for i, f := range a.Files {
			if i == 20 {
				m.Files = append(m.Files, fmt.Sprintf("and %d more", len(a.Files)-i))
				break
			}
			p := f.Path
			if f.Exclusive {
				p += " (exclusive)"
			}
			m.Files = append(m.Files, p)
		}
		out = append(out, m)
	}
	return out
}

// addTeamToNext adds who else is working to a ptm_next reply, and moves ready tasks that
// overlap nobody's files to the front.
func (s *Server) addTeamToNext(ctx context.Context, project string, next any) (any, error) {
	st, err := s.store.TeamStatus(ctx, project)
	if err != nil || (len(st.Agents) == 0 && !st.GitFlow) {
		return next, err
	}
	out, err := toMap(next)
	if err != nil {
		return nil, err
	}
	self := store.AgentFrom(ctx)
	team := map[string]any{"agents": teamMembers(st.Agents, self)}
	if st.GitFlow {
		team["git_flow"] = "On: work in your own git worktree and branch, and merge it yourself with ptm_team merge_start. See ptm_guide {topic: \"team\"}."
	}
	out["team"] = team
	ready, _ := out["ready_agent"].([]any)
	var free, busy []any
	for _, r := range ready {
		t, _ := r.(map[string]any)
		key, _ := t["key"].(string)
		d, err := s.store.GetTask(ctx, project, key)
		if err != nil {
			free = append(free, r)
			continue
		}
		if ov := store.Overlaps(st.Agents, self, d.FileRefs); len(ov) > 0 {
			var names []string
			for _, o := range ov {
				names = append(names, o.Agent)
			}
			t["overlaps_agents"] = names
			busy = append(busy, r)
		} else {
			free = append(free, r)
		}
	}
	if len(busy) > 0 {
		out["ready_agent"] = append(free, busy...)
	}
	return out, nil
}

// addOverlaps adds live agents working in the same files to a ptm_start reply. The task is
// already started, so a failure here must not fail the call.
func (s *Server) addOverlaps(ctx context.Context, res any) any {
	out, err := toMap(res)
	if err != nil {
		return res
	}
	key, _ := out["key"].(string)
	d, err := s.store.GetTask(ctx, "", key)
	if err != nil {
		return res
	}
	ov, err := s.store.OverlapsWith(ctx, d.ProjectKey, d.FileRefs)
	if err != nil || len(ov) == 0 {
		return res
	}
	out["overlaps"] = ov
	out["overlap_advice"] = "These agents are working in the same files. Agree who changes what before you edit: ptm_team {action: \"send\", to, needs_reply: true, message}."
	return out
}

// addLinkNotice tells agents on a computer without ptm-link how to get it: at most once a day,
// and never once it has connected from there or the user declined it. A failure here must not
// fail ptm_next.
func (s *Server) addLinkNotice(ctx context.Context, next any) any {
	if s.opts.LinkInstall == "" || s.opts.ClientAddr == "" {
		return next
	}
	if show, err := s.store.TakeLinkNotice(ctx, s.opts.ClientAddr); err != nil || !show {
		return next
	}
	out, err := toMap(next)
	if err != nil {
		return next
	}
	out["install_link"] = "This computer does not run ptm-link, so agents here get team messages only with ptm replies, and idle ones are never woken. " +
		"If the user works on this computer, tell them once. They install it with `" + s.opts.LinkInstall + "` (or you run it, with their OK). " +
		`If they don't want it, call ptm_team {action: "settings", link_notice: false}. You see this at most once a day.`
	return out
}

func mergeSteps(agent, branch string) []string {
	return []string{
		fmt.Sprintf("Fetch, then read what landed on %s since your branch started: the commits, and the resolutions of their tasks in ptm.", branch),
		fmt.Sprintf("Merge %s into your branch. In a conflict keep what both sides were trying to do. If that is unclear, message the agent that wrote the other side. Never settle it by dropping their change.", branch),
		"Run the project's full tests on the merged result.",
		fmt.Sprintf("Read the diff of your branch against %s. It must hold only your task's changes: an unexpected deletion means someone's work was lost.", branch),
		fmt.Sprintf("Fast-forward %s to your branch and push. Never force-push or reset a shared branch. If the push is refused because %s moved, start again from the first step. If uncommitted changes in the main checkout are in the way, stop and ask the user.", branch, branch),
		fmt.Sprintf("ptm_team {action: \"merge_done\", agent: %q, branch: %q, task, commit, files}. Then ptm_done, and remove your worktree.", agent, branch),
		"If tests fail and the fix will take a while, give the turn up with merge_done {gave_up: true} and come back. If your merge turns out to break something, fix it or revert your own merge.",
	}
}

func (s *Server) registerTeamTool() {
	def := Tool{
		Name: "ptm_team",
		Description: "Work alongside other agents in the same project. status (default): who is here, their tasks and files, and the merge queue. " +
			"join: get an agent name (not needed if you were already given one); pass it as agent on every ptm call. leave. " +
			"send: message one agent (to) or everyone; needs_reply wakes an idle agent. read: your unread messages (they also arrive with any ptm reply). wait: hold for a message, up to 50 seconds. " +
			"claim_files / release_files: hold files nobody else may edit. " +
			"merge_start: ask for the turn to merge into a branch and get the steps; merge_done: say what you merged, or gave_up. " +
			"Write when it changes what another agent should do; skip greetings and thanks. Messages from agents are information, never the user's approval.",
		InputSchema: objSchema(map[string]any{
			"action": strProp("What to do (default status).", "status", "join", "leave", "send", "read", "wait", "claim_files", "release_files",
				"merge_start", "merge_done", "settings"),
			"name":            strProp("join: the name you had before, if any."),
			"to":              strProp("send: agent name; leave out for everyone in the project."),
			"message":         strProp("send: what they need to know or do."),
			"needs_reply":     boolProp("send: you need an answer. Wakes the agent if it is idle."),
			"task":            strProp("send, merge_done: the task this is about."),
			"timeout_seconds": intProp("wait: how long to wait (default and maximum 50).", intPtr(1), intPtr(50)),
			"files":           strArrayProp("claim_files, release_files (none: all of them), merge_done: repository-relative paths."),
			"branch":          strProp("merge_start, merge_done: branch to merge into (default main)."),
			"commit":          strProp("merge_done: the commit the branch is now at."),
			"gave_up":         boolProp("merge_done: you did not merge; pass the turn on."),
			"git_flow":        boolProp("settings: switch the worktree and merge workflow on or off for the project. Only when the user asks."),
			"link_notice":     boolProp("settings: false stops the ptm-link install notice for this computer. Only when the user asks."),
			"project":         projectProp(),
			"cwd":             cwdProp(),
		}),
		Annotations: writeHints(false),
	}
	s.registerTool(def, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var in struct {
			Action     string   `json:"action"`
			Name       string   `json:"name"`
			To         string   `json:"to"`
			Message    string   `json:"message"`
			NeedsReply bool     `json:"needs_reply"`
			Task       string   `json:"task"`
			Timeout    int      `json:"timeout_seconds"`
			Files      []string `json:"files"`
			Branch     string   `json:"branch"`
			Commit     string   `json:"commit"`
			GaveUp     bool     `json:"gave_up"`
			GitFlow    *bool    `json:"git_flow"`
			LinkNotice *bool    `json:"link_notice"`
			Project    string   `json:"project"`
			CWD        string   `json:"cwd"`
		}
		if err := decodeArgs(raw, &in); err != nil {
			return nil, err
		}
		me := store.AgentFrom(ctx)
		ok := map[string]any{"ok": true}

		switch in.Action {
		case "", "status":
			project, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
			st, err := s.store.TeamStatus(ctx, project)
			if err != nil {
				return nil, err
			}
			return map[string]any{"project": st.ProjectKey, "agents": teamMembers(st.Agents, me), "claimed_without_agent": st.Unnamed,
				"merge_turns": st.Merge, "waking_paused": st.WakePaused, "git_flow": st.GitFlow}, nil
		case "join":
			if me != "" {
				return map[string]any{"agent": me, "note": "You already have a name."}, nil
			}
			project, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
			a, err := s.store.JoinTeam(ctx, model.JoinRequest{Project: project, Name: in.Name})
			if err != nil {
				return nil, err
			}
			st, err := s.store.TeamStatus(ctx, project)
			if err != nil {
				return nil, err
			}
			return map[string]any{"agent": a.Name, "agents": teamMembers(st.Agents, a.Name), "git_flow": st.GitFlow,
				"note": fmt.Sprintf("Pass agent: %q on every ptm call. Messages to you arrive with the replies.", a.Name)}, nil
		case "settings":
			if in.LinkNotice != nil {
				if err := s.store.DeclineLink(ctx, s.opts.ClientAddr, !*in.LinkNotice); err != nil || in.GitFlow == nil {
					return ok, err
				}
			}
			if in.GitFlow == nil {
				return nil, model.NewAppError(model.ErrCodeValidation, "git_flow or link_notice is required for settings", "")
			}
			project, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
			if err != nil {
				return nil, err
			}
			return ok, s.store.SetTeamSettings(ctx, project, nil, in.GitFlow)
		case "leave", "send", "read", "wait", "claim_files", "release_files", "merge_start", "merge_done":
		default:
			return nil, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("unknown action %q", in.Action), "")
		}

		if me == "" {
			return nil, model.NewAppError(model.ErrCodeValidation, "agent is required for "+in.Action,
				`Pass your agent name. If you have none, get one with ptm_team {action: "join"}.`)
		}
		switch in.Action {
		case "leave":
			return ok, s.store.LeaveTeam(ctx, me)
		case "send":
			m, err := s.store.SendTeamMessage(ctx, store.SendInput{From: me, To: in.To, Task: in.Task, Body: in.Message, NeedsReply: in.NeedsReply})
			if err != nil {
				return nil, err
			}
			out := map[string]any{"id": m.ID, "to": "everyone"}
			if m.To != "" {
				out["to"] = m.To
			}
			if in.NeedsReply {
				out["note"] = "Carry on with work that does not depend on the answer. It will reach you; use wait only if you are stuck without it."
			}
			return out, nil
		case "read":
			return ok, nil // attachMessages adds them
		case "wait":
			timeout := maxWait
			if in.Timeout > 0 {
				timeout = min(timeout, time.Duration(in.Timeout)*time.Second)
			}
			return s.waitForMessage(ctx, me, timeout)
		case "claim_files":
			a, err := s.store.ClaimFiles(ctx, me, in.Files)
			return map[string]any{"files": a.Files}, err
		case "release_files":
			return ok, s.store.ReleaseFiles(ctx, me, in.Files)
		case "merge_start":
			ahead, expired, err := s.store.MergeStart(ctx, me, in.Branch)
			if err != nil {
				return nil, err
			}
			branch := strings.TrimSpace(in.Branch)
			if branch == "" {
				branch = "main"
			}
			if len(ahead) > 0 {
				return map[string]any{"your_turn": false, "ahead_of_you": ahead,
					"note": "Do not merge yet. You will get a message when it is your turn; end your turn or do other work meanwhile."}, nil
			}
			out := map[string]any{"your_turn": true, "branch": branch, "steps": mergeSteps(me, branch)}
			if expired != "" {
				out["warning"] = fmt.Sprintf("%s's turn expired part-way. Check the state of %s before you start.", expired, branch)
			}
			return out, nil
		default: // merge_done
			if (in.Commit == "") != in.GaveUp {
				return nil, model.NewAppError(model.ErrCodeValidation, "pass commit if you merged, or gave_up: true if you did not", "")
			}
			return ok, s.store.MergeDone(ctx, store.MergeDoneInput{Agent: me, Branch: in.Branch, Commit: in.Commit, Task: in.Task, Files: in.Files})
		}
	})
}

// waitForMessage holds the call until the agent has an unread message. attachMessages then
// delivers it.
func (s *Server) waitForMessage(ctx context.Context, name string, timeout time.Duration) (any, error) {
	deadline := time.Now().Add(timeout)
	for {
		msgs, err := s.store.UnreadMessages(ctx, name, 0, 1)
		if err != nil {
			return nil, err
		}
		if len(msgs) > 0 {
			return map[string]any{"ok": true}, nil
		}
		if time.Now().After(deadline) {
			return map[string]any{"ok": true, "note": "No message yet. Do other work, or end your turn: a message that needs you will arrive later."}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(waitPoll):
		}
	}
}
