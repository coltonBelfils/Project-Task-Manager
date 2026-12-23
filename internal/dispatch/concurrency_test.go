package dispatch_test

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

// A Tick that runs while a Cancel of the same run is under way leaves the run alone, at once: it
// never verifies, merges or relaunches it (PTM-446). The API worker's thread reports that it has
// finished, so a Tick that did not respect the task's lock would verify and merge the run.
func TestTickLeavesARunBeingCancelledAlone(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia")
	tk := e.smallTask("Race", model.DifficultyEasy)
	r := e.dispatch(tk.Key)
	e.link.inspect[r.ThreadID] = "succeeded"
	e.link.inspectOut[r.ThreadID] = "done"
	before := len(e.link.kinds())
	ticks := 0
	e.link.hook = func(cmd model.LinkCommand) {
		if cmd.Kind == model.LinkCmdRunnerCancel {
			ticks++
			e.link.hook = nil
			within(t, "a tick during a cancel", e.tick)
		}
	}
	if _, err := e.o.Cancel(e.ctx, r.ID, "race"); err != nil || ticks != 1 {
		t.Fatalf("cancel: %v, ticks %d", err, ticks)
	}
	if got := e.run(r.ID); got.State != model.RunCancelled || len(e.runs(tk.Key)) != 1 {
		t.Fatalf("run after tick and cancel: %+v, runs %d", got, len(e.runs(tk.Key)))
	}
	for _, k := range e.link.kinds()[before:] {
		switch k {
		case model.LinkCmdVerifyRun, model.LinkCmdGitMerge, model.LinkCmdRunnerLaunch, model.LinkCmdRunnerInspect:
			t.Errorf("tick sent %s for a run being cancelled", k)
		}
	}
	if got := e.taskState(tk.Key); got.Status == model.StatusDone {
		t.Fatalf("the task must not complete: %+v", got)
	}
}

// One task's long step does not hold up another task in Tick.
func TestTickGoesOnPastABusyTask(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia")
	slow, quick := e.dispatch(e.smallTask("Slow", model.DifficultyEasy).Key), e.dispatch(e.smallTask("Quick", model.DifficultyEasy).Key)
	e.link.inspect[quick.ThreadID] = "succeeded"
	e.link.hook = func(cmd model.LinkCommand) {
		if cmd.Kind == model.LinkCmdVerifyRun && cmd.RunID == slow.ID {
			within(t, "a tick during a verification", e.tick)
			if got := e.run(quick.ID); got.State != model.RunSucceeded {
				t.Errorf("the other task's run: %+v", got)
			}
		}
	}
	if got := e.finished(slow, model.WorkerReport{Summary: "done"}); got.State != model.RunSucceeded {
		t.Fatalf("slow run: %+v", got)
	}
}

// An update that expects the run in another state, or in another phase, is refused, so
// a route that read the run before someone else moved it cannot move it again (PTM-446).
func TestUpdateRunIsCompareAndSet(t *testing.T) {
	e := newEnv(t)
	tk := e.task("CAS", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	if _, err := e.st.UpdateDispatchRun(e.ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunVerifying), ExpectState: model.RunLaunching}); err == nil ||
		!strings.Contains(err.Error(), "is running, not launching") {
		t.Fatalf("stale state: %v", err)
	}
	if _, err := e.st.UpdateDispatchRun(e.ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunVerifying), ExpectState: model.RunRunning,
		ExpectPhase: ptr(model.PhaseReviewing)}); err == nil || !strings.Contains(err.Error(), `phase ""`) {
		t.Fatalf("stale phase: %v", err)
	}
	got, err := e.st.UpdateDispatchRun(e.ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunVerifying), ExpectState: model.RunRunning,
		ExpectPhase: ptr(model.RunPhase(""))})
	if err != nil || got.State != model.RunVerifying {
		t.Fatalf("matching update: %+v %v", got, err)
	}
}
