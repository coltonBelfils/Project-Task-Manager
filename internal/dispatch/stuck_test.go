package dispatch_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/orchstore"
)

// Runs that used to wait for something that never came (PTM-833).

// brokenStore fails the store calls named in fail, once per entry.
type brokenStore struct {
	orchstore.Store
	fail map[string]int
}

func (b brokenStore) broken(call string) error {
	if b.fail[call] == 0 {
		return nil
	}
	b.fail[call]--
	return errors.New(call + " failed")
}

func (b brokenStore) Ask(ctx context.Context, project string, q dispatch.Question) (string, error) {
	if err := b.broken("ask"); err != nil {
		return "", err
	}
	return b.Store.Ask(ctx, project, q)
}

func (b brokenStore) UpdateRun(ctx context.Context, id int64, p model.DispatchRunPatch) (model.DispatchRun, error) {
	if p.ApprovalTaskKey != nil {
		if err := b.broken("link approval"); err != nil {
			return model.DispatchRun{}, err
		}
	}
	return b.Store.UpdateRun(ctx, id, p)
}

func (b brokenStore) CreateRun(ctx context.Context, in model.NewDispatchRun) (model.DispatchRun, error) {
	if err := b.broken("CreateRun"); err != nil {
		return model.DispatchRun{}, err
	}
	return b.Store.CreateRun(ctx, in)
}

func (b brokenStore) StartRun(ctx context.Context, in model.NewDispatchRun) (model.DispatchRun, error) {
	if err := b.broken("CreateRun"); err != nil {
		return model.DispatchRun{}, err
	}
	return b.Store.StartRun(ctx, in)
}

func (b brokenStore) Complete(ctx context.Context, project, task, agent, resolution string) error {
	if err := b.broken("complete"); err != nil {
		return err
	}
	return b.Store.Complete(ctx, project, task, agent, resolution)
}

func (b brokenStore) AwaitPR(ctx context.Context, project, task, agent string, pr dispatch.PullRequest, resolution string) error {
	if err := b.broken("await pr"); err != nil {
		return err
	}
	return b.Store.AwaitPR(ctx, project, task, agent, pr, resolution)
}

func (e *env) breakStore(calls ...string) {
	fail := map[string]int{}
	for _, c := range calls {
		fail[c]++
	}
	e.o.Store = brokenStore{orchstore.Store{S: e.st}, fail}
}

// parkedConsult escalates a worker run whose consult then waits for the user's approval.
func (e *env) parkedConsult() (model.Task, model.DispatchRun, model.DispatchRun) {
	e.t.Helper()
	tk := e.task("Hard", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(1)})
	e.finished(r, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "the tests fail and I cannot see why"})
	c := e.latest(tk.Key)
	if c.Role != model.RoleConsult || c.State != model.RunAwaitingApproval || c.ApprovalTaskKey == "" {
		e.t.Fatalf("consult: %+v", c)
	}
	e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(6)})
	return tk, r, c
}

func (e *env) movedOn(key string, failed model.DispatchRun) {
	e.t.Helper()
	n := e.latest(key)
	if n.Role != model.RoleWorker || n.ID == failed.ID || n.Move != model.MoveJump || n.State != model.RunRunning {
		e.t.Fatalf("after the consult: %+v\nworker: %+v\nuser tasks: %+v", n, e.run(failed.ID), e.userTasks())
	}
	if got := e.run(failed.ID); got.State != model.RunFailed {
		e.t.Fatalf("failed worker: %+v", got)
	}
}

func TestCancellingAParkedConsultMovesItsWorkerOn(t *testing.T) {
	e := newEnv(t)
	tk, r, c := e.parkedConsult()
	if got, err := e.o.Cancel(e.ctx, c.ID, "no"); err != nil || got.State != model.RunCancelled {
		t.Fatalf("cancel: %+v %v", got, err)
	}
	e.movedOn(tk.Key, r)
}

func TestRejectingAConsultMovesItsWorkerOn(t *testing.T) {
	e := newEnv(t)
	tk, r, c := e.parkedConsult()
	if err := e.o.Store.Withdraw(e.ctx, "DSP", tk.Key, c.ApprovalTaskKey, "no"); err != nil {
		t.Fatal(err)
	}
	e.tick()
	if got := e.run(c.ID); got.State != model.RunCancelled {
		t.Fatalf("consult: %+v", got)
	}
	e.movedOn(tk.Key, r)
}

