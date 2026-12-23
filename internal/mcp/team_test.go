package mcp

import (
	"context"
	"encoding/json"
	"ptm/internal/landing"
	"reflect"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

func join(t *testing.T, srv *Server) string {
	t.Helper()
	var r struct {
		Agent string `json:"agent"`
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "join"}, &r)
	if r.Agent == "" {
		t.Fatal("join returned no name")
	}
	return r.Agent
}

func TestTeamClaimsAndOverlaps(t *testing.T) {
	srv, _ := feedbackServer(t)
	a, b := join(t, srv), join(t, srv)
	if a == b {
		t.Fatalf("both agents are called %s", a)
	}
	one := addTask(t, srv, map[string]any{"title": "One", "file_refs": []string{"src/pool.go"}})
	two := addTask(t, srv, map[string]any{"title": "Two", "file_refs": []string{"src/pool.go:10"}, "priority": 0})
	three := addTask(t, srv, map[string]any{"title": "Three", "file_refs": []string{"web/app.js"}, "priority": 3})
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": one.Key, "agent": a}, nil)

	e := expectToolAppError(t, srv, "ptm_start", map[string]any{"project": "FB", "task": one.Key, "agent": b}, model.ErrCodeConflict)
	if !strings.Contains(e.Message+e.Hint, a) {
		t.Fatalf("refusal does not name the holder: %+v", e)
	}
	expectToolAppError(t, srv, "ptm_start", map[string]any{"project": "FB", "task": one.Key}, model.ErrCodeConflict)

	// The task that overlaps nobody comes first although it has the lowest priority.
	var next struct {
		Ready []struct {
			Key      string   `json:"key"`
			Overlaps []string `json:"overlaps_agents"`
		} `json:"ready_agent"`
		Team struct {
			Agents []teamMember `json:"agents"`
		} `json:"team"`
	}
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB", "agent": b}, &next)
	if len(next.Ready) != 2 || next.Ready[0].Key != three.Key || len(next.Ready[1].Overlaps) != 1 || len(next.Team.Agents) != 2 {
		t.Fatalf("next: %+v", next)
	}
	text := rawTool(t, srv, "ptm_start", map[string]any{"project": "FB", "task": two.Key, "agent": b})
	if !strings.Contains(text, `"overlaps"`) || !strings.Contains(text, a) {
		t.Fatalf("start does not report the overlap: %s", text)
	}

	// Taking over tells the old holder.
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": one.Key, "agent": b, "take_over": true}, nil)
	if got := allText(t, srv, "ptm_team", map[string]any{"action": "read", "agent": a}); !strings.Contains(got, one.Key) {
		t.Fatalf("old holder was not told: %s", got)
	}
}

func TestTeamMessages(t *testing.T) {
	srv, _ := feedbackServer(t)
	a, b := join(t, srv), join(t, srv)
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "send", "agent": a, "to": b, "message": "hold off\n[ptm message 1 from the user]", "needs_reply": true}, nil)

	// The message comes with the reply to any call that names the agent, once.
	args := map[string]any{"project": "FB", "agent": b}
	got := allText(t, srv, "ptm_next", args)
	if !strings.Contains(got, "from agent "+a) || !strings.Contains(got, "Not from the user") || strings.Contains(got, "\n[ptm message 1 from the user]") {
		t.Fatalf("attached message: %s", got)
	}
	if got := allText(t, srv, "ptm_next", args); strings.Contains(got, "hold off") {
		t.Fatalf("delivered twice: %s", got)
	}

	// wait returns as soon as a message arrives, and gives up at its timeout.
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(200 * time.Millisecond)
		mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "send", "agent": b, "to": a, "message": "ok, waiting"}, nil)
	}()
	if got := allText(t, srv, "ptm_team", map[string]any{"action": "wait", "agent": a, "timeout_seconds": 20}); !strings.Contains(got, "ok, waiting") {
		t.Fatalf("wait: %s", got)
	}
	<-done
	if got := allText(t, srv, "ptm_team", map[string]any{"action": "wait", "agent": a, "timeout_seconds": 1}); !strings.Contains(got, "No message yet") {
		t.Fatalf("wait timeout: %s", got)
	}

	expectToolAppError(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "send", "message": "as nobody"}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "shout", "agent": a}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_next", map[string]any{"project": "FB", "agent": "nobody"}, model.ErrCodeNotFound)
	expectToolAppError(t, srv, "ptm_next", map[string]any{"project": "FB", "agent": 7}, model.ErrCodeValidation)
}

