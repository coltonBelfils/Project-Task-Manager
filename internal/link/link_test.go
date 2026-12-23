package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/db"
	"ptm/internal/db/dbtest"
	linkgit "ptm/internal/link/git"
	"ptm/internal/link/runner"
	linkverify "ptm/internal/link/verify"
	"ptm/internal/model"
	"ptm/internal/projpath"
	"ptm/internal/remote"
	"ptm/internal/store"
)

// fakeConnector stands in for T3.
type fakeConnector struct {
	mu        sync.Mutex
	state     string
	err       error
	delivered []string
	onOpen    func() string
}

func (f *fakeConnector) State(context.Context, Target) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state, f.err
}
func (f *fakeConnector) Deliver(_ context.Context, t Target, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delivered = append(f.delivered, t.Thread+": "+text)
	return f.err
}
func (f *fakeConnector) Open(context.Context, Target) string {
	f.mu.Lock()
	fn := f.onOpen
	f.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return "https://example.com/thread"
}
func (f *fakeConnector) set(state string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state, f.err = state, err
}
func (f *fakeConnector) got() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.delivered, "\n")
}

type world struct {
	t      *testing.T
	app    *remote.App
	userID int64
	st     *store.Store
	d      *Daemon
	t3     *fakeConnector
	socket string
	repo   string
}

// newWorld runs a ptm server and a ptm-link against temporary files.
func newWorld(t *testing.T, opts ...func(*Daemon)) *world {
	t.Helper()
	tok, _ := store.GenerateToken()
	dir := t.TempDir()
	dbtest.File(t, filepath.Join(dir, "ptm.db"))
	app, err := remote.New(remote.Config{DBPath: filepath.Join(dir, "ptm.db"), Bootstrap: &remote.Bootstrap{Handle: "admin", TokenSHA256: store.HashToken(tok)}})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Open(filepath.Join(dir, "ptm.db"))
	if err != nil {
		t.Fatal(err)
	}
	users, err := store.NewAccounts(conn).Authenticate(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	st := store.ForUser(conn, users.ID)
	if _, err := st.CreateProject(context.Background(), store.CreateProjectInput{Key: "TM", Name: "Team"}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.Handler())
	sock, err := os.MkdirTemp("", "link") // t.TempDir can be too long for a socket path
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, app: app, userID: users.ID, st: st, t3: &fakeConnector{state: model.AgentIdle}, socket: filepath.Join(sock, "s", "l.sock"), repo: filepath.Join(dir, "repo")}
	if err := os.MkdirAll(filepath.Join(w.repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	var logMu sync.Mutex
	logClosed := false
	logf := func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		if !logClosed {
			t.Logf(format, args...)
		}
	}
	w.d = &Daemon{Client: Client{Server: srv.URL + "/mcp", Token: tok}, Machine: "pi", T3: w.t3, Logf: logf,
		NoProviderProbe: true} // never call real model providers from tests
	for _, o := range opts {
		o(w.d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.d.Run(ctx, w.socket) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		srv.CloseClientConnections()
		srv.Close()
		logMu.Lock()
		logClosed = true
		logMu.Unlock()
		_ = app.Close()
		_ = conn.Close()
		_ = os.RemoveAll(sock)
	})
	w.until("the daemon connects", func() bool { w.d.mu.Lock(); defer w.d.mu.Unlock(); return w.d.online })
	return w
}

func (w *world) until(what string, f func() bool) {
	w.t.Helper()
	// Generous: a loaded machine (the Pi at load ~37) can take many seconds per round trip, and
	// a condition that holds returns at once (PTM-479).
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if f() {
			return
		}
	}
	w.t.Fatalf("timed out waiting until %s", what)
}

// hook runs one hook as the agent in a T3 thread and returns its output.
func (w *world) hook(provider, thread, input string) string {
	w.t.Helper()
	w.t.Setenv("T3CODE_THREAD_ID", thread)
	var out strings.Builder
	RunHook(provider, "TM", w.socket, strings.NewReader(strings.ReplaceAll(input, "REPO", w.repo)), &out)
	if !json.Valid([]byte(out.String())) {
		w.t.Fatalf("hook output is not JSON: %q", out.String())
	}
	return out.String()
}

func (w *world) claude(thread, event, more string) string {
	w.t.Helper()
	return w.hook("claude", thread, `{"hook_event_name":"`+event+`","session_id":"`+thread+`","cwd":"REPO"`+more+`}`)
}

func (w *world) agy(thread, event, more string) string {
	w.t.Helper()
	return w.hook("antigravity", thread, `{"hookEventName":"`+event+`","conversationId":"`+thread+`","workspacePaths":["REPO"]`+more+`}`)
}

func (w *world) name(thread string) string {
	w.t.Helper()
	var name string
	w.until(thread+" has joined", func() bool {
		w.d.mu.Lock()
		defer w.d.mu.Unlock()
		if s := w.d.sessions["t3:"+thread]; s != nil {
			name = s.name
		}
		return name != ""
	})
	return name
}

func (w *world) send(from, to, body string, reply bool) {
	w.t.Helper()
	if _, err := w.st.SendTeamMessage(context.Background(), store.SendInput{Project: "TM", From: from, To: to, Body: body, NeedsReply: reply}); err != nil {
		w.t.Fatal(err)
	}
	if to != "" {
		w.until(to+" has the message", func() bool {
			return strings.Contains(w.t3.got(), body) || strings.Contains(w.waiting(), body)
		})
	}
}

// hold gives the agent a task, so the end of its turn leaves it on the team (idle) rather
// than ending it.
func (w *world) hold(agent string) {
	w.t.Helper()
	ctx := context.Background()
	tk, err := w.st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "Held by " + agent})
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.st.StartTask(store.WithAgent(ctx, agent), "TM", tk.Key, false, model.OwnerAgent, agent); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) waiting() string {
	w.d.mu.Lock()
	defer w.d.mu.Unlock()
	var b strings.Builder
	for _, s := range w.d.sessions {
		for _, m := range s.inbox {
			b.WriteString(m.Body + "\n")
		}
	}
	return b.String()
}