func TestTickResumesAStuckEscalation(t *testing.T) {
	stuck := func(t *testing.T, state string) (*env, model.Task, model.DispatchRun) {
		t.Helper()
		e := newEnv(t)
		tk := e.task("Hard", model.DifficultyMedium)
		r := e.dispatch(tk.Key)
		if _, err := e.st.UpdateDispatchRun(e.ctx, r.ID, model.DispatchRunPatch{State: &state}); err != nil {
			t.Fatal(err)
		}
		e.tick() // just now: whoever moved it is still at it
		if n := e.latest(tk.Key); n.ID != r.ID {
			t.Fatalf("resumed at once: %+v", n)
		}
		e.now = time.Now().UTC().Add(dispatch.StuckAfter + time.Minute)
		e.tick()
		return e, tk, r
	}
	t.Run("no consult yet", func(t *testing.T) {
		e, tk, _ := stuck(t, model.RunEscalating)
		c := e.latest(tk.Key)
		if c.Role != model.RoleConsult || c.State != model.RunRunning {
			t.Fatalf("latest: %+v", c)
		}
		e.tick() // the consult is running now: nothing to do
		if n := e.latest(tk.Key); n.ID != c.ID {
			t.Fatalf("a second consult: %+v", n)
		}
	})
	t.Run("failing over", func(t *testing.T) {
		e, tk, r := stuck(t, model.RunFailingOver)
		if n := e.latest(tk.Key); n.ID == r.ID || n.Role != model.RoleWorker || n.State != model.RunRunning {
			t.Fatalf("latest: %+v", n)
		}
	})
	t.Run("consult ended", func(t *testing.T) {
		for _, state := range []string{model.RunCancelled, model.RunSucceeded} {
			e := newEnv(t)
			tk := e.task("Hard", model.DifficultyMedium)
			r := e.dispatch(tk.Key)
			e.finished(r, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "the tests fail and I cannot see why"})
			c := e.latest(tk.Key)
			if _, err := e.st.UpdateDispatchRun(e.ctx, c.ID, model.DispatchRunPatch{State: &state, Summary: ptr(`{"diagnosis":"x","plan":"y"}`)}); err != nil {
				t.Fatal(err)
			}
			e.now = time.Now().UTC().Add(dispatch.StuckAfter + time.Minute)
			e.tick()
			want := model.MoveJump
			if state == model.RunSucceeded {
				want = model.MovePlanRetry
			}
			if n := e.latest(tk.Key); n.Role != model.RoleWorker || n.Move != want || n.State != model.RunRunning {
				t.Fatalf("after a %s consult: %+v", state, n)
			}
		}
	})
}

func TestARunWhoseApprovalCannotBeAskedIsDropped(t *testing.T) {
	for _, call := range []string{"ask", "link approval"} {
		t.Run(call, func(t *testing.T) {
			e := newEnv(t)
			tk := e.task("Expensive", model.DifficultyMedium)
			e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(1)})
			e.breakStore(call)
			if _, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key}); err == nil || !strings.Contains(err.Error(), call) {
				t.Fatalf("dispatch: %v", err)
			}
			if r := e.latest(tk.Key); r.State != model.RunCancelled {
				t.Fatalf("run: %+v", r)
			}
			for _, u := range e.userTasks() {
				if u.Status != model.StatusCancelled {
					t.Fatalf("a decision for a dropped run stays open: %+v", u)
				}
			}
			if r := e.dispatch(tk.Key); r.State != model.RunAwaitingApproval {
				t.Fatalf("dispatched again: %+v", r)
			}
		})
	}
}

func TestLandedWorkWhoseTaskCannotCloseGoesToTheUser(t *testing.T) {
	for call, merged := range map[string]string{"complete": "merged", "await pr": "pr_opened"} {
		t.Run(call, func(t *testing.T) {
			e := newEnv(t)
			tk := e.task("Work", model.DifficultyMedium)
			e.link.merge = []string{merged}
			r := e.dispatch(tk.Key)
			e.breakStore(call)
			got, err := e.o.WorkerFinished(e.ctx, r.ID, model.WorkerReport{Summary: "done"})
			if err != nil || got.State != model.RunFailed {
				t.Fatalf("run: %+v %v", got, err)
			}
			asks := e.asks()
			if len(asks) != 1 || !strings.Contains(asks[0].Description, call+" failed") || !strings.Contains(asks[0].Description, "already") {
				t.Fatalf("asks: %+v", asks)
			}
		})
	}
}

func TestReconnectedRelaunchesARunOrphanedWhileLaunching(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Work", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	if _, err := e.st.UpdateDispatchRun(e.ctx, r.ID, model.DispatchRunPatch{State: ptr(model.RunOrphaned), ThreadID: ptr("")}); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Reconnected(e.ctx, r.Machine); err != nil {
		t.Fatal(err)
	}
	if n := e.latest(tk.Key); n.ID == r.ID || n.Move != model.MoveResume || n.State != model.RunRunning || n.Model != r.Model {
		t.Fatalf("relaunched: %+v", n)
	}
}