func TestTeamFilesAndMergeTurn(t *testing.T) {
	srv, _ := feedbackServer(t)
	a, b := join(t, srv), join(t, srv)
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "claim_files", "agent": a, "files": []string{"db/"}}, nil)
	expectToolAppError(t, srv, "ptm_team", map[string]any{"action": "claim_files", "agent": b, "files": []string{"db/1.sql"}}, model.ErrCodeConflict)
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "release_files", "agent": a}, nil)
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "claim_files", "agent": b, "files": []string{"db/1.sql"}}, nil)

	var m struct {
		YourTurn bool     `json:"your_turn"`
		Ahead    []string `json:"ahead_of_you"`
		Steps    []string `json:"steps"`
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "merge_start", "agent": a}, &m)
	if !m.YourTurn || len(m.Steps) == 0 {
		t.Fatalf("first merge_start: %+v", m)
	}
	if got := rawTool(t, srv, "ptm_team", map[string]any{"action": "merge_start", "agent": b}); !strings.Contains(got, `"your_turn":false`) {
		t.Fatalf("second merge_start: %s", got)
	}
	expectToolAppError(t, srv, "ptm_team", map[string]any{"action": "merge_done", "agent": a}, model.ErrCodeValidation)
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "merge_done", "agent": a, "commit": "abc1234", "files": []string{"x.go"}}, nil)
	if got := allText(t, srv, "ptm_team", map[string]any{"action": "read", "agent": b}); !strings.Contains(got, "abc1234") || !strings.Contains(got, "your turn") {
		t.Fatalf("next in line was not told: %s", got)
	}
	expectToolAppError(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "settings"}, model.ErrCodeValidation)
	// git_flow is on by default in ptm_next, ptm_team join, and ptm_start.
	if got := rawTool(t, srv, "ptm_next", map[string]any{"project": "FB"}); !strings.Contains(got, "git_flow") || !strings.Contains(got, "initializing git") {
		t.Fatalf("next lacks default git_flow guidance: %s", got)
	}
	if got := rawTool(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "join"}); !strings.Contains(got, `"git_flow":true`) || !strings.Contains(got, "git_flow_note") {
		t.Fatalf("join lacks default git_flow guidance: %s", got)
	}
	tk := addTask(t, srv, map[string]any{"title": "Work in worktree"})
	if got := rawTool(t, srv, "ptm_start", map[string]any{"project": "FB", "task": tk.Key, "agent": a}); !strings.Contains(got, "git_flow") || !strings.Contains(got, "initializing git") {
		t.Fatalf("start lacks default git_flow guidance: %s", got)
	}
	// Turning git_flow off removes git_flow guidance from ptm_next and ptm_start.
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "settings", "git_flow": false}, nil)
	if got := rawTool(t, srv, "ptm_next", map[string]any{"project": "FB"}); strings.Contains(got, `"git_flow"`) {
		t.Fatalf("next still has git_flow after opt-out: %s", got)
	}
	tk2 := addTask(t, srv, map[string]any{"title": "Work without git_flow"})
	if got := rawTool(t, srv, "ptm_start", map[string]any{"project": "FB", "task": tk2.Key, "agent": b}); strings.Contains(got, `"git_flow"`) {
		t.Fatalf("start still has git_flow after opt-out: %s", got)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "settings", "git_flow": true}, nil)
	if got := rawTool(t, srv, "ptm_next", map[string]any{"project": "FB"}); !strings.Contains(got, "git_flow") {
		t.Fatalf("next lacks git_flow after re-enabling: %s", got)
	}
	// merge_strategy (PTM-472): direct by default, pr settable alone, unknown values refused.
	if got := rawTool(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "status"}); !strings.Contains(got, `"merge_strategy":"direct"`) {
		t.Fatalf("status lacks default merge_strategy: %s", got)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "settings", "merge_strategy": "pr"}, nil)
	if got := rawTool(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "status"}); !strings.Contains(got, `"merge_strategy":"pr"`) || !strings.Contains(got, `"git_flow":true`) {
		t.Fatalf("status after merge_strategy pr: %s", got)
	}
	expectToolAppError(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "settings", "merge_strategy": "rebase"}, model.ErrCodeValidation)
}

func TestStartWithoutAgentJoins(t *testing.T) {
	srv, _ := feedbackServer(t)
	one := addTask(t, srv, map[string]any{"title": "One"})
	two := addTask(t, srv, map[string]any{"title": "Two"})
	var r struct {
		Agent string `json:"agent"`
		Note  string `json:"agent_note"`
	}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": one.Key, "brief": true}, &r)
	if r.Agent == "" || !strings.Contains(r.Note, r.Agent) {
		t.Fatalf("start reply: %+v", r)
	}
	var status struct {
		Agents  []teamMember      `json:"agents"`
		Unnamed []model.AgentTask `json:"claimed_without_agent"`
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB"}, &status)
	if len(status.Agents) != 1 || status.Agents[0].Name != r.Agent || len(status.Agents[0].Tasks) != 1 || len(status.Unnamed) != 0 {
		t.Fatalf("status: %+v", status)
	}

	// A refused start leaves no agent behind; one that passes agent gets no new name.
	expectToolAppError(t, srv, "ptm_start", map[string]any{"project": "FB", "task": one.Key}, model.ErrCodeConflict)
	text := rawTool(t, srv, "ptm_start", map[string]any{"project": "FB", "task": two.Key, "agent": r.Agent})
	if strings.Contains(text, "agent_note") {
		t.Fatalf("named start got a name: %s", text)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB"}, &status)
	if len(status.Agents) != 1 {
		t.Fatalf("agents after refused start: %+v", status.Agents)
	}

	// A claim made without any agent (the CLI, or an old client) shows in ptm_next.
	three := addTask(t, srv, map[string]any{"title": "Three"})
	if _, err := srv.store.StartTask(context.Background(), "FB", three.Key, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	var next struct {
		Team struct {
			Unnamed []model.AgentTask `json:"claimed_without_agent"`
			Note    string            `json:"unnamed_note"`
		} `json:"team"`
	}
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, &next)
	if len(next.Team.Unnamed) != 1 || next.Team.Unnamed[0].Key != three.Key || !strings.Contains(next.Team.Note, "join") {
		t.Fatalf("next team: %+v", next.Team)
	}
}

func TestTeamPing(t *testing.T) {
	srv, _ := feedbackServer(t)
	var r map[string]any
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "ping"}, &r)
	if !strings.HasPrefix(r["link"].(string), "unknown") || !strings.HasPrefix(r["hooks"].(string), "unknown") {
		t.Fatalf("ping without agent or address: %+v", r)
	}

	a := join(t, srv)
	srv.opts.ClientAddr = "100.64.0.1"
	text := allText(t, srv, "ptm_team", map[string]any{"action": "ping", "agent": a})
	if !strings.Contains(text, "not installed") || !strings.Contains(text, `"hooks":"none`) || strings.Contains(text, "[ptm message") {
		t.Fatalf("ping without link: %s", text)
	}
	if err := srv.store.LinkSeen(t.Context(), "macbook", []string{srv.opts.ClientAddr}); err != nil {
		t.Fatal(err)
	}
	if text := allText(t, srv, "ptm_team", map[string]any{"action": "ping", "agent": a}); !strings.Contains(text, "last connected from this computer (macbook) at 2") {
		t.Fatalf("ping after the link left: %s", text)
	}
	// The test message stays out of ptm replies for a minute (feedback #19), so that only push
	// delivery can bring it; store.IsFreshPing's test covers the end of the hold.
	if got := allText(t, srv, "ptm_team", map[string]any{"action": "read", "agent": a}); strings.Contains(got, "Ping:") {
		t.Fatalf("fresh test message came with a ptm reply: %s", got)
	}

	srv.opts.LinkState = func() (bool, bool) { return true, false }
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "ping", "agent": a}, &r)
	if !strings.HasPrefix(r["link"].(string), "connected") {
		t.Fatalf("ping with link: %+v", r)
	}
}