func TestMessagesReachBusyStoppingAndIdleAgents(t *testing.T) {
	w := newWorld(t)
	start := w.claude("one", "SessionStart", "")
	a := w.name("one")
	if !strings.Contains(start, a) || !strings.Contains(start, "additionalContext") {
		t.Fatalf("session start: %s", start)
	}
	w.agy("two", "PreInvocation", "")
	b := w.name("two")
	if got := w.agy("two", "PreInvocation", ""); !strings.Contains(got, "injectSteps") || !strings.Contains(got, b) {
		t.Fatalf("antigravity intro: %s", got)
	}

	w.hold(a)
	w.hold(b)

	// Busy: at the end of the current step, once, and never inside a subagent.
	w.send(b, a, "while busy", false)
	if got := w.claude("one", "PostToolUse", `,"agent_id":"helper"`); strings.Contains(got, "while busy") {
		t.Fatalf("a subagent got the message: %s", got)
	}
	if got := w.claude("one", "PostToolUse", ""); !strings.Contains(got, "while busy") || !strings.Contains(got, "Not from the user") {
		t.Fatalf("busy: %s", got)
	}
	if got := w.claude("one", "PostToolUse", ""); got != "{}\n" {
		t.Fatalf("delivered twice: %s", got)
	}

	// Already read through a ptm reply: not repeated.
	w.send(b, a, "read elsewhere", false)
	if _, err := w.st.TakeUnread(context.Background(), a, 10); err != nil {
		t.Fatal(err)
	}
	if got := w.claude("one", "PostToolUse", ""); got != "{}\n" {
		t.Fatalf("repeated a read message: %s", got)
	}

	// Stopping: a direct message keeps the agent going, a broadcast does not.
	w.send(a, b, "before you go", false)
	if got := w.agy("two", "Stop", ""); !strings.Contains(got, `"continue"`) || !strings.Contains(got, "before you go") {
		t.Fatalf("antigravity stop: %s", got)
	}
	w.send(b, a, "before you go too", false)
	if got := w.claude("one", "Stop", ""); !strings.Contains(got, `"block"`) || !strings.Contains(got, "before you go too") {
		t.Fatalf("claude stop: %s", got)
	}
	w.send(a, "", "to everyone", false)
	w.until("the broadcast arrives", func() bool { return strings.Contains(w.waiting(), "to everyone") })
	if got := w.agy("two", "Stop", ""); got != "{\"decision\":\"\"}\n" {
		t.Fatalf("antigravity stop with a broadcast: %s", got)
	}

	// Idle: only a message that needs a reply wakes it, and brings the rest along.
	w.send(a, b, "no hurry", false)
	time.Sleep(3 * wakeTick)
	if got := w.t3.got(); got != "" {
		t.Fatalf("woken without need: %s", got)
	}
	w.send(a, b, "need you", true)
	w.until("it is woken", func() bool { return strings.Contains(w.t3.got(), "need you") })
	if got := w.t3.got(); !strings.HasPrefix(got, "two: Sent by ptm-link") || !strings.Contains(got, "to everyone") || !strings.Contains(got, "no hurry") {
		t.Fatalf("wake: %s", got)
	}

	// The answer to a question wakes the agent that asked it; what follows does not.
	w.claude("one", "Stop", "")
	w.send(b, a, "the answer", false)
	w.until("the answer wakes it", func() bool { return strings.Contains(w.t3.got(), "the answer") })
	w.claude("one", "Stop", "")
	w.send(b, a, "an afterthought", false)
	time.Sleep(3 * wakeTick)
	if strings.Contains(w.t3.got(), "an afterthought") {
		t.Fatal("a message after the answer woke it")
	}

	// A failed wake keeps the message for the next hook.
	w.agy("two", "Stop", "")
	w.t3.set("", errors.New("t3 is down"))
	w.send(a, b, "lost?", true)
	time.Sleep(3 * wakeTick)
	if got := w.agy("two", "PreInvocation", ""); !strings.Contains(got, "lost?") {
		t.Fatalf("message lost after a failed wake: %s", got)
	}

	// Interrupted: another agent may not wake it, the user may.
	w.t3.set(model.AgentInterrupted, nil)
	w.agy("two", "Stop", `,"terminationReason":"USER_CANCELED"`)
	w.until("the server knows", func() bool {
		ag, _ := w.st.ListAgents(context.Background(), "TM")
		// Joins run in the background, so either agent may have registered first.
		return slices.ContainsFunc(ag, func(x model.Agent) bool { return x.Name == b && x.State == model.AgentInterrupted })
	})
	w.send(a, b, "agent calling", true)
	time.Sleep(3 * wakeTick)
	if strings.Contains(w.t3.got(), "agent calling") {
		t.Fatal("an agent woke an interrupted agent")
	}
	w.d.mu.Lock()
	w.d.sessions["t3:two"].nextWake = time.Time{}
	w.d.mu.Unlock()
	w.send("", b, "user calling", false)
	w.until("the user wakes it", func() bool {
		w.d.mu.Lock()
		w.d.sessions["t3:two"].nextWake = time.Time{}
		w.d.mu.Unlock()
		return strings.Contains(w.t3.got(), "user calling")
	})
}

func TestEditChecks(t *testing.T) {
	w := newWorld(t)
	// A second worktree of the same repository.
	wt := filepath.Join(filepath.Dir(w.repo), "wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+w.repo+"/.git/worktrees/wt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"one", "two"} {
		w.claude(s, "SessionStart", "")
	}
	a := w.name("one")
	edit := func(path string) string { return `,"tool_name":"Edit","tool_input":{"file_path":"` + path + `"}` }

	if got := w.claude("one", "PreToolUse", edit("REPO/src/a.go")); got != "{}\n" {
		t.Fatalf("first edit: %s", got)
	}
	if got := w.claude("two", "PreToolUse", edit("REPO/src/a.go")); !strings.Contains(got, `"deny"`) || !strings.Contains(got, a) {
		t.Fatalf("same checkout, at once: %s", got)
	}
	holds := func(path string) func() bool {
		return func() bool {
			w.d.mu.Lock()
			defer w.d.mu.Unlock()
			for _, ag := range w.d.agents {
				for _, f := range ag.Files {
					if f.Path == path {
						return true
					}
				}
			}
			return false
		}
	}
	w.until("the snapshot has the edit", holds("src/a.go"))
	w.d.mu.Lock()
	w.d.edits = nil
	w.d.mu.Unlock()
	w.agy("three", "PreInvocation", "")
	w.name("three")
	got := w.agy("three", "PreToolUse", `,"toolCall":{"name":"edit_file","args":{"TargetFile":"REPO/src/a.go"}}`)
	if !strings.Contains(got, `"deny"`) || !strings.Contains(got, a) {
		t.Fatalf("antigravity, same checkout: %s", got)
	}
	if got := w.agy("three", "PreToolUse", `,"toolCall":{"name":"run_command","args":{"path":"REPO/src/a.go"}}`); got != "{\"decision\":\"allow\"}\n" {
		t.Fatalf("antigravity, not an edit: %s", got)
	}

	// Another worktree: allowed, with one warning. A new file in a new directory works too.
	if got := w.claude("two", "PreToolUse", edit(wt+"/src/a.go")); got != "{}\n" {
		t.Fatalf("other worktree: %s", got)
	}
	if got := w.claude("two", "PostToolUse", ""); strings.Count(got, "has also edited src/a.go") != 1 {
		t.Fatalf("warning: %s", got)
	}
	w.claude("two", "PreToolUse", edit(wt+"/src/a.go"))
	if got := w.claude("two", "PostToolUse", ""); got != "{}\n" {
		t.Fatalf("warned twice: %s", got)
	}

	// An exclusive claim blocks every worktree, until it is released.
	if _, err := w.st.ClaimFiles(context.Background(), a, []string{"db"}); err != nil {
		t.Fatal(err)
	}
	w.until("the snapshot has the claim", holds("db"))
	if got := w.claude("two", "PreToolUse", edit(wt+"/db/new/1.sql")); !strings.Contains(got, `"deny"`) {
		t.Fatalf("exclusive: %s", got)
	}
	if got := w.claude("two", "PreToolUse", edit("/etc/hosts")); got != "{}\n" {
		t.Fatalf("outside the repository: %s", got)
	}
	patch := `,"tool_name":"apply_patch","tool_input":{"command":"*** Begin Patch\n*** Add File: db/2.sql\n+x\n*** End Patch"}`
	if got := w.hook("codex", "two", `{"hook_event_name":"PreToolUse","session_id":"two","cwd":"REPO"`+patch+`}`); !strings.Contains(got, `"deny"`) {
		t.Fatalf("codex patch: %s", got)
	}
}

func TestHooksWithoutDaemon(t *testing.T) {
	for _, c := range []struct{ provider, in, want string }{
		{"claude", `{"hook_event_name":"PostToolUse","session_id":"s","cwd":"/"}`, "{}\n"},
		{"claude", `{"hook_event_name":"Stop","session_id":"s","cwd":"/"}`, "{}\n"},
		{"claude", `not json`, "{}\n"},
		{"antigravity", `{"hookEventName":"PreToolUse","conversationId":"s","toolCall":{"name":"edit_file","args":{"path":"/x"}}}`, "{\"decision\":\"allow\"}\n"},
		{"antigravity", `{"hookEventName":"Stop","conversationId":"s"}`, "{\"decision\":\"\"}\n"},
		{"antigravity", `{"hookEventName":"PreInvocation","conversationId":"s"}`, "{}\n"},
	} {
		var out strings.Builder
		RunHook(c.provider, "TM", filepath.Join(t.TempDir(), "none.sock"), strings.NewReader(c.in), &out)
		if out.String() != c.want {
			t.Errorf("%s %s: got %q, want %q", c.provider, c.in, out.String(), c.want)
		}
	}
}

