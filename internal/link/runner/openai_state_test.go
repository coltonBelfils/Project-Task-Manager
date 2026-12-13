package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func savedFiles(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A runner closed mid-run (as a ptm-link restart or crash would stop it) and reopened on the
// same state dir reports the run interrupted with its usage, and Deliver resumes it.
func TestOpenAIRunSurvivesRestart(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "runs")
	secondStarted := make(chan struct{})
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		switch n {
		case 1:
			reply(w, "", "write_file", `{"path":"a.txt","content":"one"}`)
		case 2: // in flight when the runner closes
			close(secondStarted)
			<-req.ctx.Done()
		case 3:
			if got := req.header.Get("Authorization"); got != "Bearer "+testKey {
				t.Errorf("resumed request auth = %q", got)
			}
			if !req.hasMessage("user", "the task prompt") || !req.hasMessage("tool", "a.txt") || !req.hasMessage("user", "ptm-link restarted") {
				t.Errorf("resumed request lost the conversation: %+v", req.Messages)
			}
			if role, _ := req.last(); role != "user" {
				t.Errorf("resumed request ends with %s, not the delivered message", role)
			}
			reply(w, "", "finish", `{"outcome":"done","report":"resumed"}`)
		default:
			t.Errorf("unexpected request %d", n)
			reply(w, "", "finish", `{"outcome":"done","report":"extra"}`)
		}
	})
	wt := t.TempDir()
	r1 := newTestRunner(srv.URL)
	r1.StateDir = stateDir
	h, err := r1.Launch(context.Background(), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "the task prompt", RepoPath: wt,
		Options: map[string]string{OptMaxTokens: "512"}})
	if err != nil {
		t.Fatal(err)
	}
	<-secondStarted
	path := filepath.Join(stateDir, h.ExternalID+".json")
	waitFor(t, "the first turn on disk", func() bool {
		b, _ := os.ReadFile(path)
		return strings.Contains(string(b), `"requests":1`) && strings.Contains(string(b), "a.txt")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r1.Close(ctx)

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("closed run left no state: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode = %v", fi.Mode().Perm())
	}
	if di, _ := os.Stat(stateDir); di.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode = %v", di.Mode().Perm())
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), testKey) {
		t.Fatalf("state file holds the API key: %s", b)
	}

	r2 := newTestRunner(srv.URL)
	r2.StateDir = stateDir
	st, err := r2.Inspect(ctx, h)
	if err != nil || st.State != StateMissing || !st.Interrupted || st.Usage == nil {
		t.Fatalf("reopened Inspect = %+v, %v", st, err)
	}
	if u := st.Usage; u.Requests != 1 || u.InputTokens != 60 || u.CachedTokens != 40 || u.OutputTokens != 10 || u.Model != "served-model" {
		t.Fatalf("reopened usage = %+v", u)
	}
	if err := r2.Deliver(ctx, h, "ptm-link restarted; carry on"); err != nil {
		t.Fatalf("Deliver to an interrupted run: %v", err)
	}
	st, err = r2.Wait(ctx, h)
	if err != nil || st.State != StateSucceeded || !strings.Contains(st.Excerpt, "resumed") || !strings.Contains(st.Excerpt, "a.txt") {
		t.Fatalf("resumed run = %+v, %v", st, err)
	}
	if st.Usage == nil || st.Usage.Requests != 2 {
		t.Fatalf("usage across the restart = %+v", st.Usage)
	}
	assertNoKey(t, st)
	// A worker that finished "done" keeps its state, so a verify failure can still resume it.
	if b, err := os.ReadFile(path); err != nil || strings.Contains(string(b), testKey) || !strings.Contains(string(b), `"succeeded"`) {
		t.Fatalf("finished worker's state = %s, %v", b, err)
	}
	var saved savedRun
	if err := json.Unmarshal(b, &saved); err != nil || saved.Worker == nil || saved.Worker.Extra["max_tokens"] != float64(512) {
		t.Fatalf("saved settings = %+v, %v", saved.Worker, err)
	}
}