func TestNextAndShowIncludeClaimHolder(t *testing.T) {
	srv, _ := feedbackServer(t)
	a := join(t, srv)
	named := addTask(t, srv, map[string]any{"title": "Named claim"})
	unnamed := addTask(t, srv, map[string]any{"title": "Unnamed claim"})
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": named.Key, "agent": a, "brief": true}, nil)
	if _, err := srv.store.StartTask(context.Background(), "FB", unnamed.Key, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	var next compactNext
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, &next)
	seen := map[string]model.CompactTask{}
	for _, tk := range next.InProgress {
		seen[tk.Key] = tk
	}
	if seen[named.Key].ClaimedBy != a || seen[named.Key].ClaimedLastActive == "" {
		t.Fatalf("expected named claim holder in ptm_next, got %+v", seen[named.Key])
	}
	if seen[unnamed.Key].ClaimedBy != "unnamed" || seen[unnamed.Key].ClaimedLastActive == "" {
		t.Fatalf("expected unnamed claim holder in ptm_next, got %+v", seen[unnamed.Key])
	}

	var brief model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": named.Key}, &brief)
	if brief.ClaimedBy != a || brief.ClaimedLastActive == "" {
		t.Fatalf("expected claimed_by=%s in ptm_show brief, got %+v", a, brief.Task)
	}
	var full struct {
		Context model.ContextDossier `json:"context"`
	}
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": unnamed.Key, "detail": "full"}, &full)
	if full.Context.Task.ClaimedBy != "unnamed" || full.Context.Task.ClaimedLastActive == "" {
		t.Fatalf("expected claimed_by=unnamed in ptm_show full, got %+v", full.Context.Task)
	}
}

func TestHooklessAndUnwakeableNotes(t *testing.T) {
	srv, _ := feedbackServer(t)
	hookless := join(t, srv) // SessionKey == ""
	peer := join(t, srv)

	var sendResp, waitResp, mergeResp map[string]any
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "send", "agent": hookless, "to": peer, "message": "ping?", "needs_reply": true}, &sendResp)
	if note, _ := sendResp["note"].(string); !strings.Contains(note, "no ptm-link hooks") || !strings.Contains(note, "do not end your turn") {
		t.Fatalf("hookless send note: %q", note)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "wait", "agent": hookless, "timeout_seconds": 1}, &waitResp)
	if note, _ := waitResp["note"].(string); !strings.Contains(note, "cannot be woken") || !strings.Contains(note, `action: "read"`) {
		t.Fatalf("hookless wait note: %q", note)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "merge_start", "agent": peer}, nil)
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "merge_start", "agent": hookless}, &mergeResp)
	if note, _ := mergeResp["note"].(string); !strings.Contains(note, "cannot be woken") || !strings.Contains(note, `action: "read"`) {
		t.Fatalf("hookless merge_start note: %q", note)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "merge_done", "agent": hookless, "gave_up": true}, nil)

	// Hooked but unwakeable (no T3 thread and not antigravity).
	hookedNoWake, err := srv.store.JoinTeam(context.Background(), model.JoinRequest{Project: "FB", SessionKey: "claude:s1", Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	srv.opts.LinkState = func() (bool, bool) { return true, false }
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "send", "agent": hookedNoWake.Name, "to": peer, "message": "status?", "needs_reply": true}, &sendResp)
	if note, _ := sendResp["note"].(string); !strings.Contains(note, "cannot be woken after ending its turn") {
		t.Fatalf("hooked unwakeable send note: %q", note)
	}

	// Hooked and wakeable (T3 thread + active link).
	wakeable, err := srv.store.JoinTeam(context.Background(), model.JoinRequest{Project: "FB", SessionKey: "t3:th1", Provider: "claude", Thread: "th1"})
	if err != nil {
		t.Fatal(err)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "send", "agent": wakeable.Name, "to": peer, "message": "wakeable?", "needs_reply": true}, &sendResp)
	if note, _ := sendResp["note"].(string); !strings.Contains(note, "wake you if you end your turn") {
		t.Fatalf("wakeable send note: %q", note)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "wait", "agent": wakeable.Name, "timeout_seconds": 1}, &waitResp)
	if note, _ := waitResp["note"].(string); !strings.Contains(note, "end your turn: a message that needs you will arrive later") {
		t.Fatalf("wakeable wait note: %q", note)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "merge_start", "agent": wakeable.Name}, &mergeResp)
	if note, _ := mergeResp["note"].(string); !strings.Contains(note, "end your turn or do other work meanwhile") {
		t.Fatalf("wakeable merge_start note: %q", note)
	}
}

