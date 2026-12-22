package dispatch_test

import (
	"strings"
	"testing"

	"ptm/internal/model"
	"ptm/internal/store"
)

// A verification that fails after merging the parent branch is handled as one before it (PTM-840).

func (e *env) scopePolicy(tk model.Task, p model.FileScopePolicy) {
	e.t.Helper()
	if _, err := e.st.UpdateTask(e.ctx, "DSP", tk.Key, store.UpdateTaskInput{FileScopePolicy: &p}); err != nil {
		e.t.Fatal(err)
	}
}

func TestStrictScopeFailureAfterMergingEscalates(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Scoped", model.DifficultyMedium)
	e.scopePolicy(tk, model.FileScopeStrict)
	e.link.merge = []string{"scope"}
	r := e.dispatch(tk.Key)
	e.finished(r, model.WorkerReport{Summary: "done"})
	if got := e.run(r.ID); got.State != model.RunEscalating || len(e.link.delivered) != 0 || !strings.Contains(got.Summary, "secret/other.go") {
		t.Fatalf("run: %+v delivered=%q", got, e.link.delivered)
	}
}

// Under policy warn the files out of scope are named but reject nothing: the failed command counts.
func TestFailureAfterMergingWithAScopeWarningGoesBackToTheWorker(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Warned", model.DifficultyMedium)
	e.link.merge = []string{"verify_failed"}
	r := e.dispatch(tk.Key)
	during := ""
	e.link.hook = func(c model.LinkCommand) {
		if c.Kind == model.LinkCmdRunnerDeliver {
			during = e.run(r.ID).State
		}
	}
	if r = e.finished(r, model.WorkerReport{Summary: "done"}); r.State != model.RunRunning || r.VerifyAttempts != 1 || len(e.link.delivered) != 1 {
		t.Fatalf("run: %+v delivered=%q", r, e.link.delivered)
	}
	if during != model.RunVerifying {
		t.Fatalf("state during the delivery: %q", during)
	}
}
