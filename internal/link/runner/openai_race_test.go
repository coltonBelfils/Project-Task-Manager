package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// PTM-846: a run is published only with its first leg going, so stopping the runner's runs
// while others launch never meets a run without a cancel func.
func TestOpenAILaunchWhileRunsAreStopped(t *testing.T) {
	srv, _ := mockAPI(t, func(_ int, _ gotRequest, w http.ResponseWriter) { reply(w, "hello") })
	r := newTestRunner(srv.URL)
	stop := make(chan struct{})
	var stopping, launching sync.WaitGroup
	for range 4 {
		stopping.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					r.CancelActive(context.Background())
					r.Busy(time.Minute)
				}
			}
		})
	}
	for range 4 {
		launching.Go(func() {
			for range 200 {
				if _, err := r.Launch(context.Background(), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p",
					Options: map[string]string{OptMode: "chat"}}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	launching.Wait()
	close(stop)
	stopping.Wait()
	r.Close(context.Background())
}

// PTM-846: Deliver accepts a message only if the model will read it. A run that finished is
// resumed even while its last state is still being saved, before its leg counts as stopped.
func TestOpenAIDeliverWhileFinishedLegIsSaved(t *testing.T) {
	var replied atomic.Bool
	launched, saving := make(chan struct{}), make(chan struct{})
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		// No reply before Launch is done: its own save needs run.mu, which the leg holds while
		// it looks at the clock below (PTM-988).
		<-launched
		if n == 2 && !req.hasMessage("user", "one more thing") {
			t.Error("the resumed request lacks the message")
		}
		reply(w, "", "finish", `{"outcome":"done","report":"ok"}`)
		replied.Store(true)
	})
	r := newTestRunner(srv.URL)
	r.StateDir = t.TempDir()
	var run *openaiRun
	var hold sync.Once
	r.now = func() time.Time {
		// The first look at the clock after the reply is the leg ending: hold its save.
		if replied.Load() {
			hold.Do(func() {
				run.saveMu.Lock()
				close(saving)
			})
		}
		return time.Now()
	}
	h, err := r.Launch(context.Background(), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	run = r.runs[h.ExternalID]
	r.mu.Unlock()
	close(launched)
	<-saving
	waitFor(t, "the finished leg", func() bool {
		run.mu.Lock()
		defer run.mu.Unlock()
		return !run.finished.IsZero()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	waited := make(chan RunStatus, 1)
	go func() {
		st, _ := r.Wait(ctx, h)
		waited <- st
	}()
	if err := r.Deliver(ctx, h, "one more thing"); err != nil {
		t.Fatal(err)
	}
	run.saveMu.Unlock()
	if st := <-waited; st.State != StateSucceeded || st.Usage == nil || st.Usage.Requests != 2 {
		t.Fatalf("status = %+v, want the run to go on with the message", st)
	}
}

// PTM-846: a caller that gives up mid-probe says nothing about the provider, so the next
// caller probes again instead of getting "unreachable" from the cache.
func TestProbeCancelledIsNotCached(t *testing.T) {
	var calls atomic.Int32
	arrived := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if calls.Add(1) == 1 {
			arrived <- struct{}{}
			<-req.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"chat-model"}]}`))
	}))
	t.Cleanup(srv.Close)
	r := newTestRunner(srv.URL)
	delete(r.Providers, "local")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-arrived
		cancel()
	}()
	if got := r.Probes(ctx, false); got[0].Offered() {
		t.Fatalf("cancelled probe = %+v", got)
	}
	if got := r.Probes(context.Background(), false); !got[0].Offered() {
		t.Fatalf("probe after a cancelled one = %+v, want the provider offered", got)
	}
}