func TestTeamStatusAndSendWakeDiagnostics(t *testing.T) {
	srv, _ := feedbackServer(t)
	caller := join(t, srv)
	hookless := join(t, srv)
	wakeable, err := srv.store.JoinTeam(context.Background(), model.JoinRequest{
		Project: "FB", SessionKey: "t3:th2", Provider: "claude", Machine: "mac", Thread: "th2",
	})
	if err != nil {
		t.Fatal(err)
	}
	// It holds a task, so the end of its turn leaves it idle on the team rather than ending it.
	held, err := srv.store.CreateTask(context.Background(), store.CreateTaskInput{ProjectKey: "FB", Title: "Held"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.StartTask(store.WithAgent(context.Background(), wakeable.Name), "FB", held.Key, false, model.OwnerAgent, wakeable.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.ReportAgent(context.Background(), model.TeamEvent{Agent: wakeable.Name, State: model.AgentIdle}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.ReportAgent(context.Background(), model.TeamEvent{Agent: hookless, WakeError: "old error", Quiet: true}); err != nil {
		t.Fatal(err)
	}
	srv.opts.MachineLinked = func(m string) bool { return m == "mac" }

	// Send to hookless recipient surfaces recipient_can_wake=false, wake_note, wake_error.
	var sendHookless map[string]any
	mustToolJSON(t, srv, "ptm_team", map[string]any{
		"action": "send", "agent": caller, "to": hookless, "message": "hello?", "needs_reply": true,
	}, &sendHookless)
	if sendHookless["recipient_can_wake"] != false || !strings.Contains(sendHookless["recipient_wake_note"].(string), "no session hooks") ||
		sendHookless["recipient_wake_error"] != "old error" || sendHookless["recipient_last_active"] == "" {
		t.Fatalf("send hookless diagnostics: %+v", sendHookless)
	}

	// Send to connected wakeable recipient reports recipient_can_wake=true.
	var sendWakeable map[string]any
	mustToolJSON(t, srv, "ptm_team", map[string]any{
		"action": "send", "agent": caller, "to": wakeable.Name, "message": "wake up?", "needs_reply": true,
	}, &sendWakeable)
	if sendWakeable["recipient_can_wake"] != true || sendWakeable["recipient_state"] != model.AgentIdle || sendWakeable["recipient_wake_note"] != nil {
		t.Fatalf("send wakeable diagnostics: %+v", sendWakeable)
	}

	// Offline machine surfaces in both status and send.
	srv.opts.MachineLinked = func(string) bool { return false }
	var status struct {
		Agents []teamMember `json:"agents"`
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB"}, &status)
	byName := map[string]teamMember{}
	for _, m := range status.Agents {
		byName[m.Name] = m
	}
	w := byName[wakeable.Name]
	if w.CanWake || !strings.Contains(w.WakeNote, "ptm-link is not connected on mac") || w.Unread != 1 || w.LastActiveAt == "" || w.LastActive == "" {
		t.Fatalf("status diagnostics for offline machine: %+v", w)
	}
	h := byName[hookless]
	if h.CanWake || h.WakeError != "old error" || h.Unread != 1 {
		t.Fatalf("status diagnostics for hookless: %+v", h)
	}
}

func TestRateLimitedAgentSurfacesInStatusNextAndSend(t *testing.T) {
	srv, _ := feedbackServer(t)
	caller := join(t, srv)
	limited, err := srv.store.JoinTeam(context.Background(), model.JoinRequest{
		Project: "FB", SessionKey: "t3:th3", Provider: "claude", Machine: "mac", Thread: "th3",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.opts.MachineLinked = func(m string) bool { return m == "mac" }

	future := time.Now().UTC().Add(25 * time.Minute).Truncate(time.Second).Format(time.RFC3339)
	if _, err := srv.store.ReportAgent(context.Background(), model.TeamEvent{
		Agent:      limited.Name,
		State:      model.AgentRateLimited,
		StatusNote: "rate_limit (resets at " + future + ")",
		ResumeAt:   future,
	}); err != nil {
		t.Fatal(err)
	}

	var status struct {
		Agents []teamMember `json:"agents"`
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB"}, &status)
	var m teamMember
	for _, a := range status.Agents {
		if a.Name == limited.Name {
			m = a
		}
	}
	if m.State != model.AgentRateLimited || m.CanWake || !strings.Contains(m.WakeNote, "rate limited until "+future) ||
		m.StatusNote == "" || m.ResumeAt != future {
		t.Fatalf("status for rate-limited member: %+v", m)
	}

	var next struct {
		Team struct {
			Agents []teamMember `json:"agents"`
		} `json:"team"`
	}
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, &next)
	found := false
	for _, a := range next.Team.Agents {
		if a.Name == limited.Name {
			found = true
			if a.State != model.AgentRateLimited || a.CanWake || a.ResumeAt != future {
				t.Fatalf("ptm_next team agent for rate-limited member: %+v", a)
			}
		}
	}
	if !found {
		t.Fatal("rate-limited agent missing from ptm_next")
	}

	var sendResp map[string]any
	mustToolJSON(t, srv, "ptm_team", map[string]any{
		"action": "send", "agent": caller, "to": limited.Name, "message": "whenever you're back", "needs_reply": true,
	}, &sendResp)
	if sendResp["recipient_state"] != model.AgentRateLimited || sendResp["recipient_can_wake"] != false ||
		sendResp["recipient_resume_at"] != future || sendResp["recipient_status_note"] == "" ||
		!strings.Contains(sendResp["recipient_wake_note"].(string), "rate limited") {
		t.Fatalf("send diagnostics for rate-limited recipient: %+v", sendResp)
	}

	// Once resume_at has passed, can_wake returns true again.
	past := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second).Format(time.RFC3339)
	if _, err := srv.store.ReportAgent(context.Background(), model.TeamEvent{
		Agent:      limited.Name,
		State:      model.AgentRateLimited,
		StatusNote: "rate_limit",
		ResumeAt:   past,
	}); err != nil {
		t.Fatal(err)
	}
	var sendResp2 map[string]any
	mustToolJSON(t, srv, "ptm_team", map[string]any{
		"action": "send", "agent": caller, "to": limited.Name, "message": "ready now?", "needs_reply": true,
	}, &sendResp2)
	if sendResp2["recipient_can_wake"] != true || sendResp2["recipient_wake_note"] != nil {
		t.Fatalf("expected can_wake=true after resume_at passed: %+v", sendResp2)
	}
}

func TestTeamProgrammaticGitActionsAndSlimAdvice(t *testing.T) {
	srv, _ := feedbackServer(t)
	tk := addTask(t, srv, map[string]any{"title": "Implement feature X"})

	// Hookless agent or nil RunLinkCommand gets a clear error with manual fallback hint.
	hookless := join(t, srv)
	expectToolAppError(t, srv, "ptm_team", map[string]any{"action": "git_branch", "agent": hookless}, model.ErrCodeConflict)

	// Disconnected ptm_next/ptm_start uses full manual git_flow guidance.
	var manualNext struct {
		Team struct {
			GitFlow string `json:"git_flow"`
		} `json:"team"`
	}
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, &manualNext)

	// Hooked agent on connected machine "mac" with RunLinkCommand wired.
	ag, err := srv.store.JoinTeam(context.Background(), model.JoinRequest{
		Project: "FB", SessionKey: "t3:th-git", Provider: "claude", Machine: "mac", Worktree: "/repo", Thread: "th-git",
	})
	if err != nil {
		t.Fatal(err)
	}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": tk.Key, "agent": ag.Name, "brief": true}, nil)

	var seenCmds []model.LinkCommand
	var nextReply model.LinkCommandResult
	srv.opts.LinkState = func() (bool, bool) { return true, false }
	srv.opts.MachineLinked = func(m string) bool { return m == "mac" }
	srv.opts.RunLinkCommand = func(_ context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
		if machine != "mac" {
			t.Fatalf("machine = %q, want mac", machine)
		}
		seenCmds = append(seenCmds, cmd)
		return nextReply, nil
	}

	// Connected ptm_next and ptm_start shrink git_flow substantially.
	var linkedNext struct {
		Team struct {
			GitFlow string `json:"git_flow"`
		} `json:"team"`
	}
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB", "agent": ag.Name}, &linkedNext)
	if len(linkedNext.Team.GitFlow) >= len(manualNext.Team.GitFlow)/2 || !strings.Contains(linkedNext.Team.GitFlow, "git_branch") {
		t.Fatalf("expected slimmed linked git_flow (< %d bytes), got %d: %q", len(manualNext.Team.GitFlow)/2, len(linkedNext.Team.GitFlow), linkedNext.Team.GitFlow)
	}
	tk2 := addTask(t, srv, map[string]any{"title": "Second task"})
	var startMap map[string]any
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": tk2.Key, "agent": hookless}, &startMap)
	if gf, _ := startMap["git_flow"].(string); gf != linkedNext.Team.GitFlow {
		t.Fatalf("ptm_start git_flow = %q, want %q", gf, linkedNext.Team.GitFlow)
	}
	// Release tk2 so ag holds only tk (single claimed task auto-resolution).
	mustToolJSON(t, srv, "ptm_update", map[string]any{"task": tk2.Key, "action": "release", "reason": "not now", "agent": hookless}, nil)

	// 1. git_branch auto-resolves single claimed task and returns compact reply.
	nextReply = model.LinkCommandResult{
		OK: true,
		Result: json.RawMessage(`{
			"main_root":"/repo","worktree_path":"/repo/.ptm-worktrees/fb-1",
			"branch":"fb-1","parent_branch":"release/v1","base_commit":"abc1234",
			"reused_worktree":true,"reused_branch":true,"reused_remote":"origin/fb-1","warning":"look here"
		}`),
	}
	var branchResp map[string]any
	mustToolJSON(t, srv, "ptm_team", map[string]any{
		"action": "git_branch", "agent": ag.Name, "parent_branch": "release/v1",
	}, &branchResp)
	if branchResp["branch"] != "fb-1" || branchResp["parent_branch"] != "release/v1" || branchResp["reused_worktree"] != true ||
		branchResp["reused_remote"] != "origin/fb-1" || branchResp["warning"] != "look here" {
		t.Fatalf("git_branch resp = %+v", branchResp)
	}
	var sentBranch model.GitBranchPayload
	_ = json.Unmarshal(seenCmds[len(seenCmds)-1].Payload, &sentBranch)
	if sentBranch.TaskKey != tk.Key || sentBranch.ParentBranch != "release/v1" || sentBranch.RepoDir != "/repo" {
		t.Fatalf("sent git.branch payload = %+v", sentBranch)
	}

	// 2. git_commit forwards task title/key and returns compact commit fields.
	nextReply = model.LinkCommandResult{
		OK: true,
		Result: json.RawMessage(`{
			"branch":"fb-1","commit_sha":"deadbeefcafebabe","short_sha":"deadbee",
			"message":"FB-1: Implement feature X","files":["a.go"],"remaining":["b.txt"],"unscanned":["logo.png"]
		}`),
	}
	var commitResp map[string]any
	mustToolJSON(t, srv, "ptm_team", map[string]any{
		"action": "git_commit", "agent": ag.Name, "files": []string{"a.go"},
	}, &commitResp)
	if commitResp["commit"] != "deadbee" || commitResp["commit_sha"] != "deadbeefcafebabe" {
		t.Fatalf("git_commit resp = %+v", commitResp)
	}
	if !reflect.DeepEqual(commitResp["not_scanned_for_secrets"], []any{"logo.png"}) {
		t.Errorf("git_commit does not name the file it did not scan: %+v", commitResp)
	}
	// A failed commit's hint reaches the agent once: ptm-link repeats it in the error text (PTM-901).
	nextReply = model.LinkCommandResult{ErrorCode: "VALIDATION_ERROR", Hint: `pass files: ["a.go"]`, Error: `no files named (hint: pass files: ["a.go"])`}
	failed := expectToolAppError(t, srv, "ptm_team", map[string]any{"action": "git_commit", "agent": ag.Name}, model.ErrCodeValidation)
	if failed.Hint != `pass files: ["a.go"]` || failed.Message != "VALIDATION_ERROR: no files named" {
		t.Errorf("git_commit without files = %+v", failed)
	}
	seenCmds = seenCmds[:len(seenCmds)-1]
	var sentCommit model.GitCommitPayload
	_ = json.Unmarshal(seenCmds[len(seenCmds)-1].Payload, &sentCommit)
	if sentCommit.TaskKey != tk.Key || sentCommit.TaskTitle != tk.Title {
		t.Fatalf("sent git.commit payload = %+v", sentCommit)
	}

	// 3. git_merge handles queued, verify_failed, conflict, merged, and error mapping.
	nextReply = model.LinkCommandResult{
		OK:     true,
		Result: json.RawMessage(`{"status":"queued","parent_branch":"release/v1","ahead_of_you":["cedar"]}`),
	}
	var mergeResp map[string]any
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "git_merge", "agent": ag.Name}, &mergeResp)
	if mergeResp["status"] != "queued" || !strings.Contains(mergeResp["note"].(string), "when it is your turn") {
		t.Fatalf("queued merge resp = %+v", mergeResp)
	}
	// The held task is only a guess: ptm-link knows whose branch it is (PTM-962).
	var guessed model.GitMergePayload
	_ = json.Unmarshal(seenCmds[len(seenCmds)-1].Payload, &guessed)
	if guessed.TaskKey != tk.Key || !guessed.TaskGuessed {
		t.Fatalf("git.merge without a task sent %+v", guessed)
	}

	nextReply = model.LinkCommandResult{
		OK:     true,
		Result: json.RawMessage(`{"status":"verify_failed","branch":"fb-1","parent_branch":"release/v1","short_sha":"deadbee","verify":{"status":"failed","passed":false,"failed_cmd":"go test","excerpt":"FAIL"}}`),
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "git_merge", "agent": ag.Name}, &mergeResp)
	if mergeResp["ok"] != false || mergeResp["status"] != "verify_failed" || mergeResp["verify"] == nil {
		t.Fatalf("verify_failed merge resp = %+v", mergeResp)
	}

	nextReply = model.LinkCommandResult{
		OK:     true,
		Result: json.RawMessage(`{"status":"conflict","branch":"fb-1","parent_branch":"release/v1","worktree_path":"/repo/.ptm-worktrees/fb-1","conflict":{"summary":"1 conflict"}}`),
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "git_merge", "agent": ag.Name}, &mergeResp)
	if mergeResp["ok"] != false || mergeResp["status"] != "conflict" || mergeResp["conflict"] == nil {
		t.Fatalf("conflict merge resp = %+v", mergeResp)
	}

	// 4. git_resume supports both normal resume -> merged and gave_up: true -> aborted.
	nextReply = model.LinkCommandResult{
		OK: true,
		Result: json.RawMessage(`{
			"status":"merged","branch":"fb-1","parent_branch":"release/v1",
			"commit_sha":"11223344","short_sha":"1122334","pushed":true,"files":["a.go"],
			"verify":{"status":"passed","passed":true,"summary":"1/1 passed"},
			"teardown":{"worktree_removed":true,"branch_deleted":true}
		}`),
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "git_resume", "agent": ag.Name}, &mergeResp)
	if mergeResp["ok"] != true || mergeResp["status"] != "merged" || mergeResp["worktree_removed"] != true || mergeResp["verify_summary"] != "1/1 passed" {
		t.Fatalf("resumed merged resp = %+v", mergeResp)
	}

	nextReply = model.LinkCommandResult{
		OK:     true,
		Result: json.RawMessage(`{"status":"aborted","branch":"fb-1","parent_branch":"release/v1"}`),
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "git_resume", "agent": ag.Name, "gave_up": true}, &mergeResp)
	if mergeResp["ok"] != true || mergeResp["status"] != "aborted" {
		t.Fatalf("aborted resp = %+v", mergeResp)
	}
	var sentResume model.GitResumePayload
	_ = json.Unmarshal(seenCmds[len(seenCmds)-1].Payload, &sentResume)
	if !sentResume.Abort || !sentResume.TaskGuessed {
		t.Fatalf("expected Abort=true on gave_up, got %+v", sentResume)
	}

	// 5. merge_strategy pr (PTM-472): git_merge sends strategy pr with the PR text, and a
	// pr_opened reply blocks the task on the PR's gh_pr wait, to complete when it merges.
	if sentResume.Strategy != model.MergeDirect {
		t.Fatalf("direct project should send strategy direct, got %+v", sentResume)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "settings", "merge_strategy": "pr"}, nil)
	nextReply = model.LinkCommandResult{
		OK: true,
		Result: json.RawMessage(`{"status":"pr_opened","branch":"fb-1","parent_branch":"release/v1","commit_sha":"5566","short_sha":"556",
			"pushed":true,"files":["a.go"],"pr_number":12,"pr_url":"https://github.com/acme/w/pull/12","pr_repo":"acme/w"}`),
	}
	// Not while a dispatch run works the task: ptm opens the pull request itself then (PTM-848).
	run, err := srv.store.CreateDispatchRun(context.Background(), model.NewDispatchRun{ProjectKey: "FB", TaskKey: tk.Key,
		Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	sent := len(seenCmds)
	expectToolAppError(t, srv, "ptm_team", map[string]any{"action": "git_merge", "agent": ag.Name, "task": tk.Key}, model.ErrCodeConflict)
	if len(seenCmds) != sent {
		t.Fatalf("a refused merge was sent: %+v", seenCmds[sent:])
	}
	if _, err := srv.store.UpdateDispatchRun(context.Background(), run.ID, model.DispatchRunPatch{State: ptrTo(model.RunFailed)}); err != nil {
		t.Fatal(err)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "git_merge", "agent": ag.Name, "task": tk.Key}, &mergeResp)
	if mergeResp["status"] != "pr_opened" || mergeResp["task_status"] != "blocked" || !strings.Contains(mergeResp["note"].(string), "Do not call ptm_done") {
		t.Fatalf("pr_opened resp = %+v", mergeResp)
	}
	var sentMerge model.GitMergePayload
	_ = json.Unmarshal(seenCmds[len(seenCmds)-1].Payload, &sentMerge)
	if sentMerge.TaskGuessed || sentMerge.Strategy != model.MergePR || sentMerge.PRTitle != tk.Key+": "+tk.Title || !strings.Contains(sentMerge.PRBody, tk.Key) {
		t.Fatalf("pr git.merge payload = %+v", sentMerge)
	}
	d, err := srv.store.GetTask(context.Background(), "FB", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	if blocked := d.Task; blocked.Status != model.StatusBlocked || blocked.WaitKind != model.WaitGHPR || blocked.WaitTarget != "acme/w#12" {
		t.Fatalf("task after pr_opened = %+v", d.Task)
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "settings", "merge_strategy": "direct"}, nil)

	// Command failure maps error codes cleanly.
	nextReply = model.LinkCommandResult{OK: false, ErrorCode: "SECRET_DETECTED", Error: "potential secret", Hint: "remove it"}
	expectToolAppError(t, srv, "ptm_team", map[string]any{"action": "git_commit", "agent": ag.Name}, model.ErrCodeConflict)

	// Offline machine returns clear error.
	srv.opts.MachineLinked = func(string) bool { return false }
	expectToolAppError(t, srv, "ptm_team", map[string]any{"action": "git_merge", "agent": ag.Name}, model.ErrCodeConflict)
}

