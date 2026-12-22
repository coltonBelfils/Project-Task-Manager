package dispatch_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

// Whatever a run was waiting for goes away with the step it leaves, whichever way it leaves it
// (PTM-865): its reviewer or consult, its open review decision, its paused merge.

func (e *env) redirect(r model.DispatchRun) {
	e.t.Helper()
	// Only the run it leaves behind matters here, not whether the next one could start.
	_, _ = e.o.Redirect(e.ctx, r.ID, dispatch.Target{Band: 6}, "")
	if got := e.run(r.ID); got.State != model.RunCancelled {
		e.t.Fatalf("redirected run: %+v", got)
	}
}

func (e *env) cancel(r model.DispatchRun) {
	e.t.Helper()
	if got, err := e.o.Cancel(e.ctx, r.ID, ""); err != nil || got.State != model.RunCancelled {
		e.t.Fatalf("cancel: %+v %v", got, err)
	}
}

func (e *env) escalate(r model.DispatchRun) {
	e.t.Helper()
	e.finished(r, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "the tests fail and I cannot see why"})
}

func (e *env) stopped(r model.DispatchRun) {
	e.t.Helper()
	if got := e.run(r.ID); !model.RunStateTerminal(got.State) {
		e.t.Fatalf("run %d still runs: %s", r.ID, got.State)
	}
	if !slices.Contains(e.link.cancelled, r.ThreadID) {
		e.t.Fatalf("thread %s was not stopped: %v", r.ThreadID, e.link.cancelled)
	}
}

func TestLeavingAReviewStopsTheReviewer(t *testing.T) {
	for name, leave := range map[string]func(*env, model.DispatchRun){
		"cancel": (*env).cancel, "redirect": (*env).redirect, "escalate": (*env).escalate,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			_, w, rv := e.reviewing("Reword the README")
			leave(e, w)
			e.stopped(rv)
		})
	}
}

func TestLeavingTheUsersReviewWithdrawsIt(t *testing.T) {
	for name, leave := range map[string]func(*env, model.DispatchRun){
		"cancel": (*env).cancel, "redirect": (*env).redirect, "escalate": (*env).escalate,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tk := e.unverifiedTask("Reword the README")
			w := e.reviewDefers(e.finished(e.dispatchAt(tk.Key, 3), model.WorkerReport{Summary: "Reworded."}))
			d := e.reviewDecision(w)
			leave(e, w)
			if got := e.taskState(d.Key); got.Status != model.StatusCancelled {
				t.Fatalf("the review of a change that will not merge is %s", got.Status)
			}
		})
	}
}

func TestLeavingAnEscalationStopsItsConsult(t *testing.T) {
	for name, leave := range map[string]func(*env, model.DispatchRun){"cancel": (*env).cancel, "redirect": (*env).redirect} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tk := e.task("Hard", model.DifficultyMedium)
			w := e.dispatch(tk.Key)
			e.escalate(w)
			c := e.latest(tk.Key)
			if c.Role != model.RoleConsult || c.State != model.RunRunning {
				t.Fatalf("consult: %+v", c)
			}
			leave(e, w)
			e.stopped(c)
		})
	}
}

func TestLeavingAConflictAbortsTheMerge(t *testing.T) {
	limited := func(e *env, r model.DispatchRun) { e.limited(r, "limit", "") }
	for name, leave := range map[string]func(*env, model.DispatchRun){
		"cancel": (*env).cancel, "redirect": (*env).redirect, "escalate": (*env).escalate, "rate limit": limited,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tk := e.task("Conflicting", model.DifficultyMedium)
			r := e.inConflict(e.dispatch(tk.Key))
			commits := e.count(model.LinkCmdGitCommit)
			leave(e, r)
			if !slices.Equal(e.link.aborted, []string{r.TaskBranch}) {
				t.Fatalf("aborted merges: %v", e.link.aborted)
			}
			if n := e.count(model.LinkCmdGitCommit); n != commits {
				t.Fatal("tried to commit a worktree in the middle of a merge")
			}
		})
	}
	t.Run("small band", func(t *testing.T) {
		e := newEnv(t)
		tk := e.task("Conflicting", model.DifficultyMedium)
		r := e.dispatchAt(tk.Key, 2)
		e.link.merge = []string{"conflict"}
		if r = e.finished(r, model.WorkerReport{Summary: "done"}); r.State != model.RunFailed || len(e.link.aborted) != 1 {
			t.Fatalf("run %s, aborted %v", r.State, e.link.aborted)
		}
	})
}

