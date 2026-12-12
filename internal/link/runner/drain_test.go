package runner

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestScriptRunnerBusyUntilFinishedRunIsInspected(t *testing.T) {
	ctx := context.Background()
	r := NewScriptRunner()
	if got := r.Busy(time.Minute); len(got) != 0 {
		t.Fatalf("new runner is busy: %v", got)
	}
	h, err := r.Launch(ctx, LaunchSpec{RepoPath: t.TempDir(), Command: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	done := r.runs[h.ExternalID].done
	r.mu.Unlock()
	<-done
	// The result is only in memory: a restart now would lose it.
	if got := r.Busy(time.Minute); len(got) != 1 {
		t.Fatalf("unreported result: %v", got)
	}
	if got := r.Busy(0); len(got) != 0 {
		t.Fatalf("past the grace: %v", got)
	}
	if _, err := r.Inspect(ctx, h); err != nil {
		t.Fatal(err)
	}
	if got := r.Busy(time.Minute); len(got) != 0 {
		t.Fatalf("reported result: %v", got)
	}
}

func TestScriptRunnerCancelActive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r := NewScriptRunner()
	h, err := r.Launch(ctx, LaunchSpec{RepoPath: t.TempDir(), Command: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Busy(0); len(got) != 1 {
		t.Fatalf("running: %v", got)
	}
	r.CancelActive(ctx)
	st, err := r.Inspect(ctx, h)
	if err != nil || st.State != StateCancelled {
		t.Fatalf("after cancel: %+v %v", st, err)
	}
}

func TestOpenAIRunnerBusyAndCancelActive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	release := make(chan struct{})
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		if n == 2 { // the second run hangs until it is cancelled
			<-req.ctx.Done()
			return
		}
		<-release
		reply(w, "hello")
	})
	r := NewOpenAICompatRunner(map[string]OpenAIProvider{"mock": {Provider: "mock", BaseURL: srv.URL + "/v1"}})
	spec := LaunchSpec{Provider: "mock", Model: "m", Prompt: "hi", Options: map[string]string{OptMode: "chat"}}
	h, err := r.Launch(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Busy(0); len(got) != 1 {
		t.Fatalf("running: %v", got)
	}
	close(release)
	done, _ := r.lookup(h).current()
	<-done
	if got := r.Busy(time.Minute); len(got) != 1 {
		t.Fatalf("unreported result: %v", got)
	}
	if st, err := r.Inspect(ctx, h); err != nil || st.State != StateSucceeded {
		t.Fatalf("inspect: %+v %v", st, err)
	}
	if got := r.Busy(time.Minute); len(got) != 0 {
		t.Fatalf("reported: %v", got)
	}

	h2, err := r.Launch(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	r.CancelActive(ctx)
	if st, err := r.Inspect(ctx, h2); err != nil || st.State != StateCancelled {
		t.Fatalf("after cancel: %+v %v", st, err)
	}
}