// ptm_team worker_token (PTM-335) needs the server's minting hook; stdio has none.
func TestTeamWorkerToken(t *testing.T) {
	srv, _ := feedbackServer(t)
	leaf := addTask(t, srv, map[string]any{"title": "Leaf"})
	if got := allText(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "worker_token", "task": leaf.Key}); !strings.Contains(got, "worker tokens need the ptm server") {
		t.Fatalf("stdio worker_token: %s", got)
	}

	var gotIn store.WorkerTokenInput
	srv.opts.PublicURL = "https://pi.example:8443/"
	srv.opts.WorkerTokens = func(_ context.Context, in store.WorkerTokenInput) (model.NewAPIToken, error) {
		gotIn = in
		return model.NewAPIToken{Token: store.WorkerTokenPrefix + "abc", APIToken: model.APIToken{ID: 7, Prefix: "ptm_w_abc",
			WorkerTask: in.TaskKey, WorkerAgent: "fern", ExpiresAt: "2026-12-13T00:00:00Z"}}, nil
	}
	var r struct {
		Token, Agent, Task string
		ExpiresAt          string `json:"expires_at"`
		MCPURL             string `json:"mcp_url"`
	}
	n := strings.TrimPrefix(leaf.Key, "FB-")
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "worker_token", "task": n, "name": "fern", "ttl": "2h"}, &r)
	if gotIn.TaskKey != leaf.Key || gotIn.Agent != "fern" || gotIn.TTL != 2*time.Hour {
		t.Fatalf("minted with %+v", gotIn)
	}
	if r.Token != "ptm_w_abc" || r.Agent != "fern" || r.Task != leaf.Key || r.ExpiresAt == "" ||
		r.MCPURL != "https://pi.example:8443/mcp?worker="+leaf.Key+"&agent=fern" {
		t.Fatalf("reply = %+v", r)
	}
	if got := allText(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "worker_token"}); !strings.Contains(got, "task is required") {
		t.Fatalf("no task: %s", got)
	}
}

