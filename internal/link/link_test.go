package link

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/remote"
	"ptm/internal/store"
)

// fakeConnector stands in for T3.
type fakeConnector struct {
	mu        sync.Mutex
	state     string
	err       error
	delivered []string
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
func (f *fakeConnector) Open(context.Context, Target) string { return "https://example.com/thread" }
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
	st     *store.Store
	d      *Daemon
	t3     *fakeConnector
	socket string
	repo   string
}

// newWorld runs a ptm server and a ptm-link against temporary files.
func newWorld(t *testing.T) *world {
	t.Helper()
	tok, _ := store.GenerateToken()
	dir := t.TempDir()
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
	w := &world{t: t, st: st, t3: &fakeConnector{state: model.AgentIdle}, socket: filepath.Join(sock, "s", "l.sock"), repo: filepath.Join(dir, "repo")}
	if err := os.MkdirAll(filepath.Join(w.repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.d = &Daemon{Client: Client{Server: srv.URL + "/mcp", Token: tok}, Machine: "pi", T3: w.t3, Logf: t.Logf}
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
		time.Sleep(50 * time.Millisecond) // reports still on the way log through t
		_ = app.Close()
		_ = conn.Close()
		_ = os.RemoveAll(sock)
	})
	w.until("the daemon connects", func() bool { w.d.mu.Lock(); defer w.d.mu.Unlock(); return w.d.online })
	return w
}

func (w *world) until(what string, f func() bool) {
	w.t.Helper()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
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
		return len(ag) == 2 && ag[1].State == model.AgentInterrupted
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
	w.d.mu.Lock()
	defer w.d.mu.Unlock()
	if s := w.d.sessions["t3:t-wt"]; s.project != "TM" || s.root != wt {
		t.Fatalf("session %+v", s)
	}
}
