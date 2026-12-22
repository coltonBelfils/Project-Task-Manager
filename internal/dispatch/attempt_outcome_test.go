package dispatch_test

import (
	"strings"
	"testing"
	"time"

	"ptm/internal/calibrate"
	"ptm/internal/dispatch"
	"ptm/internal/model"
)

// runAttempt is the task attempt recorded for a dispatch run.
func (e *env) runAttempt(task string, runID int64) model.TaskAttempt {
	e.t.Helper()
	atts, err := e.st.ListTaskAttempts(e.ctx, "DSP", task)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, a := range atts {
		if a.DispatchRunID != nil && *a.DispatchRunID == runID {
			return a
		}
	}
	e.t.Fatalf("no attempt for run %d: %+v", runID, atts)
	return model.TaskAttempt{}
}

// PTM-440: a run that fails verify and escalates counts as a failure for its band.
func TestVerifyFailureThatEscalatesRecordsAnEscalatedAttempt(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Hard bit", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	consult := e.exhaust(first)
	retry := e.finished(consult, model.WorkerReport{Summary: advice(dispatch.Advice{Diagnosis: "wrong API", Plan: "1. use the new API", Band: 6})})
	if retry.Move != model.MovePlanRetry {
		t.Fatalf("plan retry: %+v", retry)
	}
	a := e.runAttempt(tk.Key, first.ID)
	if a.Outcome != model.AttemptEscalated || !a.Escalated || a.EndedAt == "" ||
		!strings.Contains(a.EscalationReason, dispatch.TriggerVerify) {
		t.Fatalf("failed run's attempt: %+v", a)
	}
	if _, failed, counted := calibrate.AttemptOutcome(a); !failed || !counted {
		t.Fatalf("AttemptOutcome(%+v) = failed %v counted %v", a, failed, counted)
	}
	// The plan retry fails as well, and the jump after it: giving up also records escalated.
	jump := e.exhaust(retry)
	last := e.exhaust(jump)
	if last.State != model.RunFailed {
		t.Fatalf("after the last move: %+v", last)
	}
	for _, r := range []model.DispatchRun{retry, jump} {
		if a := e.runAttempt(tk.Key, r.ID); a.Outcome != model.AttemptEscalated || !a.Escalated || a.EscalationReason == "" {
			t.Fatalf("run %d (%s) attempt: %+v", r.ID, r.Move, a)
		}
	}
}

// A rate-limit failover says nothing about the model: its attempt stays released.
func TestRateLimitFailoverRecordsAReleasedAttempt(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Quota", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	if next := e.rateLimited(first, time.Hour); next.Move != model.MoveFailover {
		t.Fatalf("failover: %+v", next)
	}
	a := e.runAttempt(tk.Key, first.ID)
	if a.Outcome != model.AttemptReleased || a.Escalated {
		t.Fatalf("rate-limited run's attempt: %+v", a)
	}
	if _, _, counted := calibrate.AttemptOutcome(a); counted {
		t.Fatalf("a failover must not count: %+v", a)
	}
}
