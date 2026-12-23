package store

import (
	"testing"

	"ptm/internal/model"
)

func TestReportAgentUsagePerModelAndEffort(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	report := func(usage ...model.UsageDelta) {
		t.Helper()
		if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "heron", Usage: usage, Quiet: true}); err != nil {
			t.Fatal(err)
		}
	}
	main := model.UsageDelta{Model: "claude-sonnet-5-5", Effort: "medium", InputTokens: 2, OutputTokens: 300, CachedTokens: 4000, CacheWriteTokens: 500, Requests: 1}
	helper := model.UsageDelta{Model: "claude-haiku-5-5", Effort: "low", InputTokens: 1, OutputTokens: 10, Requests: 1}

	report(main) // no claimed task: still counted
	task := add(t, s, ctx, CreateTaskInput{Title: "Claimed"})
	if _, err := s.StartTask(WithAgent(ctx, "heron"), "RV", task.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	report(main, helper)
	report(main, helper)

	attempts, err := s.ListProjectAttempts(ctx, "RV", false, 0)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("attempts %+v %v", attempts, err)
	}
	a := attempts[0]
	if a.Model != main.Model || a.Effort != "medium" || a.OutputTokens != 620 || a.CachedTokens != 8000 || a.CacheWriteTokens != 1000 || a.InputTokens != 6 {
		t.Fatalf("attempt %+v", a)
	}
	rep, err := s.EfficiencyReport(ctx, "RV", false)
	if err != nil || len(rep.Usage) != 2 {
		t.Fatalf("usage %+v %v", rep.Usage, err)
	}
	got := rep.Usage[1]
	if got.Model != main.Model || got.OutputTokens != 900 || got.Requests != 3 {
		t.Fatalf("sonnet total %+v", got)
	}
	if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "heron", Usage: []model.UsageDelta{{OutputTokens: -1}}}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("negative usage: %v", err)
	}
}

// PTM-963: ptm-link repeats a report whose reply it never got.
func TestReportAgentCountsARepeatedReportOnce(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	task := add(t, s, ctx, CreateTaskInput{Title: "Claimed"})
	if _, err := s.StartTask(WithAgent(ctx, "heron"), "RV", task.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	usage := model.TeamEvent{ID: "a", Agent: "heron", Quiet: true, Usage: []model.UsageDelta{{Model: "claude-sonnet-5-5", OutputTokens: 100, Requests: 1}}}
	telemetry := model.TeamEvent{ID: "b", Agent: "heron", Quiet: true, Telemetry: &model.TelemetryDelta{OutputTokens: 7, DurationMs: 7}}
	next := usage
	next.ID = "c"
	for _, ev := range []model.TeamEvent{usage, usage, telemetry, telemetry, next} {
		if _, err := s.ReportAgent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	attempts, err := s.ListProjectAttempts(ctx, "RV", false, 0)
	if err != nil || len(attempts) != 1 || attempts[0].OutputTokens != 200 || attempts[0].DurationMs != 7 {
		t.Fatalf("attempts %+v %v, want the 200 measured output tokens and 7 ms", attempts, err)
	}
	rep, err := s.EfficiencyReport(ctx, "RV", false)
	if err != nil || len(rep.Usage) != 1 || rep.Usage[0].OutputTokens != 200 || rep.Usage[0].Requests != 2 {
		t.Fatalf("usage %+v %v, want 200 output tokens in 2 requests", rep.Usage, err)
	}
}
