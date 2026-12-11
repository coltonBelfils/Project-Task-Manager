package dispatch_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/link/runner"
	"ptm/internal/model"
)

// An OpenAI-compatible run ends when the model calls finish, so it has already finished by the
// time ptm verifies it. A verify failure must still go back to the same model for another try
// in the same worktree, not escalate as an undeliverable message (PTM-437).

// apiWorker is a mock chat API whose model calls finish "done" on every request, and records
// the last user message of each request.
type apiWorker struct {
	mu    sync.Mutex
	asked []string
}

func (a *apiWorker) requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.asked...)
}

func (e *env) apiWorker() *apiWorker {
	e.t.Helper()
	a := &apiWorker{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		last := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				var s string
				_ = json.Unmarshal(m.Content, &s)
				last = s
			}
		}
		a.mu.Lock()
		a.asked = append(a.asked, last)
		n := len(a.asked)
		a.mu.Unlock()
		args, _ := json.Marshal(map[string]string{"outcome": "done", "report": fmt.Sprintf("try %d", n)})
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"finish_reason": "tool_calls",
			"message": map[string]any{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{
				"id": fmt.Sprintf("c%d", n), "type": "function", "function": map[string]any{"name": "finish", "arguments": string(args)}}}}}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5}})
	}))
	e.t.Cleanup(srv.Close)
	r := runner.NewOpenAICompatRunner(map[string]runner.OpenAIProvider{
		"nvidia": {Provider: "nvidia", BaseURL: srv.URL + "/v1", KeyEnv: "NVIDIA_API_KEY"},
	})
	r.LookupKey = func(string) (string, bool) { return "nvapi-test", true }
	e.link.mu.Lock()
	e.link.api, e.link.apiDir = r, e.t.TempDir()
	e.link.mu.Unlock()
	return a
}

// tickUntil ticks until cond holds for run id, or fails after a few seconds.
func (e *env) tickUntil(id int64, what string, cond func(model.DispatchRun) bool) model.DispatchRun {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		e.tick()
		r := e.run(id)
		if cond(r) {
			return r
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("run %d never %s: %+v", id, what, r)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAPIWorkerGetsItsVerifyFailureBackAndRetries(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia")
	api := e.apiWorker()
	tk := e.smallTask("Free work", model.DifficultyEasy)
	e.link.verify = []string{"fail", "pass"}
	r := e.dispatch(tk.Key)
	if r.Adapter != runner.AdapterOpenAICompat {
		t.Fatalf("run: %+v", r)
	}

	r = e.tickUntil(r.ID, "came back for a retry", func(r model.DispatchRun) bool { return r.VerifyAttempts == 1 })
	if r.State != model.RunRunning || r.StatusNote != "verify failed (1/3), sent back to the worker" {
		t.Fatalf("after the first verify failure: %+v", r)
	}
	r = e.tickUntil(r.ID, "merged", func(r model.DispatchRun) bool { return model.RunStateTerminal(r.State) })
	if r.State != model.RunSucceeded || e.taskState(tk.Key).Status != model.StatusDone {
		t.Fatalf("after the retry: %+v", r)
	}
	if runs := e.runs(tk.Key); len(runs) != 1 {
		t.Fatalf("the retry must stay on the same run and model, got %d runs", len(runs))
	}
	asked := api.requests()
	if len(asked) != 2 || !strings.Contains(asked[1], "ptm verification failed (attempt 1 of 3)") || !strings.Contains(asked[1], "--- FAIL: TestThing") {
		t.Fatalf("model requests: %q", asked)
	}
}

func TestAPIWorkerEscalatesOnlyAfterItsVerifyRetries(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia")
	api := e.apiWorker()
	tk := e.smallTask("Free work", model.DifficultyEasy)
	e.link.verify = []string{"fail", "fail", "fail"}
	r := e.dispatch(tk.Key)

	r = e.tickUntil(r.ID, "stopped", func(r model.DispatchRun) bool { return model.RunStateTerminal(r.State) })
	// Requests after the third belong to the run the escalation started.
	asked := api.requests()
	if r.VerifyAttempts != 3 || len(asked) < 3 || !strings.Contains(asked[1], "attempt 1 of 3") || !strings.Contains(asked[2], "attempt 2 of 3") {
		t.Fatalf("it must use both retries first: %+v, model requests %q", r, asked)
	}
	why := r.StatusNote + " " + r.Summary + " " + r.ErrorCode
	if !strings.Contains(why, "verification failed 3 times") || strings.Contains(why, "deliver") {
		t.Fatalf("the escalation must name the verify failure: %+v", r)
	}
}
