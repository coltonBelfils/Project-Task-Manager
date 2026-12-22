package dispatch_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/orchstore"
)

// A consult's or reviewer's end changes the worker run that waits for it, so it takes that
// run's lock too, as the worker's own events and Tick do (PTM-835).

// reviewing returns a finished worker run and the reviewer run it waits for.
func (e *env) reviewing(title string) (model.Task, model.DispatchRun, model.DispatchRun) {
	e.t.Helper()
	tk := e.unverifiedTask(title)
	w := e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."})
	if w.ErrorCode != dispatch.ErrCodeReviewing {
		e.t.Fatalf("worker: %+v", w)
	}
	return tk, w, e.reviewerOf(w)
}

// within fails the test if f does not return in time: a deadlock.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("%s: deadlock", what)
	}
}

func TestChildEventsWaitForTheWorkersLock(t *testing.T) {
	approve := model.WorkerReport{Summary: verdict("approve", "fine", "")}
	for name, event := range map[string]func(*env, int64) error{
		"verdict": func(e *env, id int64) error { _, err := e.o.WorkerFinished(e.ctx, id, approve); return err },
		"rate limit": func(e *env, id int64) error {
			_, err := e.o.RateLimited(e.ctx, id, "limit", "")
			return err
		},
		"cancel": func(e *env, id int64) error { _, err := e.o.Cancel(e.ctx, id, ""); return err },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tk, w, rv := e.reviewing("Reword the README")
			locks, asked := &runLocks{}, make(chan int64, 8)
			unlock := locks.lock(w.ID) // an event of the worker is being handled
			e.o.LockRun = func(id int64) func() {
				asked <- id
				return locks.lock(id)
			}
			done := make(chan error, 1)
			go func() { done <- event(e, rv.ID) }()
			select {
			case id := <-asked:
				if id != w.ID {
					t.Fatalf("locked run %d, want the worker %d", id, w.ID)
				}
			case err := <-done:
				t.Fatalf("handled without the worker's lock: %v, worker %+v", err, e.run(w.ID))
			case <-time.After(20 * time.Second):
				t.Fatal("neither locked nor finished")
			}
			if _, err := e.o.Cancel(dispatch.HoldingRun(e.ctx, w.ID), w.ID, "changed my mind"); err != nil {
				t.Fatal(err)
			}
			unlock()
			within(t, name, func() { <-done })
			if got := e.run(w.ID); got.State != model.RunCancelled {
				t.Fatalf("worker: %+v", got)
			}
			if got := e.taskState(tk.Key); got.Status != model.StatusTodo {
				t.Fatalf("task of a cancelled run: %s", got.Status)
			}
			for _, k := range e.link.kinds() {
				if k == model.LinkCmdGitMerge {
					t.Fatal("a cancelled run was merged")
				}
			}
			for _, r := range e.reviewers(tk.Key) {
				if !model.RunStateTerminal(r.State) {
					t.Fatalf("reviewer left running: %+v", r)
				}
			}
		})
	}
}

// A worker's event that starts a consult or reviewer which fails at once hands back to the
// worker while its lock is held.
func TestChildFailingAtLaunchDoesNotDeadlock(t *testing.T) {
	for name, tc := range map[string]struct {
		verified bool
		rep      model.WorkerReport
	}{
		"reviewer": {false, model.WorkerReport{Summary: "Reworded."}},
		"consult":  {true, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "the tests fail and I cannot see why"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			locks := &runLocks{}
			e.o.LockRun = locks.lock
			key := ""
			if tc.verified {
				key = e.task("Work", model.DifficultyMedium).Key
			} else {
				key = e.unverifiedTask("Reword the README").Key
			}
			w := e.dispatchAt(key, 3)
			ps, err := e.o.Store.Profiles(e.ctx, "DSP")
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range ps {
				if p.Band > 3 {
					e.link.launchErr[p.ModelSlug] = "rate_limit: slow down"
				}
			}
			within(t, name, func() {
				defer locks.lock(w.ID)()
				_, _ = e.o.WorkerFinished(dispatch.HoldingRun(e.ctx, w.ID), w.ID, tc.rep)
			})
			if len(e.runs(key)) < 2 {
				t.Fatal("no consult or reviewer was tried")
			}
		})
	}
}

