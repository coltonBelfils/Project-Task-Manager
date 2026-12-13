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

	"ptm/internal/link/runner"
	"ptm/internal/model"
)

// PTM-519: an openai_compat reviewer gives its verdict as finish arguments. Asked for JSON
// inside finish's report string, models split the object across the two and the verdict was
// lost (dispatch run 7), so the change went to the user although the reviewer approved it.

// apiReviewAPI is a mock chat API. A request whose finish tool takes a verdict (a reviewer)
// gets finishReviewer's arguments back; any other request finishes the work.
type apiReviewAPI struct {
	mu        sync.Mutex
	reviewers int
	sawBrief  string
}

func (e *env) apiReviewAPI(finishReviewer map[string]any) *apiReviewAPI {
	e.t.Helper()
	a := &apiReviewAPI{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name       string `json:"name"`
					Parameters struct {
						Properties map[string]any `json:"properties"`
					} `json:"parameters"`
				} `json:"function"`
			} `json:"tools"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		review := false
		for _, tl := range req.Tools {
			if tl.Function.Name == "finish" {
				_, review = tl.Function.Parameters.Properties["verdict"]
			}
		}
		args := map[string]any{"outcome": "done", "report": "Reworded the intro."}
		a.mu.Lock()
		if review {
			a.reviewers++
			args = finishReviewer
			for _, m := range req.Messages {
				var s string
				if m.Role == "user" && json.Unmarshal(m.Content, &s) == nil {
					a.sawBrief = s
				}
			}
		}
		a.mu.Unlock()
		raw, _ := json.Marshal(args)
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"finish_reason": "tool_calls",
			"message": map[string]any{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{
				"id": fmt.Sprintf("c%d", len(body)), "type": "function", "function": map[string]any{"name": "finish", "arguments": string(raw)}}}}}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5}})
	}))
	e.t.Cleanup(srv.Close)
	rn := runner.NewOpenAICompatRunner(map[string]runner.OpenAIProvider{
		"nvidia": {Provider: "nvidia", BaseURL: srv.URL + "/v1", KeyEnv: "NVIDIA_API_KEY"},
	})
	rn.LookupKey = func(string) (string, bool) { return "nvapi-test", true }
	e.link.mu.Lock()
	e.link.api, e.link.apiDir = rn, e.t.TempDir()
	e.link.mu.Unlock()
	return a
}

func TestAPIReviewerVerdictAsFinishArgumentsMerges(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia")
	api := e.apiReviewAPI(map[string]any{"outcome": "done", "report": "Read the diff; it meets the criteria.",
		"verdict": "approve", "reasons": "reads well", "changes": ""})
	tk := e.unverifiedTask("Reword the README")
	w := e.dispatchAt(tk.Key, 1) // reviewed at band 3, the env's band-3 nvidia model
	if w.Adapter != runner.AdapterOpenAICompat {
		t.Fatalf("worker: %+v", w)
	}
	w = e.tickUntil(w.ID, "merged", func(r model.DispatchRun) bool { return model.RunStateTerminal(r.State) })
	rvs := e.reviewers(tk.Key)
	if len(rvs) != 1 || rvs[0].Adapter != runner.AdapterOpenAICompat {
		t.Fatalf("reviewers: %+v", rvs)
	}
	if w.State != model.RunSucceeded {
		t.Fatalf("worker after the reviewer's approval: %+v (reviewer %+v)", w, rvs[0])
	}
	if rv := e.run(rvs[0].ID); rv.StatusNote != "verdict: approve" {
		t.Fatalf("reviewer: %+v", rv)
	}
	got := e.taskState(tk.Key)
	if got.Status != model.StatusDone || !strings.Contains(got.Resolution, "Reviewed and approved by reviewer run") || !strings.Contains(got.Resolution, "reads well") {
		t.Fatalf("task: %s %q", got.Status, got.Resolution)
	}
	e.noUserReview(tk.Key)
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.reviewers == 0 || !strings.Contains(api.sawBrief, "verdict in its verdict") || strings.Contains(api.sawBrief, "End your report with one JSON object") {
		t.Fatalf("the API reviewer's brief must ask for finish arguments, not JSON in the report: %q", api.sawBrief)
	}
}

// Run 7's own finish call: reasons in report, the verdict as prose, a stray changes key.
func TestAPIReviewerProseVerdictMerges(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia")
	e.apiReviewAPI(map[string]any{"outcome": "done", "changes": "",
		"report": "Reviewed the diff (single change to README.md). Meets the acceptance criteria. Verdict: approve."})
	tk := e.unverifiedTask("Reword the README")
	w := e.tickUntil(e.dispatchAt(tk.Key, 1).ID, "merged", func(r model.DispatchRun) bool { return model.RunStateTerminal(r.State) })
	if w.State != model.RunSucceeded || e.taskState(tk.Key).Status != model.StatusDone {
		t.Fatalf("worker after a prose approval: %+v", w)
	}
	e.noUserReview(tk.Key)
}