// Runs that end for good leave no file; an interrupted run cancelled instead of resumed drops
// its file; and an edited state file cannot send the key to another URL.
func TestOpenAIRunStateCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		if len(req.Tools) == 0 {
			reply(w, "pong")
			return
		}
		reply(w, "", "finish", `{"outcome":"escalate","report":"cannot"}`)
	})
	dir := t.TempDir()
	r := newTestRunner(srv.URL)
	r.StateDir = dir
	if st := launchWait(t, r, LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: t.TempDir()}); st.State != StateFailed {
		t.Fatalf("escalated = %+v", st)
	}
	if st := launchWait(t, r, LaunchSpec{Provider: "testprov", Model: "m", Prompt: "ping", Options: map[string]string{OptMode: "chat"}}); st.State != StateSucceeded {
		t.Fatalf("chat = %+v", st)
	}
	if f := savedFiles(t, dir); len(f) != 0 {
		t.Fatalf("finished runs left state: %v", f)
	}

	// Two runs interrupted mid-request.
	block := make(chan struct{}, 2)
	hang, _ := mockAPI(t, func(_ int, req gotRequest, _ http.ResponseWriter) {
		block <- struct{}{}
		<-req.ctx.Done()
	})
	r1 := newTestRunner(hang.URL)
	r1.StateDir = dir
	var hs []Handle
	for range 2 {
		h, err := r1.Launch(ctx, LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		<-block
		hs = append(hs, h)
	}
	r1.Close(ctx)
	if f := savedFiles(t, dir); len(f) != 2 {
		t.Fatalf("interrupted runs on disk: %v", f)
	}

	// Cancelling an interrupted run ends it.
	r2 := newTestRunner(hang.URL)
	r2.StateDir = dir
	if err := r2.Cancel(ctx, hs[0], ""); err != nil {
		t.Fatal(err)
	}
	if st, _ := r2.Inspect(ctx, hs[0]); st.State != StateCancelled {
		t.Fatalf("cancelled interrupted run = %+v", st)
	}
	if _, err := os.Stat(filepath.Join(dir, hs[0].ExternalID+".json")); !os.IsNotExist(err) {
		t.Fatalf("cancelled run kept its state: %v", err)
	}
	if err := r2.Deliver(ctx, hs[0], "go on"); err == nil {
		t.Fatal("Deliver resumed a cancelled run")
	}

	// A saved run whose URL was changed does not resume with the preset's key.
	path := filepath.Join(dir, hs[1].ExternalID+".json")
	b, _ := os.ReadFile(path)
	var s savedRun
	if err := json.Unmarshal(b, &s); err != nil || s.Worker == nil {
		t.Fatalf("saved run = %s, %v", b, err)
	}
	s.Worker.URL = "https://evil.example/v1/chat/completions"
	b, _ = json.Marshal(s)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	r3 := newTestRunner(hang.URL)
	r3.StateDir = dir
	if err := r3.Deliver(ctx, hs[1], "go on"); err == nil || !strings.Contains(err.Error(), "another URL") {
		t.Fatalf("Deliver with an edited URL = %v", err)
	}

	// Files past retention, and files that are not runs, are dropped on load.
	old := s
	old.Handle, old.Finished = "openai-9-old", time.Now().Add(-2*finishedRetention)
	b, _ = json.Marshal(old)
	_ = os.WriteFile(filepath.Join(dir, "openai-9-old.json"), b, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "openai-9-bad.json"), []byte("{"), 0o600)
	r4 := newTestRunner(hang.URL)
	r4.StateDir = dir
	if st, _ := r4.Inspect(ctx, Handle{Adapter: AdapterOpenAICompat, ExternalID: "openai-9-old"}); st.State != StateMissing || st.Interrupted {
		t.Fatalf("expired run = %+v", st)
	}
	for _, name := range []string{"openai-9-old.json", "openai-9-bad.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s kept: %v", name, err)
		}
	}
}

// A run reloaded from StateDir carries on numbering its synthetic tool_call ids after the
// ones already in its history, so a resume after a ptm-link restart never repeats one
// (PTM-516; PTM-456 kept the counter only in memory).
func TestOpenAIRestoredRunKeepsSyntheticToolCallIDsUnique(t *testing.T) {
	noID := func(w http.ResponseWriter, name, args string) {
		msg := map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": name, "arguments": args}},
		}}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls", "message": msg}},
		})
	}
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		switch n {
		case 1: // first leg: an id-less tool call
			noID(w, "write_file", `{"path":"a.txt","content":"one"}`)
		case 2:
			reply(w, "", "finish", `{"outcome":"done","report":"first"}`)
		case 3: // after the restart: another id-less tool call
			if !req.hasMessage("user", "go on") {
				t.Errorf("resumed request lacks the delivered message")
			}
			noID(w, "write_file", `{"path":"a.txt","content":"two"}`)
		case 4:
			var calls []string
			answered := map[string]int{}
			for _, m := range req.Messages {
				for _, tc := range m.ToolCalls {
					calls = append(calls, tc.ID)
				}
				if m.Role == "tool" {
					answered[m.ToolCallID]++
				}
			}
			seen := map[string]bool{}
			for _, id := range calls {
				if id == "" || seen[id] {
					t.Errorf("tool call ids across the restart = %v, want distinct non-empty ids", calls)
					break
				}
				seen[id] = true
				if answered[id] != 1 {
					t.Errorf("id %s answered %d times", id, answered[id])
				}
			}
			reply(w, "", "finish", `{"outcome":"done","report":"second"}`)
		default:
			t.Errorf("unexpected request %d", n)
			reply(w, "", "finish", `{"outcome":"done","report":"extra"}`)
		}
	})
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r1 := newTestRunner(srv.URL)
	r1.StateDir = dir
	h, err := r1.Launch(ctx, LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if st, err := r1.Wait(ctx, h); err != nil || st.State != StateSucceeded {
		t.Fatalf("first leg = %+v, %v", st, err)
	}
	r1.Close(ctx)

	r2 := newTestRunner(srv.URL)
	r2.StateDir = dir
	if err := r2.Deliver(ctx, h, "go on"); err != nil {
		t.Fatalf("Deliver after the restart: %v", err)
	}
	if st, err := r2.Wait(ctx, h); err != nil || st.State != StateSucceeded {
		t.Fatalf("resumed leg = %+v, %v", st, err)
	}
}

func TestSyntheticCallCount(t *testing.T) {
	tc := func(id string) toolCall { return toolCall{ID: id} }
	msgs := []chatMessage{
		{Role: "assistant", ToolCalls: []toolCall{tc("call_3"), tc("call_12")}},
		{Role: "assistant", ToolCalls: []toolCall{tc("call_x"), tc("call_"), tc("c0"), tc("call_-4"), tc("call_07")}},
	}
	if got := syntheticCallCount(msgs); got != 12 {
		t.Fatalf("syntheticCallCount = %d, want 12", got)
	}
	if got := syntheticCallCount(nil); got != 0 {
		t.Fatalf("syntheticCallCount(nil) = %d", got)
	}
}