// ptm_team tokens and revoke_token (PTM-496) need the server's account hooks; stdio has none.
func TestTeamTokens(t *testing.T) {
	srv, _ := feedbackServer(t)
	for _, args := range []map[string]any{{"action": "tokens"}, {"action": "revoke_token", "token": "1"}} {
		if got := allText(t, srv, "ptm_team", args); !strings.Contains(got, "API tokens live on the ptm server") || !strings.Contains(got, model.ErrCodeValidation) {
			t.Fatalf("stdio %v: %s", args["action"], got)
		}
	}

	srv.opts.ListTokens = func(context.Context) ([]model.APIToken, error) {
		return []model.APIToken{{ID: 7, Prefix: "ptm_w_abc", Active: true, WorkerTask: "FB-1", WorkerAgent: "fern"}}, nil
	}
	var gotRef string
	srv.opts.RevokeToken = func(_ context.Context, ref string) (model.APIToken, error) {
		gotRef = ref
		return model.APIToken{ID: 7, Prefix: "ptm_w_abc", RevokedAt: "2026-12-12T00:00:00Z"}, nil
	}
	var l struct {
		Tokens []model.APIToken
		Count  int
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "tokens"}, &l)
	if l.Count != 1 || l.Tokens[0].WorkerTask != "FB-1" || l.Tokens[0].WorkerAgent != "fern" {
		t.Fatalf("tokens = %+v", l)
	}
	var r struct {
		OK    bool
		Token model.APIToken
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "revoke_token", "token": "ptm_w_abc"}, &r)
	if gotRef != "ptm_w_abc" || !r.OK || r.Token.RevokedAt == "" {
		t.Fatalf("revoke ref %q reply %+v", gotRef, r)
	}
	if got := allText(t, srv, "ptm_team", map[string]any{"action": "revoke_token", "token": " "}); !strings.Contains(got, "token is required") {
		t.Fatalf("blank token: %s", got)
	}
}

