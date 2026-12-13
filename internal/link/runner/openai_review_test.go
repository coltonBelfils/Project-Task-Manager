package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// finishHasVerdict reports whether a request's finish tool takes a verdict argument.
func finishHasVerdict(t *testing.T, req gotRequest) bool {
	t.Helper()
	for _, raw := range req.Tools {
		var tl struct {
			Function struct {
				Name       string `json:"name"`
				Parameters struct {
					Properties map[string]any `json:"properties"`
				} `json:"parameters"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &tl); err != nil {
			t.Fatal(err)
		}
		if tl.Function.Name == "finish" {
			_, ok := tl.Function.Parameters.Properties["verdict"]
			return ok
		}
	}
	t.Fatal("no finish tool")
	return false
}

// A reviewer run (OptFinish review) is offered verdict, reasons and changes on finish, and
// its verdict ends the excerpt as one JSON object (PTM-519). A worker's finish stays as it was.
func TestOpenAIReviewFinishCarriesTheVerdict(t *testing.T) {
	for _, review := range []bool{true, false} {
		srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
			if got := finishHasVerdict(t, req); got != review {
				t.Errorf("review=%v: finish offers a verdict = %v", review, got)
			}
			reply(w, "", "finish", `{"outcome":"done","report":"Read the diff.","verdict":"request_changes","reasons":["a","b"],"changes":"1. fix x"}`)
		})
		opts := map[string]string{}
		if review {
			opts[OptFinish] = FinishReview
		}
		st := launchWait(t, newTestRunner(srv.URL), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "review", RepoPath: t.TempDir(), Options: opts})
		if st.State != StateSucceeded || !strings.HasPrefix(st.Excerpt, "Read the diff.") {
			t.Fatalf("review=%v: status = %+v", review, st)
		}
		// Verdict keys are kept from any finish call: models add them unasked.
		i := strings.LastIndex(st.Excerpt, "{")
		var v map[string]any
		if i < 0 || json.Unmarshal([]byte(st.Excerpt[i:]), &v) != nil || v["verdict"] != "request_changes" || v["changes"] != "1. fix x" {
			t.Fatalf("review=%v: excerpt does not end with the verdict object: %q", review, st.Excerpt)
		}
		if rs, ok := v["reasons"].([]any); !ok || len(rs) != 2 {
			t.Fatalf("review=%v: reasons = %#v", review, v["reasons"])
		}
	}
}

// No verdict, or a blank one, adds nothing to the excerpt.
func TestOpenAIFinishWithoutVerdictKeepsTheReport(t *testing.T) {
	for _, args := range []string{`{"outcome":"done","report":"r"}`, `{"outcome":"done","report":"r","verdict":"","changes":""}`, `{"outcome":"done","report":"r","verdict":3}`} {
		f := finishCall{}
		if err := json.Unmarshal([]byte(args), &f); err != nil {
			t.Fatal(err)
		}
		if st := f.status(nil); st.Excerpt != "r" {
			t.Errorf("%s: excerpt = %q", args, st.Excerpt)
		}
	}
}

// A reviewer reloaded from StateDir keeps its finish schema when it resumes.
func TestOpenAIRestoredReviewerKeepsItsFinishSchema(t *testing.T) {
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		if !finishHasVerdict(t, req) {
			t.Errorf("request %d: the reviewer's finish lost its verdict", n)
		}
		reply(w, "", "finish", `{"outcome":"done","report":"ok","verdict":"approve"}`)
	})
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r1 := newTestRunner(srv.URL)
	r1.StateDir = dir
	h, err := r1.Launch(ctx, LaunchSpec{Provider: "testprov", Model: "m", Prompt: "review", RepoPath: t.TempDir(),
		Options: map[string]string{OptFinish: FinishReview}})
	if err != nil {
		t.Fatal(err)
	}
	if st, err := r1.Wait(ctx, h); err != nil || st.State != StateSucceeded {
		t.Fatalf("first leg = %+v, %v", st, err)
	}
	r1.Close(ctx)
	r2 := newTestRunner(srv.URL)
	r2.StateDir = dir
	if err := r2.Deliver(ctx, h, "look again"); err != nil {
		t.Fatal(err)
	}
	if st, err := r2.Wait(ctx, h); err != nil || st.State != StateSucceeded || !strings.Contains(st.Excerpt, `"verdict":"approve"`) {
		t.Fatalf("resumed leg = %+v, %v", st, err)
	}
}
