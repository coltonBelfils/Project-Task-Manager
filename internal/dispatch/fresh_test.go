package dispatch_test

import (
	"strings"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

// A task the user dispatches or retries starts afresh: what earlier attempts used up, broke or
// were advised does not count against it (PTM-841).

func (e *env) retry(r model.DispatchRun) model.DispatchRun {
	e.t.Helper()
	next, err := e.o.Retry(e.ctx, r.ID, dispatch.Target{})
	if err != nil || next.State != model.RunRunning || next.ID == r.ID {
		e.t.Fatalf("retry of run %d: %+v %v", r.ID, next, err)
	}
	return next
}

func TestRetryGetsItsOwnEscalationMovesAndAdvice(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Hard", model.DifficultyMedium)
	old := advice(dispatch.Advice{Diagnosis: "stale diagnosis", Plan: "1. stale plan", Band: 8})
	first := e.finished(e.exhaust(e.dispatch(tk.Key)), model.WorkerReport{Summary: old}) // the plan retry
	last := e.exhaust(e.exhaust(first))
	if last.State != model.RunFailed || len(e.asks()) != 1 {
		t.Fatalf("the first attempt did not give up: %+v", last)
	}

	r, err := e.o.Retry(e.ctx, last.ID, dispatch.Target{Band: 4})
	if err != nil {
		t.Fatal(err)
	}
	consult := e.exhaust(r)
	if consult.Role != model.RoleConsult {
		t.Fatalf("consult: %+v", consult)
	}
	// It fails without advice, so the move goes one band up, not to the old advice's band.
	jump := e.finished(consult, model.WorkerReport{Outcome: model.OutcomeEscalate, Reason: "cannot read the code"})
	if jump.Move != model.MoveJump || jump.Band != 5 || jump.State != model.RunRunning {
		t.Fatalf("move after the retry: %+v", jump)
	}
	if p := e.link.launched[len(e.link.launched)-1].Prompt; strings.Contains(p, "stale") {
		t.Fatalf("the prompt has the old advice: %s", p)
	}
}

func TestRetryGetsItsOwnFailovers(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{MaxFailovers: ptr(1)})
	tk := e.task("Quota", model.DifficultyMedium)
	last := e.rateLimited(e.rateLimited(e.dispatch(tk.Key), time.Hour), time.Hour)
	if last.State != model.RunFailed {
		t.Fatalf("the first attempt did not give up: %+v", last)
	}
	e.now = e.now.Add(2 * time.Hour)
	r := e.retry(last)
	if next := e.rateLimited(r, time.Hour); next.Move != model.MoveFailover || next.State != model.RunRunning {
		t.Fatalf("first failover of the retry: %+v", next)
	}
}

func TestRetryMayFailOverToAModelThatBrokeBefore(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Provider trouble", model.DifficultyMedium)
	broken := e.dispatch(tk.Key)
	next, err := e.o.ProviderFailed(e.ctx, broken.ID, "API error 500")
	if err != nil || next.ID == broken.ID || next.Provider == broken.Provider && next.Model == broken.Model {
		t.Fatalf("lateral move: %+v %v", next, err)
	}
	if _, err := e.o.Cancel(e.ctx, next.ID, ""); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(24 * time.Hour) // the first model's pool has cooled down
	r := e.retry(next)                // on the second model; the first is the best other one again
	if got, err := e.o.ProviderFailed(e.ctx, r.ID, "API error 500"); err != nil || got.Model != broken.Model || got.Provider != broken.Provider {
		t.Fatalf("failover of the retry: %+v %v", got, err)
	}
}

func TestRetryMayConsultAModelThatBrokeBefore(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Hard", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	broken := e.exhaust(r)
	if _, err := e.o.ProviderFailed(e.ctx, broken.ID, "API error 500"); err != nil {
		t.Fatal(err)
	}
	second := e.latest(tk.Key)
	if second.Role != model.RoleConsult || second.Provider == broken.Provider && second.Model == broken.Model {
		t.Fatalf("second consult: %+v", second)
	}
	e.cancel(r)
	e.now = e.now.Add(24 * time.Hour) // the broken model's pool has cooled down
	if c := e.exhaust(e.retry(r)); c.Role != model.RoleConsult || c.Provider != broken.Provider || c.Model != broken.Model {
		t.Fatalf("consult of the retry: %+v", c)
	}
}

// A relaunch that cannot start leaves nothing working on the task, so the user gets it.
func TestLostWorkerThatCannotBeRelaunchedGoesToTheUser(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Lost", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	e.link.inspect[r.ThreadID] = "missing"
	e.breakStore("CreateRun")
	if err := e.o.Reconnected(e.ctx, "mac"); err != nil {
		t.Fatal(err)
	}
	if got := e.run(r.ID); got.State != model.RunFailed || got.GiveUpTaskKey == "" || len(e.asks()) != 1 {
		t.Fatalf("run: %+v asks=%+v", got, e.asks())
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusTodo || got.ClaimedBy != "" {
		t.Fatalf("task: %s %q", got.Status, got.ClaimedBy)
	}
}