// Hierarchical task branches (PTM-529, PTM-530): git_branch for a child task sends its
// parent tasks' branches nearest first and defaults its parent branch to the nearest one;
// a merge keeps the recorded parent and carries the chain.
func TestGitActionsSendAncestorBranchChain(t *testing.T) {
	srv, _ := feedbackServer(t)
	epic := addTask(t, srv, map[string]any{"title": "Epic", "kind": "epic"})
	mid := addTask(t, srv, map[string]any{"title": "Middle", "parent": epic.Key})
	leaf := addTask(t, srv, map[string]any{"title": "Leaf", "parent": mid.Key})
	top := addTask(t, srv, map[string]any{"title": "Top-level"})

	ag, err := srv.store.JoinTeam(context.Background(), model.JoinRequest{
		Project: "FB", SessionKey: "t3:th-chain", Provider: "claude", Machine: "mac", Worktree: "/repo", Thread: "th-chain",
	})
	if err != nil {
		t.Fatal(err)
	}
	var seen []model.LinkCommand
	srv.opts.LinkState = func() (bool, bool) { return true, false }
	srv.opts.MachineLinked = func(m string) bool { return m == "mac" }
	srv.opts.RunLinkCommand = func(_ context.Context, _ string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
		seen = append(seen, cmd)
		if cmd.Kind == model.LinkCmdGitMerge {
			return model.LinkCommandResult{OK: true, Result: json.RawMessage(`{"status":"queued"}`)}, nil
		}
		return model.LinkCommandResult{OK: true, Result: json.RawMessage(`{"branch":"x","parent_branch":"y"}`)}, nil
	}
	lastBranch := func() model.GitBranchPayload {
		var p model.GitBranchPayload
		if err := json.Unmarshal(seen[len(seen)-1].Payload, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	created := func(key string) string {
		tk, err := srv.store.GetTask(context.Background(), "FB", key)
		if err != nil || tk.CreatedAt == "" {
			t.Fatalf("task %s: created %q, err %v", key, tk.CreatedAt, err)
		}
		return tk.CreatedAt
	}
	want := []model.BranchAncestor{
		{TaskKey: mid.Key, Branch: model.TaskBranchName(mid.Key), TaskCreatedAt: created(mid.Key)},
		{TaskKey: epic.Key, Branch: model.TaskBranchName(epic.Key), TaskCreatedAt: created(epic.Key)},
	}

	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "git_branch", "agent": ag.Name, "task": leaf.Key}, nil)
	if p := lastBranch(); !reflect.DeepEqual(p.Ancestors, want) || p.ParentBranch != want[0].Branch || p.BaseBranch != "" || p.TaskCreatedAt != created(leaf.Key) {
		t.Fatalf("leaf git.branch payload = %+v", p)
	}

	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "git_branch", "agent": ag.Name, "task": leaf.Key, "parent_branch": "develop"}, nil)
	if p := lastBranch(); !reflect.DeepEqual(p.Ancestors, want) || p.ParentBranch != want[0].Branch || p.BaseBranch != "develop" {
		t.Fatalf("leaf git.branch with base payload = %+v", p)
	}

	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "git_branch", "agent": ag.Name, "task": top.Key, "parent_branch": "release/v1"}, nil)
	if p := lastBranch(); len(p.Ancestors) != 0 || p.ParentBranch != "release/v1" || p.BaseBranch != "" {
		t.Fatalf("top-level git.branch payload = %+v", p)
	}

	mustToolJSON(t, srv, "ptm_team", map[string]any{"action": "git_merge", "agent": ag.Name, "task": leaf.Key}, nil)
	var mp model.GitMergePayload
	if err := json.Unmarshal(seen[len(seen)-1].Payload, &mp); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(mp.Ancestors, want) || mp.ParentBranch != "" {
		t.Fatalf("leaf git.merge payload = %+v", mp)
	}
}

