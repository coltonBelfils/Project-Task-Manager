package dispatch_test

import (
	"strings"
	"testing"

	"ptm/internal/dispatch"
	"ptm/internal/model"
)

// A T3 consult ends its turn without ptm_finish (PTM-423): the advice JSON at the end of its
// final message, carried in the turn-end report, still reaches consultFinished.
func TestConsultTurnEndCarriesItsAdvice(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Hard bit", model.DifficultyMedium)
	first := e.dispatch(tk.Key)
	consult := e.exhaust(first)
	if consult.Role != model.RoleConsult {
		t.Fatalf("consult: %+v", consult)
	}
	rep := dispatch.TurnEndReport(advice(dispatch.Advice{Diagnosis: "wrong API", Plan: "1. use the new API", Band: 6}))
	retry := e.finished(consult, rep)
	if retry.Move != model.MovePlanRetry || retry.Band != first.Band {
		t.Fatalf("plan retry: %+v", retry)
	}
	if prompt := e.link.launched[len(e.link.launched)-1].Prompt; !strings.Contains(prompt, "use the new API") || !strings.Contains(prompt, "wrong API") {
		t.Fatalf("plan retry prompt lost the advice: %s", prompt)
	}
}

func TestTurnEndReportWithoutAMessage(t *testing.T) {
	rep := dispatch.TurnEndReport("  ")
	if rep.Outcome != dispatch.OutcomeDone || strings.Contains(rep.Summary, "final message") || !strings.Contains(rep.Summary, "without ptm_finish") {
		t.Fatalf("report: %+v", rep)
	}
	if _, ok := dispatch.ParseAdvice(rep.Summary); ok {
		t.Fatal("advice from the fixed note")
	}
}
