package dispatch_test

import (
	"strings"
	"testing"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

// apiRunInBand3 is a hookless (openai_compat) run in a band that resolves its own conflicts.
func (e *env) apiRunInBand3() (model.Task, model.DispatchRun) {
	e.t.Helper()
	e.freeMachine(true, "nvidia")
	tk := e.smallTask("Free work", model.DifficultyEasy)
	r := e.dispatchAt(tk.Key, 3)
	if r.Adapter != "openai_compat" || r.State != model.RunRunning {
		e.t.Fatalf("api run: %+v", r)
	}
	return tk, r
}

// inConflict finishes r into a merge conflict that is sent back to its worker.
func (e *env) inConflict(r model.DispatchRun) model.DispatchRun {
	e.t.Helper()
	e.link.merge = append([]string{"conflict"}, e.link.merge...)
	r = e.finished(r, dispatch.Report{Summary: "done"})
	if r.State != model.RunResolvingConflict {
		e.t.Fatalf("conflict: %+v", r)
	}
	return r
}

// A hook-based worker reports that it resolved the conflict only by ending its turn (PTM-830).
func TestTurnEndResumesAConflictedMerge(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Conflicting", model.DifficultyMedium)
	r := e.inConflict(e.dispatch(tk.Key))
	r, err := e.o.TurnEnded(e.ctx, r.ID, "Resolved it.")
	if err != nil || r.State != model.RunSucceeded {
		t.Fatalf("after the turn ended: %+v %v", r, err)
	}
	if k := e.link.kinds(); k[len(k)-1] != model.LinkCmdGitResume {
		t.Fatalf("commands: %v", k)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusDone {
		t.Fatalf("task: %s", got.Status)
	}
}

func TestTickResumesAConflictedMergeOfAnAPIWorker(t *testing.T) {
	e := newEnv(t)
	tk, r := e.apiRunInBand3()
	r = e.inConflict(r)
	e.tick() // still resolving
	if got := e.run(r.ID); got.State != model.RunResolvingConflict {
		t.Fatalf("while resolving: %+v", got)
	}
	e.link.inspect[r.ThreadID] = "succeeded"
	e.tick()
	if got := e.run(r.ID); got.State != model.RunSucceeded || e.taskState(tk.Key).Status != model.StatusDone {
		t.Fatalf("after resolving: %+v", got)
	}
}

func TestInterruptedConflictResolverStaysResolving(t *testing.T) {
	e := newEnv(t)
	_, r := e.apiRunInBand3()
	r = e.inConflict(r)
	e.link.inspect[r.ThreadID] = "missing"
	e.link.interrupted[r.ThreadID] = true
	e.tick()
	if got := e.run(r.ID); got.State != model.RunResolvingConflict || !strings.HasPrefix(got.StatusNote, "resumed after") {
		t.Fatalf("resumed run: %+v", got)
	}
}

// Until the conflict packet is delivered the worker still shows its previous turn as finished,
// so the run must not look like one that waits for the worker.
func TestConflictIsDeliveredBeforeTheRunWaitsForIt(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Conflicting", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	during := ""
	e.link.hook = func(c model.LinkCommand) {
		if c.Kind == model.LinkCmdRunnerDeliver {
			during = e.run(r.ID).State
		}
	}
	e.inConflict(r)
	if during != model.RunMerging {
		t.Fatalf("state during the delivery: %q", during)
	}
}

func TestUnresolvedConflictStopsAtTheRetryLimit(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Conflicting", model.DifficultyMedium)
	e.settings(model.DispatchSettingsPatch{MaxVerifyRetries: ptr(2)})
	e.link.merge = []string{"conflict", "conflict", "conflict", "conflict", "conflict"}
	r := e.inConflict(e.dispatch(tk.Key))
	turns := 0
	for ; r.State == model.RunResolvingConflict && turns < 10; turns++ {
		var err error
		if r, err = e.o.TurnEnded(e.ctx, r.ID, "I could not."); err != nil {
			t.Fatal(err)
		}
	}
	if turns != 3 || r.State != model.RunFailed || len(e.asks()) != 1 {
		t.Fatalf("after %d turns: %+v asks=%d", turns, r, len(e.asks()))
	}
}