func TestReviewerOfAWorkerCancelledWhileItLaunchesIsWithdrawn(t *testing.T) {
	e := newEnv(t)
	tk, w, rv := e.reviewing("Reword the README")
	e.link.hook = func(c model.LinkCommand) {
		if c.Kind == model.LinkCmdRunnerLaunch { // the next reviewer
			if _, err := e.st.UpdateDispatchRun(e.ctx, w.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled), ErrorCode: ptr("")}); err != nil {
				t.Error(err)
			}
		}
	}
	e.limited(rv, "limit", "")
	rs := e.reviewers(tk.Key)
	if len(rs) != 2 {
		t.Fatalf("reviewers: %+v", rs)
	}
	for _, r := range rs {
		if !model.RunStateTerminal(r.State) {
			t.Fatalf("reviewer of a cancelled worker still runs: %+v", r)
		}
	}
	if !slices.Contains(e.link.cancelled, rs[1].ThreadID) {
		t.Fatalf("its thread was not stopped: %v", e.link.cancelled)
	}
}

func TestReviewerIsDoneBeforeTheMerge(t *testing.T) {
	e := newEnv(t)
	_, w, rv := e.reviewing("Reword the README")
	during := ""
	e.link.hook = func(c model.LinkCommand) {
		if c.Kind == model.LinkCmdGitMerge {
			during = e.run(rv.ID).State
		}
	}
	e.finished(rv, model.WorkerReport{Summary: verdict("approve", "fine", "")})
	if during != model.RunSucceeded || e.run(w.ID).State != model.RunSucceeded {
		t.Fatalf("reviewer during the merge: %q, worker %+v", during, e.run(w.ID))
	}
}

// flakyStore refuses the first update of run id that expects it to be under review.
type flakyStore struct {
	orchstore.Store
	id   int64
	left *int
}

func (f flakyStore) UpdateRun(ctx context.Context, id int64, p model.DispatchRunPatch) (model.DispatchRun, error) {
	if id == f.id && *f.left > 0 && p.ExpectErrorCode != nil && *p.ExpectErrorCode == dispatch.ErrCodeReviewing {
		*f.left--
		return model.DispatchRun{}, errors.New("database is locked")
	}
	return f.Store.UpdateRun(ctx, id, p)
}

func TestVerdictSurvivesATransientError(t *testing.T) {
	for v, want := range map[string]string{"approve": model.RunSucceeded, "request_changes": model.RunRunning} {
		t.Run(v, func(t *testing.T) {
			e := newEnv(t)
			tk, w, rv := e.reviewing("Reword the README")
			e.o.Store = flakyStore{orchstore.Store{S: e.st}, w.ID, ptr(1)}
			if _, err := e.o.WorkerFinished(e.ctx, rv.ID, model.WorkerReport{Summary: verdict(v, "because", "say it better")}); err == nil {
				t.Fatal("the error was swallowed")
			}
			if got := e.run(rv.ID); model.RunStateTerminal(got.State) {
				t.Fatalf("the reviewer ended before its verdict counted: %+v", got)
			}
			e.tick()
			if got := e.run(w.ID); got.State != want {
				t.Fatalf("worker: %+v", got)
			}
			if got := e.run(rv.ID); got.State != model.RunSucceeded || len(e.reviewers(tk.Key)) != 1 {
				t.Fatalf("reviewer: %+v", got)
			}
		})
	}
}

// Whichever of a verdict and a cancel of the worker comes first wins, whole.
func TestVerdictAndCancelOfTheWorkerRace(t *testing.T) {
	for i := 0; i < 15; i++ {
		e := newEnv(t)
		locks := &runLocks{}
		e.o.LockRun = locks.lock
		tk, w, rv := e.reviewing("Reword the README")
		handle := func(id int64, f func(context.Context)) func() {
			return func() {
				defer locks.lock(id)()
				f(dispatch.HoldingRun(e.ctx, id))
			}
		}
		var wg sync.WaitGroup
		for _, f := range []func(){
			handle(rv.ID, func(ctx context.Context) {
				_, _ = e.o.WorkerFinished(ctx, rv.ID, model.WorkerReport{Summary: verdict("approve", "fine", "")})
			}),
			handle(w.ID, func(ctx context.Context) { _, _ = e.o.Cancel(ctx, w.ID, "race") }),
			func() { _ = e.o.Tick(e.ctx) },
		} {
			wg.Add(1)
			go func() { defer wg.Done(); f() }()
		}
		within(t, "race", wg.Wait)
		got, task := e.run(w.ID), e.taskState(tk.Key)
		if ok := got.State == model.RunSucceeded && task.Status == model.StatusDone ||
			got.State == model.RunCancelled && task.Status == model.StatusTodo; !ok {
			t.Fatalf("round %d: run %s, task %s", i, got.State, task.Status)
		}
		if r := e.run(rv.ID); !model.RunStateTerminal(r.State) || len(e.reviewers(tk.Key)) != 1 {
			t.Fatalf("round %d: reviewer %+v", i, r)
		}
	}
}