// User-level hooks pass no project: the main checkout's path finds it, and a repository
// without one is left alone.
func TestHooksFindTheirProject(t *testing.T) {
	w := newWorld(t)
	other := filepath.Join(filepath.Dir(w.repo), "other")
	if err := os.MkdirAll(filepath.Join(other, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(thread, dir string) {
		t.Setenv("T3CODE_THREAD_ID", thread)
		var out strings.Builder
		RunHook("claude", "", w.socket, strings.NewReader(`{"hook_event_name":"UserPromptSubmit","session_id":"`+thread+`","cwd":"`+dir+`"}`), &out)
	}
	run("t-other", other)
	w.until("the join fails", func() bool {
		w.d.mu.Lock()
		defer w.d.mu.Unlock()
		s := w.d.sessions["t3:t-other"]
		return s != nil && s.joining == nil && time.Until(s.retryJoin) > 5*time.Minute
	})

	// A linked worktree of the repository, somewhere else.
	wt := filepath.Join(t.TempDir(), "wt")
	if err := os.MkdirAll(filepath.Join(w.repo, ".git", "worktrees", "wt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+filepath.Join(w.repo, ".git", "worktrees", "wt")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := w.repo
	if _, err := w.st.UpdateProject(context.Background(), "TM", store.UpdateProjectInput{RootPath: &root}); err != nil {
		t.Fatal(err)
	}
	run("t-wt", wt)
	if name := w.name("t-wt"); name == "" {
		t.Fatal("no name")
	}
	realWT, err := filepath.EvalSymlinks(wt) // the session keeps the real path (/private/var on macOS)
	if err != nil {
		t.Fatal(err)
	}
	w.d.mu.Lock()
	defer w.d.mu.Unlock()
	if s := w.d.sessions["t3:t-wt"]; s.project != "TM" || s.root != realWT {
		t.Fatalf("session %+v", s)
	}
}

func TestIntroFlagsStaleToolsAndOldInstructions(t *testing.T) {
	root := t.TempDir()
	d := &Daemon{}
	intro := func() string {
		s := &session{name: "blue", project: "TM", intro: true, root: root}
		r, _ := d.introLocked(s)
		return r.Text
	}
	if got := intro(); !strings.Contains(got, `agent: "blue"`) || !strings.Contains(got, "restart the session") || strings.Contains(got, "refresh") {
		t.Fatalf("intro without AGENTS.md: %s", got)
	}
	old := "# Repo\n\n## Project Task Tracking (ptm)\n\nStart every session with `ptm_next`.\n"
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := intro(); !strings.Contains(got, "AGENTS.md has ptm instructions from before") || !strings.Contains(got, `ptm_guide {topic: "setup", project: "TM"}`) {
		t.Fatalf("intro with old AGENTS.md: %s", got)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(old+"- read `ptm_guide {topic: \"team\"}`\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := intro(); strings.Contains(got, "refresh") {
		t.Fatalf("intro with current AGENTS.md: %s", got)
	}
}

func TestWakeErrorReportedAndCleared(t *testing.T) {
	w := newWorld(t)
	w.claude("one", "SessionStart", "")
	w.agy("two", "PreInvocation", "")
	a, b := w.name("one"), w.name("two")
	w.hold(a)
	w.hold(b)

	w.t3.set(model.AgentIdle, nil)
	w.agy("two", "Stop", "")
	w.until("b is idle", func() bool {
		ag, _ := w.st.ListAgents(context.Background(), "TM")
		return slices.ContainsFunc(ag, func(x model.Agent) bool { return x.Name == b && x.State == model.AgentIdle })
	})

	// Failing connector reports wake_error without altering last_active_at.
	w.t3.set("", errors.New("t3 connector offline"))
	w.send(a, b, "need answer", true)
	w.until("wake_error recorded", func() bool {
		ag, err := w.st.GetAgent(context.Background(), b)
		return err == nil && strings.Contains(ag.WakeError, "t3 connector offline")
	})

	// Next real activity clears wake_error.
	w.t3.set(model.AgentIdle, nil)
	w.agy("two", "PreInvocation", "")
	w.until("wake_error cleared", func() bool {
		ag, err := w.st.GetAgent(context.Background(), b)
		return err == nil && ag.WakeError == ""
	})
}

func TestRateLimitHookPausesWakeAndRecovers(t *testing.T) {
	w := newWorld(t)
	w.claude("one", "SessionStart", "")
	w.agy("two", "PreInvocation", "")
	a, b := w.name("one"), w.name("two")
	w.t3.set(model.AgentIdle, nil)

	// Claude StopFailure sets rate_limited, status_note, and future resume_at while pausing agent wakes.
	future := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second)
	stopReply := w.claude("one", "StopFailure", `,"error":"rate_limit","error_details":"Rate limit reached until `+future.Format(time.RFC3339)+`"`)
	if stopReply != "{}\n" {
		t.Fatalf("claude StopFailure reply = %q, want {}", stopReply)
	}
	w.until("a is rate_limited with resume_at", func() bool {
		ag, err := w.st.GetAgent(context.Background(), a)
		return err == nil && ag.State == model.AgentRateLimited &&
			strings.Contains(ag.StatusNote, "rate_limit") && ag.ResumeAt == future.Format(time.RFC3339)
	})

	w.send(b, a, "can you check this?", true)
	time.Sleep(750 * time.Millisecond)
	if strings.Contains(w.t3.got(), "one:") {
		t.Fatalf("rate-limited agent should not be woken before resume_at: %s", w.t3.got())
	}

	// Antigravity MAX_TOKEN_BUDGET_EXCEEDED sets rate_limited and returns {"decision":""}.
	agyReply := w.agy("two", "Stop", `,"terminationReason":"MAX_TOKEN_BUDGET_EXCEEDED"`)
	if agyReply != "{\"decision\":\"\"}\n" {
		t.Fatalf("antigravity token budget Stop reply = %q", agyReply)
	}
	w.until("b is rate_limited", func() bool {
		ag, err := w.st.GetAgent(context.Background(), b)
		return err == nil && ag.State == model.AgentRateLimited && ag.StatusNote == "max_token_budget_exceeded"
	})

	// User ResumeWaking clears rate_limited on the server and ptm-link adopts idle without reverting.
	if err := w.st.ResumeWaking(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	w.until("daemon adopts resumed state for b", func() bool {
		w.d.mu.Lock()
		defer w.d.mu.Unlock()
		s := w.d.sessions["t3:two"]
		return s != nil && s.state == model.AgentIdle
	})

	// Once resume_at passes, ptm-link wakes the waiting agent automatically.
	soon := time.Now().UTC().Add(1200 * time.Millisecond).Truncate(time.Second)
	if _, err := w.st.ReportAgent(context.Background(), model.TeamEvent{
		Agent: a, State: model.AgentRateLimited, StatusNote: "rate_limit", ResumeAt: soon.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	w.d.mu.Lock()
	if s := w.d.sessions["t3:one"]; s != nil {
		s.resumeAt = soon
		s.nextWake = soon
	}
	w.d.mu.Unlock()
	w.until("a is woken after resume_at passes", func() bool {
		return strings.Contains(w.t3.got(), "one:") && strings.Contains(w.t3.got(), "can you check this?")
	})

	// Real hook activity clears any rate_limited state, status_note, and resume_at.
	w.claude("one", "StopFailure", `,"error":"rate_limit","error_details":"resets in 20 minutes"`)
	w.until("a re-enters rate_limited", func() bool {
		ag, err := w.st.GetAgent(context.Background(), a)
		return err == nil && ag.State == model.AgentRateLimited
	})
	w.claude("one", "UserPromptSubmit", "")
	w.until("a clears rate_limited on hook activity", func() bool {
		ag, err := w.st.GetAgent(context.Background(), a)
		return err == nil && ag.State == model.AgentBusy && ag.StatusNote == "" && ag.ResumeAt == ""
	})
}

// TestEventRightAfterBindReachesBoundAgent: PTM-414. A launched thread's first hook joins a
// stray agent; the bind then retires it. A StopFailure the session sends under the stray name
// before ptm-link has seen the bind still rate-limits the bound agent instead of a lost 404.
func TestEventRightAfterBindReachesBoundAgent(t *testing.T) {
	w := newWorld(t)
	w.claude("one", "SessionStart", "")
	stray := w.name("one")
	ctx := context.Background()
	if _, err := w.st.JoinTeam(ctx, model.JoinRequest{Project: "TM", Name: "fern"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.BindAgentSession(ctx, model.BindSessionRequest{Agent: "fern", SessionKey: "t3:one"}); err != nil {
		t.Fatal(err)
	}
	w.d.mu.Lock()
	still := w.d.sessions["t3:one"].name
	w.d.mu.Unlock()
	if still != stray {
		t.Skipf("ptm-link saw the bind before the hook (%s); nothing to test", still)
	}
	w.claude("one", "StopFailure", `,"error":"rate_limit","error_details":"resets in 20 minutes"`)
	// It must land on its own, not through the re-report after ptm-link's next agents update
	// (every teamAgents) renames the session.
	for end := time.Now().Add(1200 * time.Millisecond); ; time.Sleep(20 * time.Millisecond) {
		ag, err := w.st.GetAgent(ctx, "fern")
		if err == nil && ag.State == model.AgentRateLimited && strings.Contains(ag.StatusNote, "rate_limit") {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the StopFailure sent as %s did not reach fern: %+v %v", stray, ag, err)
		}
	}
}

// TestBroadcastsWaitForSomethingAddressed: feedback #19. A plain broadcast is not injected on
// its own after a step; it comes along, in order, with the next direct message.
func TestBroadcastsWaitForSomethingAddressed(t *testing.T) {
	w := newWorld(t)
	w.claude("one", "SessionStart", "")
	a := w.name("one")
	w.agy("two", "PreInvocation", "")
	b := w.name("two")

	w.send(b, "", "status: all green", false)
	w.until("the broadcast arrives", func() bool { return strings.Contains(w.waiting(), "status: all green") })
	if got := w.claude("one", "PostToolUse", ""); got != "{}\n" {
		t.Fatalf("a fresh broadcast was injected on its own: %s", got)
	}
	w.send(b, a, "please review", false)
	got := w.claude("one", "PostToolUse", "")
	first, second := strings.Index(got, "status: all green"), strings.Index(got, "please review")
	if first < 0 || second < first || strings.Count(got, "Delivered by ptm-link") != 1 || strings.Count(got, "Mention these") != 1 {
		t.Fatalf("want broadcast then direct message in one batch with one header and one reminder: %s", got)
	}
}

func TestOnlyFreshBroadcasts(t *testing.T) {
	now := time.Now()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }
	bc := model.TeamMessage{FromRole: "agent", From: "b", CreatedAt: at(time.Minute)}
	if !onlyFreshBroadcasts([]model.TeamMessage{bc}, now) {
		t.Fatal("a fresh broadcast is held")
	}
	old := bc
	old.CreatedAt = at(broadcastHold + time.Second)
	direct, ask, user := bc, bc, bc
	direct.To, ask.NeedsReply, user.FromRole = "a", true, "user"
	for name, inbox := range map[string][]model.TeamMessage{"old": {old}, "direct": {bc, direct}, "needs reply": {ask}, "user": {user}, "empty": nil} {
		if onlyFreshBroadcasts(inbox, now) {
			t.Errorf("%s: should be delivered", name)
		}
	}
}

func TestDaemonGitLifecycle(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "")
	t.Setenv("GIT_AUTHOR_EMAIL", "")

	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=Daemon Test",
			"GIT_AUTHOR_EMAIL=daemon@example.com",
			"GIT_COMMITTER_NAME=Daemon Test",
			"GIT_COMMITTER_EMAIL=daemon@example.com",
		)
		var out, stderr bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %s: %v\nstderr: %s", strings.Join(args, " "), err, stderr.String())
		}
		return strings.TrimSpace(out.String())
	}

	w := newWorld(t)
	if err := os.RemoveAll(filepath.Join(w.repo, ".git")); err != nil {
		t.Fatal(err)
	}
	bareDir := filepath.Join(t.TempDir(), "origin.git")
	run(t.TempDir(), "init", "--bare", bareDir)
	run(w.repo, "init", "-b", "main")
	run(w.repo, "config", "user.name", "Daemon Test")
	run(w.repo, "config", "user.email", "daemon@example.com")
	if err := os.WriteFile(filepath.Join(w.repo, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(w.repo, "add", "README.md")
	run(w.repo, "commit", "-m", "init")
	run(w.repo, "remote", "add", "origin", bareDir)
	run(w.repo, "push", "-u", "origin", "main")
	run(bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	run(w.repo, "fetch", "origin")

	ctx := context.Background()
	w.claude("one", "SessionStart", "")
	a := w.name("one")

	wt, err := w.d.GitPrepareWorktree(ctx, a, linkgit.PrepareWorktreeOptions{
		TaskKey: "PTM-271",
		Fetch:   true,
	})
	if err != nil {
		t.Fatalf("GitPrepareWorktree: %v", err)
	}
	if wt.Branch != "ptm-271" || wt.ParentBranch != "main" {
		t.Fatalf("unexpected worktree result: %+v", wt)
	}
	ag, err := w.st.GetAgent(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if ag.Worktree != wt.WorktreePath {
		t.Fatalf("server agent worktree = %q, want %q", ag.Worktree, wt.WorktreePath)
	}

	// Write two tracked agent files and one unrelated stray file in the worktree.
	for _, rel := range []string{"src/a.go", "src/b.go", "stray.txt"} {
		full := filepath.Join(wt.WorktreePath, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("content of "+rel+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Record edits via PreToolUse hooks running inside the worktree.
	t.Setenv("T3CODE_THREAD_ID", "one")
	for _, rel := range []string{"src/a.go", "src/b.go"} {
		var out strings.Builder
		input := `{"hook_event_name":"PreToolUse","session_id":"one","cwd":"` + wt.WorktreePath + `","tool_name":"Edit","tool_input":{"file_path":"` + filepath.Join(wt.WorktreePath, rel) + `"}}`
		RunHook("claude", "TM", w.socket, strings.NewReader(input), &out)
		if out.String() != "{}\n" {
			t.Fatalf("PreToolUse %s: %s", rel, out.String())
		}
	}

	st, err := w.d.GitStatus(ctx, a, "")
	if err != nil || !st.Dirty {
		t.Fatalf("GitStatus: st=%+v err=%v", st, err)
	}

	// Commit with empty Files/AgentFiles so Daemon uses SessionEditedFiles.
	commitRes, err := w.d.GitCommit(ctx, a, linkgit.CommitOptions{
		TaskKey:   "PTM-271",
		TaskTitle: "daemon checkpoint",
	})
	if err != nil {
		t.Fatalf("GitCommit: %v", err)
	}
	if commitRes.Message != "PTM-271: daemon checkpoint" {
		t.Fatalf("unexpected commit message: %q", commitRes.Message)
	}
	if !slices.Equal(commitRes.Files, []string{"src/a.go", "src/b.go"}) {
		t.Fatalf("committed files = %v, want [src/a.go src/b.go]", commitRes.Files)
	}
	if !slices.Equal(commitRes.Remaining, []string{"stray.txt"}) {
		t.Fatalf("remaining = %v, want [stray.txt]", commitRes.Remaining)
	}
	// Check the session's own record: SessionEditedFiles falls back to the server's snapshot of
	// the agent's files, which may or may not have caught up with the edits yet (PTM-479).
	w.d.mu.Lock()
	var rem map[string]struct{}
	if s := w.d.sessionByAgentLocked(a); s != nil {
		rem = s.edited[projpath.Resolve(wt.WorktreePath)]
	}
	w.d.mu.Unlock()
	if len(rem) != 0 {
		t.Fatalf("expected session edits cleared after commit, got %v", rem)
	}

	// Remove stray file, fast-forward main, and tear down through Daemon.
	if err := os.Remove(filepath.Join(wt.WorktreePath, "stray.txt")); err != nil {
		t.Fatal(err)
	}
	run(w.repo, "merge", "--ff-only", "ptm-271")

	td, err := w.d.GitTeardown(ctx, a, linkgit.TeardownOptions{Branch: "ptm-271"})
	if err != nil {
		t.Fatalf("GitTeardown: %v", err)
	}
	if !td.WorktreeRemoved || !td.BranchDeleted || !td.RecordRemoved {
		t.Fatalf("unexpected teardown result: %+v", td)
	}
	w.d.mu.Lock()
	s := w.d.sessions["t3:one"]
	var root string
	if s != nil {
		root = s.root
	}
	w.d.mu.Unlock()
	if root != wt.MainRoot {
		t.Fatalf("expected session root reset to %q, got %q", wt.MainRoot, root)
	}
}

func TestDaemonGitMergeLifecycle(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "")
	t.Setenv("GIT_AUTHOR_EMAIL", "")

	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=Daemon Test",
			"GIT_AUTHOR_EMAIL=daemon@example.com",
			"GIT_COMMITTER_NAME=Daemon Test",
			"GIT_COMMITTER_EMAIL=daemon@example.com",
		)
		var out, stderr bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %s: %v\nstderr: %s", strings.Join(args, " "), err, stderr.String())
		}
		return strings.TrimSpace(out.String())
	}

	w := newWorld(t)
	if err := os.RemoveAll(filepath.Join(w.repo, ".git")); err != nil {
		t.Fatal(err)
	}
	bareDir := filepath.Join(t.TempDir(), "origin.git")
	run(t.TempDir(), "init", "--bare", bareDir)
	run(w.repo, "init", "-b", "main")
	run(w.repo, "config", "user.name", "Daemon Test")
	run(w.repo, "config", "user.email", "daemon@example.com")
	if err := os.WriteFile(filepath.Join(w.repo, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(w.repo, "add", "README.md")
	run(w.repo, "commit", "-m", "init")
	run(w.repo, "remote", "add", "origin", bareDir)
	run(w.repo, "push", "-u", "origin", "main")
	run(bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	run(w.repo, "fetch", "origin")

	ctx := context.Background()
	tk, err := w.st.CreateTask(ctx, store.CreateTaskInput{
		ProjectKey:      "TM",
		Title:           "Daemon verify and merge",
		FileRefs:        []string{"work.txt", "ready.txt"},
		VerifyCmds:      []string{"test -f ready.txt"},
		FileScopePolicy: model.FileScopeStrict,
	})
	if err != nil {
		t.Fatal(err)
	}
	w.claude("one", "SessionStart", "")
	a := w.name("one")
	if _, err := w.st.StartTask(ctx, "TM", tk.Key, false, model.OwnerAgent, a); err != nil {
		t.Fatal(err)
	}

	wt, err := w.d.GitPrepareWorktree(ctx, a, linkgit.PrepareWorktreeOptions{
		TaskKey: tk.Key,
		Fetch:   true,
	})
	if err != nil {
		t.Fatalf("GitPrepareWorktree: %v", err)
	}

	// First commit lacks ready.txt so verify gate halts before pushing.
	if err := os.WriteFile(filepath.Join(wt.WorktreePath, "work.txt"), []byte("step 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := w.d.GitCommit(ctx, a, linkgit.CommitOptions{
		Files:     []string{"work.txt"},
		TaskKey:   tk.Key,
		TaskTitle: tk.Title,
	}); err != nil {
		t.Fatalf("GitCommit 1: %v", err)
	}

	failRes, err := w.d.GitMerge(ctx, a, linkgit.MergeOptions{TaskKey: tk.Key})
	if err != nil {
		t.Fatalf("GitMerge verify failure: %v", err)
	}
	if failRes.Status != linkgit.MergeStatusVerifyFailed || failRes.Pushed || failRes.Verify == nil || failRes.Verify.Passed {
		t.Fatalf("expected verify_failed without push, got %+v", failRes)
	}

	// Add ready.txt, commit, and merge again — should verify, push, ff main, record merge_done, and tear down.
	if err := os.WriteFile(filepath.Join(wt.WorktreePath, "ready.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := w.d.GitCommit(ctx, a, linkgit.CommitOptions{
		Files:     []string{"ready.txt"},
		TaskKey:   tk.Key,
		TaskTitle: tk.Title,
	}); err != nil {
		t.Fatalf("GitCommit 2: %v", err)
	}

	okRes, err := w.d.GitMerge(ctx, a, linkgit.MergeOptions{})
	if err != nil {
		t.Fatalf("GitMerge pass: %v", err)
	}
	if okRes.Status != linkgit.MergeStatusMerged || !okRes.Pushed || okRes.Teardown == nil || !okRes.Teardown.WorktreeRemoved {
		t.Fatalf("unexpected GitMerge pass result: %+v", okRes)
	}
	if got := run(bareDir, "rev-parse", "refs/heads/main"); got != okRes.CommitSHA {
		t.Fatalf("remote main = %s, want %s", got, okRes.CommitSHA)
	}

	detail, err := w.st.GetTask(ctx, "TM", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Telemetry == nil || detail.Telemetry.TotalVerifyAttempts != 2 || detail.Telemetry.VerifyPassed == nil || !*detail.Telemetry.VerifyPassed {
		t.Fatalf("expected 2 verify attempts ending passed, got %+v", detail.Telemetry)
	}

	// Check merge_done broadcast event reached team messages.
	msgs, err := w.st.TeamMessages(ctx, "TM", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	foundMergeMsg := false
	for _, m := range msgs {
		if strings.Contains(m.Body, okRes.CommitSHA) && strings.Contains(m.Body, tk.Key) {
			foundMergeMsg = true
			break
		}
	}
	if !foundMergeMsg {
		t.Fatalf("expected merge_done event message mentioning %s and %s, got %+v", tk.Key, okRes.CommitSHA, msgs)
	}

	// Conflict -> TaskResolutions lookup -> GitResumeMerge end-to-end against remote.App.
	prevTk, err := w.st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "Peer task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.CompleteTask(ctx, "TM", prevTk.Key, "Updated shared line for peer", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	confTk, err := w.st.CreateTask(ctx, store.CreateTaskInput{
		ProjectKey: "TM",
		Title:      "Conflict task",
		FileRefs:   []string{"README.md"},
	})
	if err != nil {
		t.Fatal(err)
	}
	wt2, err := w.d.GitPrepareWorktree(ctx, a, linkgit.PrepareWorktreeOptions{
		TaskKey: confTk.Key,
		Fetch:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt2.WorktreePath, "README.md"), []byte("our README\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := w.d.GitCommit(ctx, a, linkgit.CommitOptions{
		Files:     []string{"README.md"},
		TaskKey:   confTk.Key,
		TaskTitle: confTk.Title,
	}); err != nil {
		t.Fatal(err)
	}

	peer := filepath.Join(t.TempDir(), "peer")
	run(t.TempDir(), "clone", bareDir, peer)
	run(peer, "config", "user.name", "Peer")
	run(peer, "config", "user.email", "peer@example.com")
	if err := os.WriteFile(filepath.Join(peer, "README.md"), []byte("peer README\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(peer, "add", "README.md")
	run(peer, "commit", "-m", prevTk.Key+": peer readme update")
	run(peer, "push", "origin", "main")

	cRes, err := w.d.GitMerge(ctx, a, linkgit.MergeOptions{TaskKey: confTk.Key})
	if err != nil {
		t.Fatalf("GitMerge conflict: %v", err)
	}
	if cRes.Status != linkgit.MergeStatusConflict || cRes.Conflict == nil ||
		len(cRes.Conflict.LandedCommits) == 0 || cRes.Conflict.LandedCommits[0].Resolution != "Updated shared line for peer" {
		t.Fatalf("expected conflict packet with %s resolution, got %+v", prevTk.Key, cRes)
	}

	if err := os.WriteFile(filepath.Join(wt2.WorktreePath, "README.md"), []byte("merged README\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rRes, err := w.d.GitResumeMerge(ctx, a, linkgit.ResumeMergeOptions{MergeOptions: linkgit.MergeOptions{TaskKey: confTk.Key}})
	if err != nil {
		t.Fatalf("GitResumeMerge: %v", err)
	}
	if rRes.Status != linkgit.MergeStatusMerged || !rRes.Pushed {
		t.Fatalf("expected merged after resume, got %+v", rRes)
	}
	if got := run(bareDir, "rev-parse", "refs/heads/main"); got != rRes.CommitSHA {
		t.Fatalf("remote main after resume = %s, want %s", got, rRes.CommitSHA)
	}
}

// A soft-stopped dispatch run (runner.CancelSoftHookStop): its T3 thread's edits are denied
// and it is told to stop, with or without a running daemon; other sessions are untouched.
func TestHooksDenyEditsOfCancelledDispatchRuns(t *testing.T) {
	old := hookCancels
	hookCancels = runner.NewCancelRegistry(filepath.Join(t.TempDir(), "cancelled.json"))
	t.Cleanup(func() { hookCancels = old })
	if err := hookCancels.Mark("t3:th-cancel", "user"); err != nil {
		t.Fatal(err)
	}
	if err := hookCancels.Mark("claude:sess-x", "user"); err != nil {
		t.Fatal(err)
	}
	if err := hookCancels.Mark("t3:th-failover", runner.StopRateLimit); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "none.sock")
	dir := t.TempDir()
	run := func(provider, thread, in string) map[string]any {
		t.Helper()
		t.Setenv("T3CODE_THREAD_ID", thread)
		var out strings.Builder
		RunHook(provider, "TM", sock, strings.NewReader(strings.ReplaceAll(in, "DIR", dir)), &out)
		var m map[string]any
		if err := json.Unmarshal([]byte(out.String()), &m); err != nil {
			t.Fatalf("%s: %v", out.String(), err)
		}
		return m
	}
	claudeEdit := `{"hook_event_name":"PreToolUse","session_id":"s1","cwd":"DIR","tool_name":"Edit","tool_input":{"file_path":"DIR/a.go"}}`
	deny := func(m map[string]any) string {
		h, _ := m["hookSpecificOutput"].(map[string]any)
		if h == nil || h["permissionDecision"] != "deny" {
			return ""
		}
		s, _ := h["permissionDecisionReason"].(string)
		return s
	}
	if got := deny(run("claude", "th-cancel", claudeEdit)); got != runner.CancelStopText {
		t.Fatalf("cancelled T3 thread edit not denied: %q", got)
	}
	if got := deny(run("claude", "", strings.Replace(claudeEdit, `"s1"`, `"sess-x"`, 1))); got == "" {
		t.Fatal("cancelled provider session edit not denied")
	}
	// A run ptm stopped for a failover is not told the user cancelled it (PTM-427).
	if got := deny(run("claude", "th-failover", claudeEdit)); got != runner.StopText(runner.StopRateLimit) || strings.Contains(got, "by the user") {
		t.Fatalf("failover-stopped thread edit: %q", got)
	}
	if got := deny(run("claude", "th-live", claudeEdit)); got != "" {
		t.Fatalf("live thread denied: %q", got)
	}
	agy := run("antigravity", "th-cancel", `{"hookEventName":"PreToolUse","conversationId":"c","toolCall":{"name":"edit_file","args":{"path":"DIR/a.go"}}}`)
	if agy["decision"] != "deny" || agy["reason"] != runner.CancelStopText {
		t.Fatalf("antigravity = %v", agy)
	}
	prompt := run("claude", "th-cancel", `{"hook_event_name":"UserPromptSubmit","session_id":"s1","cwd":"DIR"}`)
	if h, _ := prompt["hookSpecificOutput"].(map[string]any); h == nil || h["additionalContext"] != runner.CancelStopText {
		t.Fatalf("prompt = %v", prompt)
	}
	if stop := run("claude", "th-cancel", `{"hook_event_name":"Stop","session_id":"s1","cwd":"DIR"}`); len(stop) != 0 {
		t.Fatalf("stop must let the turn end: %v", stop)
	}
}

func TestRemoteLinkCommandGitLifecycle(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "")
	t.Setenv("GIT_AUTHOR_EMAIL", "")

	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=Remote Cmd",
			"GIT_AUTHOR_EMAIL=remcmd@example.com",
			"GIT_COMMITTER_NAME=Remote Cmd",
			"GIT_COMMITTER_EMAIL=remcmd@example.com",
		)
		var out, stderr bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %s: %v\nstderr: %s", strings.Join(args, " "), err, stderr.String())
		}
		return strings.TrimSpace(out.String())
	}

	w := newWorld(t)
	if err := os.RemoveAll(filepath.Join(w.repo, ".git")); err != nil {
		t.Fatal(err)
	}
	bareDir := filepath.Join(t.TempDir(), "origin.git")
	run(t.TempDir(), "init", "--bare", bareDir)
	run(w.repo, "init", "-b", "main")
	run(w.repo, "config", "user.name", "Remote Cmd")
	run(w.repo, "config", "user.email", "remcmd@example.com")
	if err := os.WriteFile(filepath.Join(w.repo, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(w.repo, "add", "README.md")
	run(w.repo, "commit", "-m", "init")
	run(w.repo, "remote", "add", "origin", bareDir)
	run(w.repo, "push", "-u", "origin", "main")
	run(bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	run(w.repo, "fetch", "origin")

	ctx := context.Background()
	tk, err := w.st.CreateTask(ctx, store.CreateTaskInput{
		ProjectKey:      "TM",
		Title:           "Remote command git flow",
		FileRefs:        []string{"work.txt"},
		VerifyCmds:      []string{"test -f work.txt"},
		FileScopePolicy: model.FileScopeStrict,
	})
	if err != nil {
		t.Fatal(err)
	}
	w.claude("one", "SessionStart", "")
	a := w.name("one")
	if _, err := w.st.StartTask(ctx, "TM", tk.Key, false, model.OwnerAgent, a); err != nil {
		t.Fatal(err)
	}

	mustCmd := func(kind string, payload any, out any) {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		res, err := w.app.RunLinkCommand(ctx, w.userID, "pi", model.LinkCommand{
			Kind:       kind,
			ProjectKey: "TM",
			TaskKey:    tk.Key,
			Payload:    raw,
		})
		if err != nil {
			t.Fatalf("%s RunLinkCommand: %v", kind, err)
		}
		if !res.OK {
			t.Fatalf("%s failed: code=%s err=%s hint=%s", kind, res.ErrorCode, res.Error, res.Hint)
		}
		if out != nil {
			if err := json.Unmarshal(res.Result, out); err != nil {
				t.Fatalf("%s decode %s: %v", kind, string(res.Result), err)
			}
		}
	}

	// 1. git.branch creates worktree & branch, and calling git.branch again inside the linked worktree adopts cleanly.
	var wtRes linkgit.WorktreeResult
	mustCmd(model.LinkCmdGitBranch, model.GitBranchPayload{Agent: a, TaskKey: tk.Key, Fetch: true}, &wtRes)
	if wtRes.Branch != strings.ToLower(tk.Key) || wtRes.ParentBranch != "main" {
		t.Fatalf("unexpected git.branch result: %+v", wtRes)
	}
	var wtReused linkgit.WorktreeResult
	mustCmd(model.LinkCmdGitBranch, model.GitBranchPayload{Agent: a, TaskKey: tk.Key}, &wtReused)
	if wtReused.WorktreePath != wtRes.WorktreePath || !wtReused.ReusedWorktree {
		t.Fatalf("expected existing linked worktree reused cleanly, got %+v", wtReused)
	}

	// 2. Edit file -> git.commit -> git.status -> verify.run -> git.merge.
	if err := os.WriteFile(filepath.Join(wtRes.WorktreePath, "work.txt"), []byte("remote change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stBefore linkgit.TreeStatus
	mustCmd(model.LinkCmdGitStatus, model.GitStatusPayload{Agent: a}, &stBefore)
	if !stBefore.Dirty {
		t.Fatalf("expected dirty status before commit: %+v", stBefore)
	}
	var commitRes linkgit.CommitResult
	mustCmd(model.LinkCmdGitCommit, model.GitCommitPayload{
		Agent:     a,
		Files:     []string{"work.txt"},
		TaskKey:   tk.Key,
		TaskTitle: tk.Title,
	}, &commitRes)
	if !slices.Equal(commitRes.Files, []string{"work.txt"}) {
		t.Fatalf("unexpected commit files: %+v", commitRes)
	}

	var vRes linkverify.Result
	mustCmd(model.LinkCmdVerifyRun, model.VerifyRunPayload{
		Agent:    a,
		TaskKey:  tk.Key,
		NoReport: true,
	}, &vRes)
	if !vRes.Passed || vRes.Status != linkverify.StatusPassed {
		t.Fatalf("unexpected verify.run result: %+v", vRes)
	}

	var mRes linkgit.MergeResult
	mustCmd(model.LinkCmdGitMerge, model.GitMergePayload{Agent: a, TaskKey: tk.Key}, &mRes)
	if mRes.Status != linkgit.MergeStatusMerged || !mRes.Pushed || mRes.Teardown == nil || !mRes.Teardown.WorktreeRemoved {
		t.Fatalf("unexpected git.merge result: %+v", mRes)
	}
	if got := run(bareDir, "rev-parse", "refs/heads/main"); got != mRes.CommitSHA {
		t.Fatalf("remote main = %s, want %s", got, mRes.CommitSHA)
	}

	// 3. Conflict pause via git.merge -> resolve -> git.resume over the command channel.
	confTk, err := w.st.CreateTask(ctx, store.CreateTaskInput{
		ProjectKey: "TM",
		Title:      "Remote conflict",
		FileRefs:   []string{"README.md"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.CompleteTask(ctx, "TM", tk.Key, "Finished remote flow", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.StartTask(ctx, "TM", confTk.Key, false, model.OwnerAgent, a); err != nil {
		t.Fatal(err)
	}
	var wt2 linkgit.WorktreeResult
	mustCmd(model.LinkCmdGitBranch, model.GitBranchPayload{Agent: a, TaskKey: confTk.Key, Fetch: true}, &wt2)
	if err := os.WriteFile(filepath.Join(wt2.WorktreePath, "README.md"), []byte("branch README\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustCmd(model.LinkCmdGitCommit, model.GitCommitPayload{
		Agent:     a,
		Files:     []string{"README.md"},
		TaskKey:   confTk.Key,
		TaskTitle: confTk.Title,
	}, nil)

	peer := filepath.Join(t.TempDir(), "peer")
	run(t.TempDir(), "clone", bareDir, peer)
	run(peer, "config", "user.name", "Peer")
	run(peer, "config", "user.email", "peer@example.com")
	if err := os.WriteFile(filepath.Join(peer, "README.md"), []byte("peer README\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(peer, "add", "README.md")
	run(peer, "commit", "-m", tk.Key+": peer readme")
	run(peer, "push", "origin", "main")

	var cRes linkgit.MergeResult
	mustCmd(model.LinkCmdGitMerge, model.GitMergePayload{Agent: a, TaskKey: confTk.Key}, &cRes)
	if cRes.Status != linkgit.MergeStatusConflict || cRes.Conflict == nil {
		t.Fatalf("expected conflict result, got %+v", cRes)
	}
	if err := os.WriteFile(filepath.Join(wt2.WorktreePath, "README.md"), []byte("resolved README\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var rRes linkgit.MergeResult
	mustCmd(model.LinkCmdGitResume, model.GitResumePayload{GitMergePayload: model.GitMergePayload{Agent: a, TaskKey: confTk.Key}}, &rRes)
	if rRes.Status != linkgit.MergeStatusMerged || !rRes.Pushed {
		t.Fatalf("expected merged after git.resume, got %+v", rRes)
	}

	// 4. Duplicate command ID is idempotent (does not fail or re-execute). The counters live
	// in the checkout: verify commands may run sandboxed, with nothing else writable.
	countDir, err := os.MkdirTemp(w.repo, "ptm-idem-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(countDir)
	dupPayload, _ := json.Marshal(model.VerifyRunPayload{
		Dir:      w.repo,
		Commands: []string{"echo ok >> " + filepath.Join(countDir, "count.txt")},
		NoReport: true,
	})
	dupID := "cmd_idempotent_test_1"
	first, err := w.app.RunLinkCommand(ctx, w.userID, "pi", model.LinkCommand{
		ID:      dupID,
		Kind:    model.LinkCmdVerifyRun,
		Payload: dupPayload,
	})
	if err != nil || !first.OK {
		t.Fatalf("first dup command: res=%+v err=%v", first, err)
	}
	// Simulate redelivery of the exact same command.ID directly through handleLine.
	countFile := filepath.Join(countDir, "calls.txt")
	p2, _ := json.Marshal(model.VerifyRunPayload{
		Dir:      w.repo,
		Commands: []string{"echo hit >> " + countFile},
		NoReport: true,
	})
	id2 := "cmd_idempotent_test_2"
	resA, err := w.app.RunLinkCommand(ctx, w.userID, "pi", model.LinkCommand{
		ID:      id2,
		Kind:    model.LinkCmdVerifyRun,
		Payload: p2,
	})
	if err != nil || !resA.OK {
		t.Fatalf("id2 command: res=%+v err=%v", resA, err)
	}
	w.d.handleLine(ctx, model.StreamLine{
		Type: "command",
		Command: &model.LinkCommand{
			ID:      id2,
			Kind:    model.LinkCmdVerifyRun,
			Payload: p2,
		},
	})
	time.Sleep(150 * time.Millisecond)
	b, _ := os.ReadFile(countFile)
	if got := strings.Count(string(b), "hit"); got != 1 {
		t.Fatalf("expected idempotent execution count=1, got %d (%q)", got, string(b))
	}

	// 5. Slow command does not block stream delivery of concurrent commands or messages.
	slowPayload, _ := json.Marshal(model.VerifyRunPayload{
		Dir:      w.repo,
		Commands: []string{"sleep 0.4"},
		NoReport: true,
	})
	slowDone := make(chan model.LinkCommandResult, 1)
	go func() {
		r, err := w.app.RunLinkCommand(ctx, w.userID, "pi", model.LinkCommand{
			Kind:    model.LinkCmdVerifyRun,
			Payload: slowPayload,
		})
		if err != nil {
			t.Errorf("slow verify.run err: %v", err)
		}
		slowDone <- r
	}()
	fastPayload, _ := json.Marshal(model.GitStatusPayload{Dir: w.repo})
	fastRes, err := w.app.RunLinkCommand(ctx, w.userID, "pi", model.LinkCommand{
		Kind:    model.LinkCmdGitStatus,
		Payload: fastPayload,
	})
	if err != nil || !fastRes.OK {
		t.Fatalf("concurrent fast git.status during slow verify: res=%+v err=%v", fastRes, err)
	}
	if sr := <-slowDone; !sr.OK {
		t.Fatalf("slow command failed: %+v", sr)
	}
}

func TestMCPRemoteProgrammaticGitE2E(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "")
	t.Setenv("GIT_AUTHOR_EMAIL", "")

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=MCP E2E",
			"GIT_AUTHOR_EMAIL=mcpe2e@example.com",
			"GIT_COMMITTER_NAME=MCP E2E",
			"GIT_COMMITTER_EMAIL=mcpe2e@example.com",
		)
		var out, stderr bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %s: %v\nstderr: %s", strings.Join(args, " "), err, stderr.String())
		}
		return strings.TrimSpace(out.String())
	}

	w := newWorld(t)
	if err := os.RemoveAll(filepath.Join(w.repo, ".git")); err != nil {
		t.Fatal(err)
	}
	bareDir := filepath.Join(t.TempDir(), "origin.git")
	runGit(t.TempDir(), "init", "--bare", bareDir)
	runGit(w.repo, "init", "-b", "main")
	runGit(w.repo, "config", "user.name", "MCP E2E")
	runGit(w.repo, "config", "user.email", "mcpe2e@example.com")
	if err := os.WriteFile(filepath.Join(w.repo, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(w.repo, "add", "README.md")
	runGit(w.repo, "commit", "-m", "init")
	runGit(w.repo, "remote", "add", "origin", bareDir)
	runGit(w.repo, "push", "-u", "origin", "main")
	runGit(bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	runGit(w.repo, "fetch", "origin")

	ctx := context.Background()
	tk, err := w.st.CreateTask(ctx, store.CreateTaskInput{
		ProjectKey:      "TM",
		Title:           "MCP programmatic git",
		FileRefs:        []string{"e2e.txt"},
		VerifyCmds:      []string{"test -f e2e.txt"},
		FileScopePolicy: model.FileScopeStrict,
	})
	if err != nil {
		t.Fatal(err)
	}
	w.claude("one", "SessionStart", "")
	a := w.name("one")
	if _, err := w.st.StartTask(ctx, "TM", tk.Key, false, model.OwnerAgent, a); err != nil {
		t.Fatal(err)
	}

	mcpURL := strings.TrimSuffix(w.d.Client.Server, "/")
	callMCP := func(tool string, args any) map[string]any {
		t.Helper()
		payload, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": tool, "arguments": args},
		})
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, mcpURL, bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+w.d.Client.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var rpc struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&rpc); err != nil {
			t.Fatal(err)
		}
		if rpc.Result.IsError || len(rpc.Result.Content) == 0 {
			t.Fatalf("%s error: %+v", tool, rpc.Result)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(rpc.Result.Content[0].Text), &out); err != nil {
			t.Fatalf("%s decode %q: %v", tool, rpc.Result.Content[0].Text, err)
		}
		return out
	}

	// ptm_next advertises slimmed programmatic git_flow advice while ptm-link is connected.
	nextRes := callMCP("ptm_next", map[string]any{"project": "TM", "agent": a})
	teamMap, _ := nextRes["team"].(map[string]any)
	if gf, _ := teamMap["git_flow"].(string); !strings.Contains(gf, "git_branch") || !strings.Contains(gf, "git_merge") {
		t.Fatalf("expected slim programmatic git_flow in ptm_next, got %q", gf)
	}

	// 1. git_branch over POST /mcp.
	br := callMCP("ptm_team", map[string]any{"action": "git_branch", "agent": a, "task": tk.Key})
	wtPath, _ := br["worktree_path"].(string)
	if br["ok"] != true || wtPath == "" || br["parent_branch"] != "main" {
		t.Fatalf("git_branch over MCP = %+v", br)
	}

	// 2. Edit file and git_commit over POST /mcp.
	if err := os.WriteFile(filepath.Join(wtPath, "e2e.txt"), []byte("from mcp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cm := callMCP("ptm_team", map[string]any{
		"action": "git_commit", "agent": a, "task": tk.Key, "files": []string{"e2e.txt"},
	})
	if cm["ok"] != true || cm["commit_sha"] == "" {
		t.Fatalf("git_commit over MCP = %+v", cm)
	}

	// 3. git_merge over POST /mcp verifies, pushes non-force, fast-forwards main, and cleans up.
	mg := callMCP("ptm_team", map[string]any{"action": "git_merge", "agent": a, "task": tk.Key})
	if mg["ok"] != true || mg["status"] != "merged" || mg["pushed"] != true || mg["worktree_removed"] != true {
		t.Fatalf("git_merge over MCP = %+v", mg)
	}
	if got := runGit(bareDir, "rev-parse", "refs/heads/main"); got != mg["commit_sha"] {
		t.Fatalf("remote main = %s, want %v", got, mg["commit_sha"])
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("expected worktree %s removed, stat err=%v", wtPath, err)
	}
}

func TestSessionWithoutWorkGoesDormantAndRejoins(t *testing.T) {
	w := newWorld(t)
	start := w.claude("one", "SessionStart", "")
	a := w.name("one")
	if !strings.Contains(start, a) {
		// Under heavy load, SessionStart's join wait can expire before join completes; drain
		// the initial intro before ending the turn so rejoin does not emit it as a re-intro.
		w.claude("one", "PostToolUse", "")
	}

	// Its turn ends with nothing held: it leaves the team, and ptm-link forgets the name.
	w.claude("one", "Stop", "")
	w.until("it has left", func() bool {
		_, err := w.st.GetAgent(context.Background(), a)
		return err != nil
	})
	w.until("ptm-link forgot its name", func() bool {
		w.d.mu.Lock()
		defer w.d.mu.Unlock()
		s := w.d.sessions["t3:one"]
		return s != nil && s.name == ""
	})

	// The next prompt brings it back as the same agent, without telling it its name again.
	got := w.claude("one", "UserPromptSubmit", "")
	if b := w.name("one"); b != a {
		t.Fatalf("came back as %q, want %q", b, a)
	}
	if strings.Contains(got, "You are agent") {
		t.Fatalf("re-introduced under the same name: %s", got)
	}
	if ag, err := w.st.GetAgent(context.Background(), a); err != nil || ag.State != model.AgentBusy {
		t.Fatalf("after rejoin: %+v err=%v", ag, err)
	}
}

func TestDelayedThreadURLDoesNotReviveDormantSession(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()

	// Phase 1: a live session receives its ThreadURL via the quiet event after join.
	w.claude("live", "SessionStart", "")
	live := w.name("live")
	w.until("live thread_url persisted", func() bool {
		ag, err := w.st.GetAgent(ctx, live)
		return err == nil && ag.ThreadURL == "https://example.com/thread"
	})

	// Phase 2: Open completes only after Stop has already made the session dormant.
	openStarted := make(chan struct{})
	releaseOpen := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseOpen) }) })
	w.t3.mu.Lock()
	w.t3.onOpen = func() string {
		startOnce.Do(func() { close(openStarted) })
		<-releaseOpen
		return "https://example.com/delayed"
	}
	w.t3.mu.Unlock()

	w.claude("one", "SessionStart", "")
	a := w.name("one")
	select {
	case <-openStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Open to start")
	}

	w.claude("one", "Stop", "")
	w.until("it has left", func() bool {
		_, err := w.st.GetAgent(ctx, a)
		return err != nil
	})
	w.until("ptm-link forgot its name", func() bool {
		w.d.mu.Lock()
		defer w.d.mu.Unlock()
		s := w.d.sessions["t3:one"]
		return s != nil && s.name == ""
	})

	releaseOnce.Do(func() { close(releaseOpen) })
	w.until("cached threadURL after delayed Open", func() bool {
		w.d.mu.Lock()
		defer w.d.mu.Unlock()
		s := w.d.sessions["t3:one"]
		return s != nil && s.threadURL == "https://example.com/delayed"
	})
	if ag, err := w.st.GetAgent(ctx, a); err == nil {
		t.Fatalf("delayed ThreadURL revived dormant agent: %+v", ag)
	}

	// Even if a quiet ThreadURL event reaches the server after dormancy, it must not revive.
	var out model.Agent
	if err := w.d.Client.call(ctx, "/v1/team/event", 5*time.Second, model.TeamEvent{
		Agent:      a,
		SessionKey: "t3:one",
		ThreadURL:  "https://example.com/late",
		Quiet:      true,
	}, &out); err == nil {
		t.Fatalf("expected error from quiet ThreadURL event for dormant agent, got %+v", out)
	}
	if ag, err := w.st.GetAgent(ctx, a); err == nil {
		t.Fatalf("direct quiet ThreadURL event revived dormant agent: %+v", ag)
	}

	// Rejoining sends the cached ThreadURL on JoinRequest without reviving prematurely.
	w.claude("one", "UserPromptSubmit", "")
	if b := w.name("one"); b != a {
		t.Fatalf("rejoined as %q, want %q", b, a)
	}
	if ag, err := w.st.GetAgent(ctx, a); err != nil || ag.State != model.AgentBusy || ag.ThreadURL != "https://example.com/delayed" {
		t.Fatalf("after rejoin: %+v err=%v", ag, err)
	}
}

func TestUserMessageWakesADormantSession(t *testing.T) {
	w := newWorld(t)
	w.claude("one", "SessionStart", "")
	a := w.name("one")
	w.t3.set(model.AgentIdle, nil)
	w.claude("one", "Stop", "")
	w.until("ptm-link forgot its name", func() bool {
		w.d.mu.Lock()
		defer w.d.mu.Unlock()
		s := w.d.sessions["t3:one"]
		return s != nil && s.name == ""
	})

	if _, err := w.st.SendTeamMessage(context.Background(), store.SendInput{Project: "TM", To: a, Body: "come back"}); err != nil {
		t.Fatal(err)
	}
	w.until("the user's message wakes it", func() bool { return strings.Contains(w.t3.got(), "come back") })
	if b := w.name("one"); b != a {
		t.Fatalf("woken as %q, want %q", b, a)
	}
}

func TestArchivedThreadEndsItsAgent(t *testing.T) {
	w := newWorld(t)
	w.claude("one", "SessionStart", "")
	a := w.name("one")
	w.hold(a)
	w.t3.set(model.AgentIdle, nil)
	w.claude("one", "Stop", "")
	w.until("it is idle", func() bool {
		ag, err := w.st.GetAgent(context.Background(), a)
		return err == nil && ag.State == model.AgentIdle
	})

	// The thread was archived: the next attempt to reach it ends the agent and frees its task.
	w.t3.set("", fmt.Errorf("the thread is archived: %w", ErrGone))
	if _, err := w.st.SendTeamMessage(context.Background(), store.SendInput{Project: "TM", To: a, Body: "are you there?"}); err != nil {
		t.Fatal(err)
	}
	w.until("it has left", func() bool {
		_, err := w.st.GetAgent(context.Background(), a)
		return err != nil
	})
	todo := model.StatusTodo
	tasks, err := w.st.ListTasks(context.Background(), store.ListTasksFilter{ProjectKey: "TM", Status: &todo})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("task not back to todo: %+v err=%v", tasks, err)
	}
	d, err := w.st.GetTask(context.Background(), "TM", tasks[0].Key)
	if err != nil || len(d.Comments) == 0 || !strings.Contains(d.Comments[len(d.Comments)-1].Body, "archived") {
		t.Fatalf("no comment saying why: %+v err=%v", d.Comments, err)
	}
}
