package dispatch_test

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

// After a restart ptm-link reports an openai_compat run it saved while it was going as
// missing and interrupted (PTM-471). The orchestrator resumes it with runner.deliver from its
// saved conversation instead of relaunching it (PTM-490).

func (e *env) interruptedAPIRun() (model.Task, model.DispatchRun) {
	e.t.Helper()
	e.freeMachine(true, "nvidia")
	tk := e.smallTask("Free work", model.DifficultyEasy)
	r := e.dispatch(tk.Key)
	if r.Adapter != "openai_compat" || r.State != model.RunRunning {
		e.t.Fatalf("free run: %+v", r)
	}
	e.link.inspect[r.ThreadID] = "missing"
	e.link.interrupted[r.ThreadID] = true
	e.link.inspectUsage[r.ThreadID] = &model.UsageDelta{Provider: r.Provider, Model: r.Model, Effort: r.Effort,
		InputTokens: 60, OutputTokens: 10, CachedTokens: 40, Requests: 1}
	return tk, r
}

func TestTickResumesAnInterruptedAPIWorker(t *testing.T) {
	e := newEnv(t)
	tk, r := e.interruptedAPIRun()
	e.tick()

	if len(e.runs(tk.Key)) != 1 {
		t.Fatalf("an interrupted run is resumed, not relaunched: %+v", e.runs(tk.Key))
	}
	if got := e.run(r.ID); got.State != model.RunRunning || !strings.HasPrefix(got.StatusNote, "resumed after ptm-link restarted") {
		t.Fatalf("resumed run: %+v", got)
	}
	if len(e.link.delivered) != 1 || !strings.HasPrefix(e.link.delivered[0], r.ThreadID+": ptm-link restarted") {
		t.Fatalf("delivered: %q", e.link.delivered)
	}
	if len(e.link.launched) != 1 {
		t.Fatalf("no second launch: %+v", e.link.launched)
	}
	atts, err := e.st.ListTaskAttempts(e.ctx, "DSP", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	var recorded bool
	for _, a := range atts {
		if a.DispatchRunID != nil && *a.DispatchRunID == r.ID && a.InputTokens == 60 && a.OutputTokens == 10 && a.CachedTokens == 40 {
			recorded = true
		}
	}
	if !recorded {
		t.Fatalf("the interrupted run's usage is recorded: %+v", atts)
	}

	// The resumed worker goes on and finishes as usual.
	e.link.inspect[r.ThreadID] = "succeeded"
	e.tick()
	if got := e.run(r.ID); got.State != model.RunSucceeded {
		t.Fatalf("resumed run after it finished: %+v", got)
	}
}

func TestReconnectResumesAnInterruptedAPIWorker(t *testing.T) {
	e := newEnv(t)
	tk, r := e.interruptedAPIRun()
	if err := e.o.Reconnected(e.ctx, r.Machine); err != nil {
		t.Fatal(err)
	}
	if len(e.runs(tk.Key)) != 1 || len(e.link.delivered) != 1 {
		t.Fatalf("runs %+v delivered %q", e.runs(tk.Key), e.link.delivered)
	}
	if got := e.run(r.ID); got.State != model.RunRunning {
		t.Fatalf("resumed run: %+v", got)
	}
}

// A delivery ptm-link refuses (say, the provider's URL changed) falls back to the relaunch.
func TestInterruptedAPIWorkerRelaunchedWhenDeliverFails(t *testing.T) {
	e := newEnv(t)
	tk, r := e.interruptedAPIRun()
	e.link.deliverErr[r.ThreadID] = "resume: the saved URL is not the preset's"
	e.tick()
	next := e.latest(tk.Key)
	if next.ID == r.ID || next.Move != model.MoveResume || next.FailoverFromRunID == nil || *next.FailoverFromRunID != r.ID ||
		next.State != model.RunRunning {
		t.Fatalf("relaunched run: %+v (delivered %q)", next, e.link.delivered)
	}
	if got := e.run(r.ID); got.State != model.RunFailed {
		t.Fatalf("interrupted run after relaunch: %+v", got)
	}
}

// A run is resumed once: interrupted again, it takes the relaunch path.
func TestInterruptedAPIWorkerResumedOnlyOnce(t *testing.T) {
	e := newEnv(t)
	tk, r := e.interruptedAPIRun()
	e.tick() // resumed
	e.tick() // interrupted again
	if len(e.link.delivered) != 1 {
		t.Fatalf("one resume only: %q", e.link.delivered)
	}
	if next := e.latest(tk.Key); next.ID == r.ID || next.Move != model.MoveResume {
		t.Fatalf("second interruption relaunches: %+v", next)
	}
}

// A run ptm-link merely lost (not saved) is relaunched as before.
func TestMissingAPIWorkerWithoutStateIsRelaunched(t *testing.T) {
	e := newEnv(t)
	tk, r := e.interruptedAPIRun()
	e.link.interrupted[r.ThreadID] = false
	e.tick()
	if len(e.link.delivered) != 0 {
		t.Fatalf("nothing to resume: %q", e.link.delivered)
	}
	if next := e.latest(tk.Key); next.ID == r.ID || next.Move != model.MoveResume {
		t.Fatalf("lost run relaunches: %+v", next)
	}
}
