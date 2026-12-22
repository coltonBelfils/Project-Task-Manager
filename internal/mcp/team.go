package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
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
		props["agent"] = strProp("Your team agent name, if any.")
		s.toolList[i] = t
	}
}

// takeAgent removes the agent argument from a call to a tool, records that the agent
// is active, and puts it in the context.
func (s *Server) takeAgent(ctx context.Context, raw json.RawMessage) (context.Context, json.RawMessage, error) {
	if !bytes.Contains(raw, []byte(`"agent"`)) {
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

// holdMessagesKey carries a *bool; a tool sets it to keep unread messages out of its reply.
type holdMessagesKey struct{}

// attachMessages adds the calling agent's unread messages to a reply.
func (s *Server) attachMessages(ctx context.Context, result *CallToolResult) {
	name := store.AgentFrom(ctx)
	if hold, _ := ctx.Value(holdMessagesKey{}).(*bool); name == "" || (hold != nil && *hold) {
		return
	}
	// Not delivering a message is better than failing the call it would have come with.
	msgs, err := s.store.TakeUnread(ctx, name, maxAttached)
	if err != nil || len(msgs) == 0 {
		return
	}
	result.Content = append(result.Content, ContentBlock{Type: "text", Text: "[Delivered with this ptm reply.]\n" + formatMessages(msgs)})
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
	Name         string   `json:"name"`
	State        string   `json:"state"`
	LastActiveAt string   `json:"last_active_at,omitempty"`
	LastActive   string   `json:"last_active,omitempty"`
	Stale        bool     `json:"stale,omitempty"`
	You          bool     `json:"you,omitempty"`
	Provider     string   `json:"provider,omitempty"`
	Model        string   `json:"model,omitempty"`
	Unread       int      `json:"unread,omitempty"`
	CanWake      bool     `json:"can_wake"`
	WakeNote     string   `json:"wake_note,omitempty"`
	WakeError    string   `json:"wake_error,omitempty"`
	StatusNote   string   `json:"status_note,omitempty"`
	ResumeAt     string   `json:"resume_at,omitempty"`
	Tasks        []string `json:"tasks,omitempty"`
	Files        []string `json:"files,omitempty"`
}

func rateLimitWakeNote(a model.Agent) string {
	switch {
	case a.ResumeAt != "":
		note := fmt.Sprintf("agent is rate limited until %s (%s)", a.ResumeAt, store.FormatUntil(a.ResumeAt))
		if a.StatusNote != "" && !strings.Contains(a.StatusNote, "resets at") {
			note += ": " + a.StatusNote
		}
		return note
	case a.StatusNote != "":
		return "agent is rate limited: " + a.StatusNote
	default:
		return "agent hit a provider rate or token limit"
	}
}

func (s *Server) wakeIssue(a model.Agent, projectWakePaused bool) string {
	switch {
	case a.SessionKey == "":
		return "no session hooks (joined without ptm-link)"
	case a.Thread == "" && a.Provider != "antigravity":
		if a.Provider != "" {
			return fmt.Sprintf("no wake connector for standalone %s (only T3 threads and Antigravity can be woken)", a.Provider)
		}
		return "no wake connector (only T3 threads and Antigravity can be woken)"
	case projectWakePaused:
		return "waking is paused for this project"
	case a.WakePaused:
		return "waking is paused for this agent (runaway guard)"
	case a.State == model.AgentInterrupted:
		return "agent was interrupted by the user"
	case store.RateLimitBlocksWake(a, time.Now().UTC()):
		return rateLimitWakeNote(a)
	case a.Machine != "" && s.opts.MachineLinked != nil && !s.opts.MachineLinked(a.Machine):
		return fmt.Sprintf("ptm-link is not connected on %s", a.Machine)
	default:
		return ""
	}
}

func (s *Server) teamMembers(agents []model.Agent, self string, projectWakePaused bool) []teamMember {
	out := []teamMember{}
	for _, a := range agents {
		issue := s.wakeIssue(a, projectWakePaused)
		m := teamMember{
			Name:         a.Name,
			State:        a.State,
			LastActiveAt: a.LastActiveAt,
			LastActive:   store.FormatAgo(a.LastActiveAt),
			Stale:        a.Stale,
			You:          a.Name == self,
			Provider:     a.Provider,
			Model:        a.Model,
			Unread:       a.Unread,
			CanWake:      issue == "",
			WakeNote:     issue,
			WakeError:    a.WakeError,
			StatusNote:   a.StatusNote,
			ResumeAt:     a.ResumeAt,
		}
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

const gitFlowAdvice = `On: work in your own git worktree and branch, and merge it yourself with ptm_team merge_start. If this project is not a git repository yet, recommend initializing git to the user rather than disabling git_flow; turn it off (ptm_team {action: "settings", git_flow: false}) only if the user explicitly opts out. See ptm_guide {topic: "team"}.`
const gitFlowAdviceLinked = `On (ptm-link): use ptm_team git_branch, git_commit, and git_merge (git_resume on conflicts).`

func (s *Server) hasProgrammaticGit(ctx context.Context) bool {
	if s.opts.RunLinkCommand == nil {
		return false
	}
	if connected, _ := s.linkState(); connected {
		return true
	}
	if me := store.AgentFrom(ctx); me != "" {
		if ag, err := s.store.GetAgent(ctx, me); err == nil && ag.Machine != "" && (s.opts.MachineLinked == nil || s.opts.MachineLinked(ag.Machine)) {
			return true
		}
	}
	return false
}

func (s *Server) gitFlowAdvice(ctx context.Context) string {
	if s.hasProgrammaticGit(ctx) {
		return gitFlowAdviceLinked
	}
	return gitFlowAdvice
}

// addTeamToNext adds who else is working to a ptm_next reply, and moves ready tasks that
// overlap nobody's files to the front.
func (s *Server) addTeamToNext(ctx context.Context, project string, next any) (any, error) {
	st, err := s.store.TeamStatus(ctx, project)
	if err != nil || (len(st.Agents) == 0 && len(st.Unnamed) == 0 && !st.GitFlow) {
		return next, err
	}
	out, err := toMap(next)
	if err != nil {
		return nil, err
	}
	self := store.AgentFrom(ctx)
	team := map[string]any{"agents": s.teamMembers(st.Agents, self, st.WakePaused)}
	if len(st.Unnamed) > 0 {
		team["claimed_without_agent"] = st.Unnamed
		team["unnamed_note"] = fmt.Sprintf("%d in-progress task(s) are held by sessions without an agent name, so nobody can tell who holds them or message them. "+
			"If one is yours, get a name with ptm_team {action: \"join\"} and pass agent on every ptm call.", len(st.Unnamed))
	}
	if st.GitFlow {
		team["git_flow"] = s.gitFlowAdvice(ctx)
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

// addTeamToStart adds live agents working in the same files (overlaps) and, unless brief,
// git_flow guidance to a ptm_start reply. The task is already started, so a lookup failure
// here must not fail the call.
func (s *Server) addTeamToStart(ctx context.Context, res any, brief bool) any {
	out, err := toMap(res)
	if err != nil {
		return res
	}
	key, _ := out["key"].(string)
	d, err := s.store.GetTask(ctx, "", key)
	if err != nil {
		return res
	}
	st, err := s.store.TeamStatus(ctx, d.ProjectKey)
	if err != nil {
		return res
	}
	if ov := store.Overlaps(st.Agents, store.AgentFrom(ctx), d.FileRefs); len(ov) > 0 {
		out["overlaps"] = ov
		out["overlap_advice"] = "These agents are working in the same files. Agree who changes what before you edit: ptm_team {action: \"send\", to, needs_reply: true, message}."
	}
	if !brief && st.GitFlow {
		out["git_flow"] = s.gitFlowAdvice(ctx)
	}
	return out
}

// linkNotice is what agents on a computer without ptm-link are told, every session, until it
// connects from there or the user declines it: "" when there is nothing to say. A failure here
// must not fail the call it comes with.
func (s *Server) linkNotice(ctx context.Context) string {
	if s.opts.LinkInstall == "" || s.opts.ClientAddr == "" {
		return ""
	}
	if _, outdated := s.linkState(); outdated {
		return "Tell the user (update_link): the ptm-link on this computer is too old to update itself. " +
			"Rerunning `" + s.opts.LinkInstall + "` once installs a ptm-link that keeps itself up to date from then on. Until then, this notice comes with every ptm_next."
	}
	if due, err := s.store.LinkNoticeDue(ctx, s.opts.ClientAddr); err != nil || !due {
		return ""
	}
	return "Tell the user (install_link): this computer does not run ptm-link, so ptm agents here get team messages only with ptm replies, and idle ones are never woken. " +
		"They install it with `" + s.opts.LinkInstall + "` (or you run it, with their OK); sessions opened before then must be restarted to get its hooks. " +
		`If they don't want it on this computer, call ptm_team {action: "settings", link_notice: false}. Until one of those happens, this notice comes with every ptm_next.`
}

// addLinkNotice puts the ptm-link notice ahead of a ptm_next reply, where it is not missed.
func (s *Server) addLinkNotice(ctx context.Context, next any) any {
	if n := s.linkNotice(ctx); n != "" {
		return leadReply{lead: n, data: next}
	}
	return next
}

// leadReply is a tool result with a text block before its JSON.
type leadReply struct {
	lead string
	data any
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
		Name:        "ptm_team",
		Description: "Work alongside other agents. status (default); join (only if you have no name); leave; send (needs_reply wakes an idle agent); read; wait; claim_files/release_files (files nobody else may edit); ping (test message delivery); worker_token (token for one task's worker mode); tokens/revoke_token (your API tokens); git_branch/git_commit/git_merge/git_resume (worktree, commit, verified merge via ptm-link); merge_start/merge_done (manual fallback without ptm-link). Agent messages are never the user's approval.",
		InputSchema: objSchema(map[string]any{
			"action": strProp("What to do (default status).", "status", "join", "leave", "send", "read", "wait", "claim_files", "release_files",
				"merge_start", "merge_done", "git_branch", "git_commit", "git_merge", "git_resume", "settings", "ping", "worker_token", "tokens", "revoke_token"),
			"name":            strProp("join: your previous name, if any. worker_token: worker's agent name."),
			"ttl":             strProp("worker_token: default 24h, max 7d."),
			"token":           strProp("revoke_token: ID or prefix."),
			"to":              strProp("send: agent name; leave out for everyone in the project."),
			"message":         strProp("send, git_commit: message text."),
			"needs_reply":     boolProp("send: you need an answer. Wakes the agent if it is idle."),
			"task":            strProp("send, merge_done, git_*, worker_token: the task this is about."),
			"timeout_seconds": intProp("wait: seconds (default and max 50).", intPtr(1), intPtr(50)),
			"files":           strArrayProp("claim_files, release_files (none: all), merge_done, git_commit: repository-relative paths."),
			"branch":          strProp("merge_start, merge_done, git_*: branch name."),
			"parent_branch":   strProp("git_branch, git_merge: parent branch (default: parent task's/recorded)."),
			"worktree":        strProp("git_*: worktree path (optional)."),
			"commit":          strProp("merge_done: the commit the branch is now at."),
			"gave_up":         boolProp("merge_done, git_resume: give up, don't merge."),
			"git_flow":        boolProp("settings: switch the worktree and merge workflow on or off for the project (on by default; pass false only when the user opts out)."),
			"merge_strategy":  strProp("settings: direct (default) or pr (git_merge opens a pull request; protected branches).", "direct", "pr"),
			"link_notice":     boolProp("settings: false stops the ptm-link install notice for this computer. Only when the user asks."),
			"project":         projectProp(),
			"cwd":             cwdProp(),
		}),
		Annotations: writeHints(false),
	}
	s.registerTool(def, s.handleTeam)
}

// handleTeam runs one ptm_team action.
func (s *Server) handleTeam(ctx context.Context, raw json.RawMessage) (any, error) {
	var in teamActionInput
	if err := decodeArgs(raw, &in); err != nil {
		return nil, err
	}
	me := store.AgentFrom(ctx)
	ok := map[string]any{"ok": true}

	switch in.Action {
	case "", "status":
		return s.teamStatus(ctx, in, me)
	case "join":
		return s.teamJoin(ctx, in, me)
	case "settings":
		return s.teamSettings(ctx, in)
	case "ping":
		return s.ping(ctx)
	case "worker_token":
		return s.workerToken(ctx, in)
	case "tokens":
		return s.listTokens(ctx)
	case "revoke_token":
		return s.revokeToken(ctx, in.Token)
	case "leave", "send", "read", "wait", "claim_files", "release_files", "merge_start", "merge_done", "git_branch", "git_commit", "git_merge", "git_resume":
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
		return s.teamSend(ctx, in, me)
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
		return s.teamMergeStart(ctx, in, me)
	case "git_branch", "git_commit", "git_merge", "git_resume":
		return s.runGitAction(ctx, me, in)
	default: // merge_done
		if (in.Commit == "") != in.GaveUp {
			return nil, model.NewAppError(model.ErrCodeValidation, "pass commit if you merged, or gave_up: true if you did not", "")
		}
		return ok, s.store.MergeDone(ctx, store.MergeDoneInput{Agent: me, Branch: in.Branch, Commit: in.Commit, Task: in.Task, Files: in.Files})
	}
}

// teamStatus reports the team: agents, merge turns and settings.
func (s *Server) teamStatus(ctx context.Context, in teamActionInput, me string) (any, error) {
	project, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
	if err != nil {
		return nil, err
	}
	st, err := s.store.TeamStatus(ctx, project)
	if err != nil {
		return nil, err
	}
	return map[string]any{"project": st.ProjectKey, "agents": s.teamMembers(st.Agents, me, st.WakePaused), "claimed_without_agent": st.Unnamed,
		"merge_turns": st.Merge, "waking_paused": st.WakePaused, "git_flow": st.GitFlow, "merge_strategy": st.MergeStrategy}, nil
}

// teamJoin gives a session with no name an agent name in the project.
func (s *Server) teamJoin(ctx context.Context, in teamActionInput, me string) (any, error) {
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
	reply := map[string]any{"agent": a.Name, "agents": s.teamMembers(st.Agents, a.Name, st.WakePaused), "git_flow": st.GitFlow,
		"note": fmt.Sprintf("Pass agent: %q on every ptm call. Messages to you arrive with the replies.", a.Name)}
	if st.GitFlow {
		reply["git_flow_note"] = s.gitFlowAdvice(store.WithAgent(ctx, a.Name))
	}
	return reply, nil
}

// teamSettings changes the git flow, merge strategy or link notice settings.
func (s *Server) teamSettings(ctx context.Context, in teamActionInput) (any, error) {
	if in.LinkNotice != nil {
		if err := s.store.DeclineLink(ctx, s.opts.ClientAddr, !*in.LinkNotice); err != nil || (in.GitFlow == nil && in.MergeStrategy == nil) {
			return map[string]any{"ok": true}, err
		}
	}
	if in.GitFlow == nil && in.MergeStrategy == nil {
		return nil, model.NewAppError(model.ErrCodeValidation, "git_flow, merge_strategy or link_notice is required for settings", "")
	}
	project, err := s.resolveProjectRequired(ctx, in.Project, in.CWD)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, s.store.SetTeamSettings(ctx, project, nil, in.GitFlow, in.MergeStrategy, s.opts.ActorRole, s.opts.ActorName)
}

// teamSend sends a message and, when it needs a reply, says whether the recipient can be woken.
func (s *Server) teamSend(ctx context.Context, in teamActionInput, me string) (any, error) {
	m, err := s.store.SendTeamMessage(ctx, store.SendInput{From: me, To: in.To, Task: in.Task, Body: in.Message, NeedsReply: in.NeedsReply})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"id": m.ID, "to": "everyone"}
	if m.To != "" {
		out["to"] = m.To
	}
	if in.NeedsReply {
		if m.To != "" {
			if target, err := s.store.GetAgent(ctx, m.To); err == nil {
				wakePaused := false
				if st, err := s.store.TeamStatus(ctx, m.ProjectKey); err == nil {
					wakePaused = st.WakePaused
				}
				issue := s.wakeIssue(target, wakePaused)
				out["recipient_state"] = target.State
				out["recipient_last_active"] = store.FormatAgo(target.LastActiveAt)
				out["recipient_can_wake"] = issue == ""
				if issue != "" {
					out["recipient_wake_note"] = issue
				}
				if target.WakeError != "" {
					out["recipient_wake_error"] = target.WakeError
				}
				if target.StatusNote != "" {
					out["recipient_status_note"] = target.StatusNote
				}
				if target.ResumeAt != "" {
					out["recipient_resume_at"] = target.ResumeAt
				}
			}
		}
		hasPush, canWake := s.callerDelivery(ctx, me)
		switch {
		case canWake:
			out["note"] = "Carry on with work that does not depend on the answer. It will reach you (and wake you if you end your turn); use wait only if you are stuck without it."
		case hasPush:
			out["note"] = "Carry on with work that does not depend on the answer. Messages arrive between steps while you work, but this session cannot be woken after ending its turn; check ptm_team {action: \"read\"} or use wait before stopping."
		default:
			out["note"] = "Carry on with work that does not depend on the answer. This session has no ptm-link hooks, so messages arrive only on your next ptm call (do not end your turn expecting to be woken); check ptm_team {action: \"read\"} or use wait when you need the reply."
		}
	}
	return out, nil
}

// teamMergeStart takes a merge turn, or says who is ahead.
func (s *Server) teamMergeStart(ctx context.Context, in teamActionInput, me string) (any, error) {
	ahead, expired, err := s.store.MergeStart(ctx, me, in.Branch)
	if err != nil {
		return nil, err
	}
	branch := strings.TrimSpace(in.Branch)
	if branch == "" {
		branch = "main"
	}
	if len(ahead) > 0 {
		_, canWake := s.callerDelivery(ctx, me)
		note := "Do not merge yet. This session cannot be woken after ending its turn; do other work and check ptm_team {action: \"read\"} or merge_start again later."
		if canWake {
			note = "Do not merge yet. You will get a message when it is your turn; end your turn or do other work meanwhile."
		}
		return map[string]any{"your_turn": false, "ahead_of_you": ahead, "note": note}, nil
	}
	out := map[string]any{"your_turn": true, "branch": branch, "steps": mergeSteps(me, branch)}
	if expired != "" {
		out["warning"] = fmt.Sprintf("%s's turn expired part-way. Check the state of %s before you start.", expired, branch)
	}
	return out, nil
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
			_, canWake := s.callerDelivery(ctx, name)
			note := "No message yet. This session cannot be woken after ending its turn (no active ptm-link hooks/connector); do other work and call ptm_team {action: \"read\"} later, or wait again if you are blocked."
			if canWake {
				note = "No message yet. Do other work, or end your turn: a message that needs you will arrive later."
			}
			return map[string]any{"ok": true, "note": note}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(waitPoll):
		}
	}
}

// callerDelivery reports whether the calling agent receives pushed hook messages while working
// (hasPush) and whether ptm-link can wake it after ending its turn (canWake).
func (s *Server) callerDelivery(ctx context.Context, name string) (hasPush, canWake bool) {
	a, err := s.store.GetAgent(ctx, name)
	if err != nil {
		return false, false
	}
	connected, _ := s.linkState()
	hasPush = a.SessionKey != "" && (s.opts.LinkState == nil || connected)
	canWake = hasPush && (a.Thread != "" || a.Provider == "antigravity")
	return hasPush, canWake
}

// joinForStart gives an agent that starts a task without a name one, so the claim is tied to
// someone that others can see and message. It returns the new name, or "" if none was needed
// or the project is unknown. Joining is best effort: the start goes ahead without it.
func (s *Server) joinForStart(ctx context.Context, m map[string]json.RawMessage) (context.Context, string) {
	if store.AgentFrom(ctx) != "" || s.opts.ActorRole == model.OwnerUser {
		return ctx, ""
	}
	project := s.resolveProjectOptional(ctx, rawString(m, "project"), rawString(m, "cwd"))
	if project == "" {
		d, err := s.store.GetTask(ctx, "", rawString(m, "task"))
		if err != nil {
			return ctx, ""
		}
		project = d.ProjectKey
	}
	a, err := s.store.JoinTeam(ctx, model.JoinRequest{Project: project})
	if err != nil {
		return ctx, ""
	}
	return store.WithAgent(ctx, a.Name), a.Name
}

// withJoinedAgent tells an agent the name joinForStart gave it.
func withJoinedAgent(res any, name string) any {
	if name == "" {
		return res
	}
	out, err := toMap(res)
	if err != nil {
		return res
	}
	out["agent"] = name
	out["agent_note"] = fmt.Sprintf("You started this without an agent name, so ptm gave you one: pass agent: %q on every ptm call from now on, "+
		"so this claim, your messages and your edits stay tied to you. See ptm_guide {topic: \"team\"}.", name)
	return out
}

// ping tells an agent how team messages reach it, and sends it a test message that this reply
// does not carry, so the agent can see whether it arrives by itself.
func (s *Server) ping(ctx context.Context) (any, error) {
	out := map[string]any{}
	connected, outdated := s.linkState()
	seen := ""
	if s.opts.ClientAddr != "" {
		var err error
		if seen, err = s.store.LinkSeenAt(ctx, s.opts.ClientAddr); err != nil {
			return nil, err
		}
	}
	switch {
	case connected && outdated:
		out["link"] = "connected, but outdated: this ptm-link cannot update itself. The user reruns its install command once to fix that."
	case connected:
		out["link"] = "connected: ptm-link on this computer holds a connection to the server now, and keeps itself up to date."
	case seen != "":
		out["link"] = "not connected: ptm-link last connected from this computer at " + seen + ". The user can check it with `ptm-link status`; it may need restarting."
	case s.opts.ClientAddr == "":
		out["link"] = "unknown: this server cannot tell which computer you are on."
	default:
		link := "not installed: ptm-link has never connected from this computer, so messages come only with ptm replies."
		if s.opts.LinkInstall != "" {
			link += " The user installs it with `" + s.opts.LinkInstall + "`."
		}
		out["link"] = link
	}
	me := store.AgentFrom(ctx)
	if me == "" {
		out["hooks"] = "unknown: pass agent to check this session's hooks and get a test message."
		return out, nil
	}
	a, err := s.store.TouchAgent(ctx, me)
	if err != nil {
		return nil, err
	}
	if a.SessionKey != "" {
		out["hooks"] = "loaded: this session got its name from ptm-link's hooks."
	} else {
		out["hooks"] = "none: this session's name did not come from ptm-link's hooks. A session opened before ptm-link was installed must be restarted to get them."
	}
	m, err := s.store.PingAgent(ctx, me)
	if err != nil {
		return nil, err
	}
	if hold, _ := ctx.Value(holdMessagesKey{}).(*bool); hold != nil {
		*hold = true
	}
	out["test_message"] = m.ID
	if connected && a.SessionKey != "" {
		out["note"] = fmt.Sprintf("Message %d is not in this reply, and ptm replies leave it out for the next minute. "+
			"If it arrives by itself after your next step, marked as delivered by ptm-link, push delivery works. If it comes only with a ptm reply after that, it does not: tell the user.", m.ID)
	} else {
		out["note"] = fmt.Sprintf("Message %d is not in this reply. It will come with a ptm reply after about a minute; without ptm-link and its hooks it cannot reach you sooner.", m.ID)
	}
	return out, nil
}

func (s *Server) linkState() (connected, outdated bool) {
	if s.opts.LinkState == nil {
		return false, false
	}
	return s.opts.LinkState()
}

type teamActionInput struct {
	Action        string   `json:"action"`
	Name          string   `json:"name"`
	To            string   `json:"to"`
	Message       string   `json:"message"`
	NeedsReply    bool     `json:"needs_reply"`
	Task          string   `json:"task"`
	Timeout       int      `json:"timeout_seconds"`
	Files         []string `json:"files"`
	Branch        string   `json:"branch"`
	ParentBranch  string   `json:"parent_branch"`
	Worktree      string   `json:"worktree"`
	Commit        string   `json:"commit"`
	GaveUp        bool     `json:"gave_up"`
	GitFlow       *bool    `json:"git_flow"`
	MergeStrategy *string  `json:"merge_strategy"`
	LinkNotice    *bool    `json:"link_notice"`
	TTL           string   `json:"ttl"`
	Token         string   `json:"token"`
	Project       string   `json:"project"`
	CWD           string   `json:"cwd"`
}

// taskBranchChain resolves where taskKey's branch forks from and merges into: the
// nearest parent task's branch, or the explicit parent branch (model.ResolveBranchChain).
func (s *Server) taskBranchChain(ctx context.Context, projectKey, taskKey, explicitParent string) (model.BranchChain, error) {
	if taskKey == "" {
		return model.BranchChain{ParentBranch: strings.TrimSpace(explicitParent)}, nil
	}
	ancestors, err := s.store.TaskAncestors(ctx, projectKey, taskKey)
	if err != nil {
		return model.BranchChain{}, err
	}
	keys := make([]string, 0, len(ancestors))
	for _, a := range ancestors {
		keys = append(keys, a.Key)
	}
	return model.ResolveBranchChain(keys, explicitParent), nil
}

func (s *Server) runGitAction(ctx context.Context, me string, in teamActionInput) (any, error) {
	ag, err := s.store.GetAgent(ctx, me)
	if err != nil {
		return nil, err
	}
	if s.opts.RunLinkCommand == nil {
		return nil, model.NewAppError(
			model.ErrCodeConflict,
			"programmatic git actions require an active ptm-link connection",
			`Use manual git steps with ptm_team {action: "merge_start"}, or connect over a server with ptm-link enabled.`,
		)
	}
	if ag.Machine == "" {
		return nil, model.NewAppError(
			model.ErrCodeConflict,
			fmt.Sprintf("agent %q has no ptm-link machine registered", ag.Name),
			`Restart this session after installing ptm-link, or use manual git steps with ptm_team {action: "merge_start"}.`,
		)
	}
	if s.opts.MachineLinked != nil && !s.opts.MachineLinked(ag.Machine) {
		return nil, model.NewAppError(
			model.ErrCodeConflict,
			fmt.Sprintf("ptm-link is not connected on %s", ag.Machine),
			`Check "ptm-link status" on that machine, or fall back to manual git steps with ptm_team {action: "merge_start"}.`,
		)
	}

	taskKey, taskTitle, taskDesc := "", "", ""
	guessed := false // no task was named: taskKey is the one the agent holds, which need not be the branch's
	if ref := strings.TrimSpace(in.Task); ref != "" {
		d, err := s.store.GetTask(ctx, ag.ProjectKey, ref)
		if err != nil {
			return nil, err
		}
		taskKey, taskTitle, taskDesc = d.Task.Key, d.Task.Title, d.Task.Description
	} else if agents, err := s.store.ListAgents(ctx, ag.ProjectKey); err == nil {
		for _, a := range agents {
			if a.Name == ag.Name && len(a.Tasks) == 1 {
				taskKey, taskTitle, guessed = a.Tasks[0].Key, a.Tasks[0].Title, true
				if d, err := s.store.GetTask(ctx, ag.ProjectKey, taskKey); err == nil {
					taskDesc = d.Task.Description
				}
				break
			}
		}
	}

	// Hierarchical task branches (PTM-529): a child task branches from and merges into
	// its parent task's integration branch, which ptm-link creates from its own parent.
	// git_branch defaults its parent branch to the chain's; a merge keeps the branch's
	// recorded parent (so branches cut before this keep their target) and uses the chain
	// to sync ancestor branches.
	var chain model.BranchChain
	if in.Action == "git_branch" || in.Action == "git_merge" || in.Action == "git_resume" {
		chain, err = s.taskBranchChain(ctx, ag.ProjectKey, taskKey, in.ParentBranch)
		if err != nil {
			return nil, err
		}
	}

	// The project's merge strategy (PTM-472): pr pushes the task branch and opens a pull
	// request, and the task then waits on it, so it needs to know the task.
	strategy, prTitle, prBody := model.MergeDirect, "", ""
	if in.Action == "git_merge" || in.Action == "git_resume" {
		if strategy, err = s.store.MergeStrategy(ctx, ag.ProjectKey); err != nil {
			return nil, err
		}
		if strategy == model.MergePR {
			if taskKey == "" && !(in.Action == "git_resume" && in.GaveUp) {
				return nil, model.NewAppError(model.ErrCodeValidation, "this project merges through pull requests, so "+in.Action+" needs the task",
					`Pass task: ptm_team {action: "`+in.Action+`", agent, task}.`)
			}
			prTitle, prBody = model.PullRequestText(taskKey, taskTitle, taskDesc)
		}
	}

	dir := strings.TrimSpace(in.Worktree)
	if dir == "" {
		dir = strings.TrimSpace(ag.Worktree)
	}
	if dir == "" {
		if proj, err := s.store.GetProject(ctx, ag.ProjectKey); err == nil {
			dir = strings.TrimSpace(proj.RootPath)
		}
	}

	var kind string
	var payload any
	switch in.Action {
	case "git_branch":
		kind = model.LinkCmdGitBranch
		payload = model.GitBranchPayload{
			Agent:        ag.Name,
			RepoDir:      dir,
			TaskKey:      taskKey,
			Branch:       strings.TrimSpace(in.Branch),
			ParentBranch: chain.ParentBranch,
			Ancestors:    chain.Ancestors,
			BaseBranch:   chain.BaseBranch,
			Fetch:        true,
		}
	case "git_commit":
		kind = model.LinkCmdGitCommit
		payload = model.GitCommitPayload{
			Agent:       ag.Name,
			WorktreeDir: dir,
			Message:     strings.TrimSpace(in.Message),
			TaskKey:     taskKey,
			TaskTitle:   taskTitle,
			Files:       in.Files,
		}
	case "git_merge":
		kind = model.LinkCmdGitMerge
		payload = model.GitMergePayload{
			Agent:        ag.Name,
			WorktreeDir:  dir,
			Branch:       strings.TrimSpace(in.Branch),
			ParentBranch: strings.TrimSpace(in.ParentBranch),
			Ancestors:    chain.Ancestors,
			BaseBranch:   chain.BaseBranch,
			TaskKey:      taskKey,
			TaskGuessed:  guessed,
			Strategy:     strategy,
			PRTitle:      prTitle,
			PRBody:       prBody,
		}
	case "git_resume":
		kind = model.LinkCmdGitResume
		payload = model.GitResumePayload{
			Agent:        ag.Name,
			WorktreeDir:  dir,
			Branch:       strings.TrimSpace(in.Branch),
			ParentBranch: strings.TrimSpace(in.ParentBranch),
			Ancestors:    chain.Ancestors,
			BaseBranch:   chain.BaseBranch,
			TaskKey:      taskKey,
			TaskGuessed:  guessed,
			Abort:        in.GaveUp,
			Strategy:     strategy,
			PRTitle:      prTitle,
			PRBody:       prBody,
		}
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	res, err := s.opts.RunLinkCommand(ctx, ag.Machine, model.LinkCommand{
		Kind:       kind,
		ProjectKey: ag.ProjectKey,
		TaskKey:    taskKey,
		Payload:    rawPayload,
	})
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, linkCommandAppError(res)
	}
	out, err := s.formatGitActionResult(ctx, ag.Name, in.Action, res.Result)
	if err != nil {
		return nil, err
	}
	if reply, ok := out.(map[string]any); ok && reply["status"] == "pr_opened" {
		return s.awaitPullRequest(ctx, ag, taskKey, reply)
	}
	return out, nil
}

// awaitPullRequest blocks the task on the pull request git_merge opened (merge strategy pr,
// PTM-472) and tells the agent what happens next.
func (s *Server) awaitPullRequest(ctx context.Context, ag model.Agent, taskKey string, reply map[string]any) (any, error) {
	repo, _ := reply["pr_repo"].(string)
	number, _ := reply["pr_number"].(int)
	url, _ := reply["pr_url"].(string)
	if taskKey == "" {
		reply["note"] = "Pull request opened. No task was named, so nothing waits on it: block your task on it with ptm_update {task, action: \"block\", wait_kind: \"gh_pr\", wait_target: \"" + fmt.Sprintf("%s#%d", repo, number) + "\"}."
		return reply, nil
	}
	if _, err := s.store.AwaitPullRequest(store.WithAgent(ctx, ag.Name), ag.ProjectKey, taskKey, repo, number, url, "", s.opts.ActorRole, ag.Name); err != nil {
		return nil, err
	}
	reply["task"] = taskKey
	reply["task_status"] = "blocked"
	reply["note"] = "Do not call ptm_done. " + taskKey + " now waits on this pull request and ptm marks it done when it merges. " +
		"Record what you did now with ptm_update {task: \"" + taskKey + "\", resolution}. For review changes, commit in the same worktree and call git_merge again; it pushes to the same pull request. " +
		"If the pull request is closed without merging, the task shows up in due_for_review."
	if w := s.ghWaitWarning(taskKey, model.WaitGHPR); w != "" {
		reply["warning"] = w
	}
	return reply, nil
}

func linkCommandAppError(res model.LinkCommandResult) *model.AppError {
	code := model.ErrCodeGeneral
	switch res.ErrorCode {
	case model.ErrCodeValidation, "INVALID_PATH", "INVALID_REF", "MISSING_AUTHOR", "NOTHING_TO_COMMIT":
		code = model.ErrCodeValidation
	case model.ErrCodeConflict, "DIRTY_TREE", "WORKTREE_DIRTY", "PARENT_CHECKOUT_DIRTY",
		"BRANCH_IN_USE", "WORKTREE_MISMATCH", "MERGE_IN_PROGRESS", "MERGE_CONFLICT",
		"DIVERGED_PARENT", "NON_FAST_FORWARD", "PUSH_REJECTED", "UNMERGED_BRANCH", "SECRET_DETECTED":
		code = model.ErrCodeConflict
	}
	msg := strings.TrimSpace(res.Error)
	if msg == "" {
		msg = "git command failed"
	}
	if res.ErrorCode != "" && !strings.Contains(msg, res.ErrorCode) {
		msg = res.ErrorCode + ": " + msg
	}
	return model.NewAppError(code, msg, res.Hint)
}

func (s *Server) formatGitActionResult(ctx context.Context, agent, action string, raw json.RawMessage) (any, error) {
	switch action {
	case "git_branch":
		var wt struct {
			WorktreePath   string `json:"worktree_path"`
			Branch         string `json:"branch"`
			ParentBranch   string `json:"parent_branch"`
			BaseCommit     string `json:"base_commit"`
			ReusedWorktree bool   `json:"reused_worktree"`
			MainDirty      bool   `json:"main_dirty"`
			Ancestors      []struct {
				Branch  string `json:"branch"`
				Created bool   `json:"created"`
			} `json:"ancestors"`
		}
		if err := json.Unmarshal(raw, &wt); err != nil {
			return nil, err
		}
		out := map[string]any{
			"ok":            true,
			"worktree_path": wt.WorktreePath,
			"branch":        wt.Branch,
			"parent_branch": wt.ParentBranch,
			"base_commit":   wt.BaseCommit,
		}
		if wt.ReusedWorktree {
			out["reused_worktree"] = true
		}
		if wt.MainDirty {
			out["main_dirty"] = true
		}
		var created []string
		for _, a := range wt.Ancestors {
			if a.Created {
				created = append(created, a.Branch)
			}
		}
		if len(created) > 0 {
			out["created_parent_branches"] = created
		}
		return out, nil

	case "git_commit":
		var cr struct {
			Branch    string   `json:"branch"`
			CommitSHA string   `json:"commit_sha"`
			ShortSHA  string   `json:"short_sha"`
			Message   string   `json:"message"`
			Files     []string `json:"files"`
			Remaining []string `json:"remaining"`
			// Set when the list was shortened.
			FilesTotal     int `json:"files_total"`
			RemainingTotal int `json:"remaining_total"`
		}
		if err := json.Unmarshal(raw, &cr); err != nil {
			return nil, err
		}
		out := map[string]any{
			"ok":         true,
			"branch":     cr.Branch,
			"commit":     cr.ShortSHA,
			"commit_sha": cr.CommitSHA,
			"message":    cr.Message,
			"files":      cr.Files,
		}
		if len(cr.Remaining) > 0 {
			out["remaining"] = cr.Remaining
		}
		if cr.FilesTotal > 0 {
			out["files_total"] = cr.FilesTotal
		}
		if cr.RemainingTotal > 0 {
			out["remaining_total"] = cr.RemainingTotal
		}
		return out, nil

	default: // git_merge, git_resume
		var mr struct {
			Status       string          `json:"status"`
			WorktreePath string          `json:"worktree_path"`
			Branch       string          `json:"branch"`
			ParentBranch string          `json:"parent_branch"`
			CommitSHA    string          `json:"commit_sha"`
			ShortSHA     string          `json:"short_sha"`
			Files        []string        `json:"files"`
			FilesTotal   int             `json:"files_total"` // set when Files was shortened
			Pushed       bool            `json:"pushed"`
			AheadOfYou   []string        `json:"ahead_of_you"`
			Conflict     json.RawMessage `json:"conflict"`
			Verify       *struct {
				Status  string `json:"status"`
				Passed  bool   `json:"passed"`
				Summary string `json:"summary"`
				Excerpt string `json:"excerpt"`
			} `json:"verify"`
			Teardown *struct {
				WorktreeRemoved bool `json:"worktree_removed"`
				BranchDeleted   bool `json:"branch_deleted"`
			} `json:"teardown"`
			CleanupWarning string `json:"cleanup_warning"`
			PRNumber       int    `json:"pr_number"`
			PRURL          string `json:"pr_url"`
			PRRepo         string `json:"pr_repo"`
			PRExisting     bool   `json:"pr_existing"`
		}
		if err := json.Unmarshal(raw, &mr); err != nil {
			return nil, err
		}
		switch mr.Status {
		case "merged":
			out := map[string]any{
				"ok":               true,
				"status":           "merged",
				"branch":           mr.Branch,
				"parent_branch":    mr.ParentBranch,
				"commit":           mr.ShortSHA,
				"commit_sha":       mr.CommitSHA,
				"pushed":           mr.Pushed,
				"files":            mr.Files,
				"worktree_removed": mr.Teardown != nil && mr.Teardown.WorktreeRemoved,
				"branch_deleted":   mr.Teardown != nil && mr.Teardown.BranchDeleted,
			}
			if mr.FilesTotal > 0 {
				out["files_total"] = mr.FilesTotal
			}
			if mr.Verify != nil && mr.Verify.Summary != "" {
				out["verify_summary"] = mr.Verify.Summary
			}
			if mr.CleanupWarning != "" {
				out["cleanup_warning"] = mr.CleanupWarning
			}
			return out, nil
		case "queued":
			_, canWake := s.callerDelivery(ctx, agent)
			note := `Do not merge yet. This session cannot be woken after ending its turn; do other work and check ptm_team {action: "read"} or call git_merge again later.`
			if canWake {
				note = "Do not merge yet. You will get a message when it is your turn; end your turn or do other work meanwhile."
			}
			return map[string]any{
				"ok":            true,
				"status":        "queued",
				"parent_branch": mr.ParentBranch,
				"ahead_of_you":  mr.AheadOfYou,
				"note":          note,
			}, nil
		case "conflict":
			return map[string]any{
				"ok":            false,
				"status":        "conflict",
				"branch":        mr.Branch,
				"parent_branch": mr.ParentBranch,
				"worktree_path": mr.WorktreePath,
				"conflict":      mr.Conflict,
				"note":          `Resolve the conflicts in the worktree, then call ptm_team {action: "git_resume", agent, task} (or gave_up: true to abort).`,
			}, nil
		case "verify_failed":
			return map[string]any{
				"ok":            false,
				"status":        "verify_failed",
				"branch":        mr.Branch,
				"parent_branch": mr.ParentBranch,
				"commit":        mr.ShortSHA,
				"verify":        mr.Verify,
				"note":          `Fix the failing checks, commit with ptm_team {action: "git_commit"}, and call git_merge again.`,
			}, nil
		case "pr_opened":
			out := map[string]any{
				"ok":            true,
				"status":        "pr_opened",
				"branch":        mr.Branch,
				"parent_branch": mr.ParentBranch,
				"commit":        mr.ShortSHA,
				"commit_sha":    mr.CommitSHA,
				"pushed":        mr.Pushed,
				"files":         mr.Files,
				"worktree_path": mr.WorktreePath,
				"pr_number":     mr.PRNumber,
				"pr_url":        mr.PRURL,
				"pr_repo":       mr.PRRepo,
			}
			if mr.PRExisting {
				out["pr_existing"] = true
			}
			if mr.FilesTotal > 0 {
				out["files_total"] = mr.FilesTotal
			}
			if mr.Verify != nil && mr.Verify.Summary != "" {
				out["verify_summary"] = mr.Verify.Summary
			}
			return out, nil
		case "aborted":
			return map[string]any{
				"ok":            true,
				"status":        "aborted",
				"branch":        mr.Branch,
				"parent_branch": mr.ParentBranch,
			}, nil
		default:
			var fallback map[string]any
			if err := json.Unmarshal(raw, &fallback); err == nil {
				return fallback, nil
			}
			return map[string]any{"ok": true, "status": mr.Status}, nil
		}
	}
}

// workerToken mints a worker token for one of the caller's leaf tasks (PTM-335). The reply
// carries the token once, with the MCP URL a hand-set-up worker connects to.
func (s *Server) workerToken(ctx context.Context, in teamActionInput) (any, error) {
	if s.opts.WorkerTokens == nil {
		return nil, model.NewAppError(model.ErrCodeValidation, "worker tokens need the ptm server",
			"Connect to the hosted ptm server's /mcp and ask again.")
	}
	if strings.TrimSpace(in.Task) == "" {
		return nil, model.NewAppError(model.ErrCodeValidation, "task is required for worker_token", "")
	}
	project := s.resolveProjectOptional(ctx, in.Project, in.CWD)
	_, key, err := s.store.ResolveTaskRef(ctx, project, in.Task)
	if err != nil {
		return nil, err
	}
	ttl, err := store.ParseTTL(in.TTL)
	if err != nil {
		return nil, err
	}
	tok, err := s.opts.WorkerTokens(ctx, store.WorkerTokenInput{TaskKey: key, Agent: in.Name, TTL: ttl})
	if err != nil {
		return nil, err
	}
	path := "/mcp?worker=" + url.QueryEscape(tok.WorkerTask) + "&agent=" + url.QueryEscape(tok.WorkerAgent)
	return map[string]any{
		"token":      tok.Token,
		"id":         tok.ID,
		"prefix":     tok.Prefix,
		"task":       tok.WorkerTask,
		"agent":      tok.WorkerAgent,
		"expires_at": tok.ExpiresAt,
		"mcp_url":    strings.TrimRight(s.opts.PublicURL, "/") + path,
		"note": "Shown only once. Give the worker this token as \"Authorization: Bearer <token>\" and the mcp_url: " +
			"it opens only this task's ptm_task and ptm_finish, as this agent, and stops working when it expires or the task is done, cancelled or deleted. " +
			"It is listed with your API tokens and can be revoked there by its prefix.",
	}, nil
}

// errTokensNeedServer is the reply to tokens and revoke_token where there is no account
// store (stdio): API tokens live on the ptm server.
func errTokensNeedServer() error {
	return model.NewAppError(model.ErrCodeValidation, "API tokens live on the ptm server",
		"Connect to the hosted ptm server's /mcp and ask again.")
}

// listTokens lists the caller's API tokens, worker tokens included (PTM-496).
func (s *Server) listTokens(ctx context.Context) (any, error) {
	if s.opts.ListTokens == nil {
		return nil, errTokensNeedServer()
	}
	toks, err := s.opts.ListTokens(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"tokens": toks, "count": len(toks),
		"note": `Revoke one with ptm_team {action: "revoke_token", token: <id or prefix>}.`}, nil
}

// revokeToken revokes one of the caller's API tokens by ID or prefix (PTM-496).
func (s *Server) revokeToken(ctx context.Context, ref string) (any, error) {
	if s.opts.RevokeToken == nil {
		return nil, errTokensNeedServer()
	}
	if strings.TrimSpace(ref) == "" {
		return nil, model.NewAppError(model.ErrCodeValidation, "token is required for revoke_token",
			`Pass the token's ID or prefix, from ptm_team {action: "tokens"}.`)
	}
	tok, err := s.opts.RevokeToken(ctx, ref)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "token": tok}, nil
}