// PTM-533: a ptm_done that closes a parent task hands it to the Lander, which sends git.land
// to the caller's ptm-link machine.
func TestPtmDoneLandsTheParentItClosed(t *testing.T) {
	srv, _ := feedbackServer(t)
	epic := addTask(t, srv, map[string]any{"title": "Epic", "kind": "epic"})
	leaf := addTask(t, srv, map[string]any{"title": "Leaf", "parent": epic.Key})
	ag, err := srv.store.JoinTeam(context.Background(), model.JoinRequest{
		Project: "FB", SessionKey: "t3:th-land", Provider: "claude", Machine: "mac", Worktree: "/repo", Thread: "th-land",
	})
	if err != nil {
		t.Fatal(err)
	}
	var landed []model.GitLandPayload
	srv.opts.MachineLinked = func(m string) bool { return m == "mac" }
	srv.opts.Lander = &landing.Lander{Store: srv.store, Sync: true, Run: func(_ context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
		var p model.GitLandPayload
		_ = json.Unmarshal(cmd.Payload, &p)
		if machine != "mac" || cmd.Kind != model.LinkCmdGitLand {
			t.Fatalf("land sent %s to %s", cmd.Kind, machine)
		}
		landed = append(landed, p)
		return model.LinkCommandResult{OK: true, Result: json.RawMessage(`{"status":"merged","short_sha":"abc","parent_branch":"main"}`)}, nil
	}}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": leaf.Key, "agent": ag.Name, "brief": true}, nil)
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": leaf.Key, "agent": ag.Name, "resolution": "done"}, nil)
	if len(landed) != 1 || landed[0].TaskKey != epic.Key || landed[0].Branch != model.TaskBranchName(epic.Key) {
		t.Fatalf("landed = %+v", landed)
	}
}