// A merge ptm could not abort stays in the worktree, so the task says where.
func TestAMergeThatCannotBeAbortedIsSaidOnTheTask(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Conflicting", model.DifficultyMedium)
	r := e.inConflict(e.dispatch(tk.Key))
	e.link.abortErr = "index.lock exists"
	e.escalate(r)
	d, err := e.st.GetTask(e.ctx, "DSP", tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range d.Comments {
		if strings.Contains(c.Body, "could not abort it") && strings.Contains(c.Body, r.WorktreePath) && strings.Contains(c.Body, "index.lock exists") {
			return
		}
	}
	t.Fatalf("comments: %+v", d.Comments)
}

// A run orphaned while its worker resolved a conflict still has that conflict when its machine
// comes back: its next finished turn resumes the merge.
func TestOrphanedConflictResolverComesBackResolving(t *testing.T) {
	e := newEnv(t)
	r := e.inConflict(e.dispatch(e.task("Conflicting", model.DifficultyMedium).Key))
	online, since := false, e.now
	e.o.Online = func(string) (bool, time.Time) { return online, since }
	e.now = since.Add(11 * time.Minute)
	e.tick()
	if got := e.run(r.ID); got.State != model.RunOrphaned || len(e.link.aborted) != 0 {
		t.Fatalf("orphaned: %+v aborted %v", got, e.link.aborted)
	}
	online = true
	if err := e.o.Reconnected(e.ctx, r.Machine); err != nil {
		t.Fatal(err)
	}
	if got := e.run(r.ID); got.State != model.RunResolvingConflict {
		t.Fatalf("after reconnect: %+v", got)
	}
}

// An interrupted API worker is resumed once: a second loss relaunches it, even when its status
// note has said something else in between.
func TestAnInterruptedRunIsResumedOnlyOnce(t *testing.T) {
	e := newEnv(t)
	tk, r := e.apiRunInBand3()
	e.link.inspect[r.ThreadID] = "missing"
	e.link.interrupted[r.ThreadID] = true
	e.tick()
	if len(e.link.delivered) != 1 {
		t.Fatalf("not resumed: %v", e.link.delivered)
	}
	online, since := false, e.now
	e.o.Online = func(string) (bool, time.Time) { return online, since }
	e.now = since.Add(2 * time.Minute)
	e.tick() // "machine offline since ..."
	online = true
	e.tick()
	if n := e.latest(tk.Key); len(e.link.delivered) != 1 || n.ID == r.ID {
		t.Fatalf("resumed again: delivered %v, latest %+v", e.link.delivered, n)
	}
}

// Resuming once counts per turn: a worker that finished the turn it was resumed in is resumed
// again when a later turn is interrupted.
func TestAFinishedTurnAllowsAnotherResume(t *testing.T) {
	e := newEnv(t)
	tk, r := e.apiRunInBand3()
	e.link.inspect[r.ThreadID] = "missing"
	e.link.interrupted[r.ThreadID] = true
	e.tick() // resumed
	e.link.verify = []string{"fail"}
	if got := e.finished(r, model.WorkerReport{Summary: "done"}); got.State != model.RunRunning {
		t.Fatalf("after a failed verification: %+v", got)
	}
	e.tick() // interrupted while it fixes the failure
	if n := e.latest(tk.Key); n.ID != r.ID || len(e.link.delivered) != 3 {
		t.Fatalf("relaunched instead of resumed: %+v, delivered %q", n, e.link.delivered)
	}
}

// A rate limit reported after the worker's work was checked does not take the run away from
// its review.
func TestRateLimitAfterTheWorkIsDoneChangesNothing(t *testing.T) {
	e := newEnv(t)
	tk, w, _ := e.reviewing("Reword the README")
	if _, err := e.o.RateLimited(e.ctx, w.ID, "limit", ""); err != nil {
		t.Fatal(err)
	}
	if got := e.run(w.ID); got.State != model.RunVerifying || len(e.runs(tk.Key)) != 2 {
		t.Fatalf("worker: %+v", got)
	}
}
