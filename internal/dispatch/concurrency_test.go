package dispatch_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/model"
)

// runLocks plays the server's per-run locks (remote.App.lockRun): one mutex per run.
type runLocks struct {
	mu sync.Mutex
	m  map[int64]*sync.Mutex
}

func (l *runLocks) lock(id int64) func() {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[int64]*sync.Mutex{}
	}
	m := l.m[id]
	if m == nil {
		m = &sync.Mutex{}
		l.m[id] = m
	}
	l.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// A Tick and a Cancel of the same run, run at once, must end with the run cancelled: never
// verified, merged or relaunched by the Tick (PTM-446). Cancel takes the run's lock, as the
// server's runEvent does, and is held inside runner.cancel until the Tick has listed the run
// and asked for its lock, so the two always overlap. The API worker's thread reports that it
// has finished, so a Tick that does not wait would verify and merge the run.
func TestTickAndCancelOfOneRunEndCancelled(t *testing.T) {
	e := newEnv(t)
	e.freeMachine(true, "nvidia")
	locks := &runLocks{}
	tickWants := make(chan int64, 64)
	e.o.LockRun = func(id int64) func() {
		tickWants <- id
		return locks.lock(id)
	}
	for i := 0; i < 25; i++ {
		tk := e.smallTask("Race "+string(rune('a'+i)), model.DifficultyEasy)
		r := e.dispatch(tk.Key)
		if r.State != model.RunRunning || r.ThreadID == "" {
			t.Fatalf("iteration %d: run %+v", i, r)
		}
		e.link.mu.Lock()
		e.link.inspect[r.ThreadID] = "succeeded"
		e.link.inspectOut[r.ThreadID] = "done"
		before := len(e.link.cmds)
		e.link.mu.Unlock()
		e.link.hook = func(cmd model.LinkCommand) {
			if cmd.Kind != model.LinkCmdRunnerCancel {
				return
			}
			select {
			case id := <-tickWants:
				if id != r.ID {
					t.Errorf("iteration %d: tick locked run %d, not %d", i, id, r.ID)
				}
			case <-time.After(5 * time.Second):
				t.Errorf("iteration %d: tick never asked for run %d's lock", i, r.ID)
			}
		}

		var wg sync.WaitGroup
		var cancelErr, tickErr error
		cancelling := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			unlock := locks.lock(r.ID)
			close(cancelling)
			defer unlock()
			_, cancelErr = e.o.Cancel(e.ctx, r.ID, "race")
		}()
		go func() {
			defer wg.Done()
			<-cancelling
			tickErr = e.o.Tick(e.ctx)
		}()
		wg.Wait()
		e.link.hook = nil
		if cancelErr != nil || tickErr != nil {
			t.Fatalf("iteration %d: cancel %v, tick %v", i, cancelErr, tickErr)
		}
		if got := e.run(r.ID); got.State != model.RunCancelled {
			t.Fatalf("iteration %d: run after tick and cancel: %+v", i, got)
		}
		if runs := e.runs(tk.Key); len(runs) != 1 {
			t.Fatalf("iteration %d: the cancelled run must not be relaunched: %d runs", i, len(runs))
		}
		e.link.mu.Lock()
		for _, c := range e.link.cmds[before:] {
			switch c.Kind {
			case model.LinkCmdVerifyRun, model.LinkCmdGitMerge, model.LinkCmdRunnerLaunch, model.LinkCmdRunnerInspect:
				t.Errorf("iteration %d: tick sent %s for a run being cancelled", i, c.Kind)
			}
		}
		e.link.mu.Unlock()
		if got := e.taskState(tk.Key); got.Status == model.StatusDone {
			t.Fatalf("iteration %d: the task must not complete: %+v", i, got)
		}
		for len(tickWants) > 0 {
			<-tickWants
		}
	}
}

// An update that expects the run in another state, or with another error code, is refused, so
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
		ExpectErrorCode: ptr("REVIEWING")}); err == nil || !strings.Contains(err.Error(), `error code ""`) {
		t.Fatalf("stale error code: %v", err)
	}
	got, err := e.st.UpdateDispatchRun(e.ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunVerifying), ExpectState: model.RunRunning,
		ExpectErrorCode: ptr("")})
	if err != nil || got.State != model.RunVerifying {
		t.Fatalf("matching update: %+v %v", got, err)
	}
}
