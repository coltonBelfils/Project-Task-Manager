package store

import (
	"math"
	"slices"
	"testing"

	"ptm/internal/model"
)

// The cost report groups attempts by provider/model/effort, splits charged from estimated
// cost, counts unpriced attempts, and carries the model's current expense tier.
func TestCostReport(t *testing.T) {
	s, ctx := setupProject(t)
	if err := s.EnsureDefaultModelProfiles(ctx); err != nil {
		t.Fatal(err)
	}
	runAttempts(t, s, ctx, 2, sonnet, "medium", 1_000_000) // $10 each at list price
	runAttempts(t, s, ctx, 1, "mystery-1", "", 1000)       // no price

	// A charged attempt: usage reported with the provider's charge while the task is claimed.
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	tk := add(t, s, ctx, CreateTaskInput{Title: "Charged"})
	if _, err := s.StartTask(WithAgent(ctx, "heron"), "RV", tk.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	charge := 0.25
	if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "heron", Quiet: true, Usage: []model.UsageDelta{
		{Provider: "claude", Model: haiku, Effort: "low", InputTokens: 500, CostUSD: &charge}}}); err != nil {
		t.Fatal(err)
	}

	rep, err := s.CostReport(ctx, "RV", false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Note == "" || rep.TierChanges == nil {
		t.Fatalf("report needs a note and a (possibly empty) tier history: %+v", rep)
	}
	byModel := map[string]model.CostRow{}
	for _, r := range rep.Rows {
		byModel[r.Model] = r
	}
	near := func(what string, got *float64, want float64) {
		t.Helper()
		if got == nil || math.Abs(*got-want) > 1e-9 {
			t.Fatalf("%s = %v, want %v", what, got, want)
		}
	}
	so := byModel[sonnet]
	if so.Effort != "medium" || so.Attempts != 2 || so.Done != 2 || so.OutputTokens != 2_000_000 || so.ReportedUSD != nil {
		t.Fatalf("sonnet row %+v", so)
	}
	near("sonnet estimate", so.EstimatedUSD, 20)
	near("sonnet per done", so.CostPerDone, 10)
	_, tier := profileTier(t, s, ctx, "claude", sonnet, "medium")
	if so.ExpenseTier == nil || tier == nil || *so.ExpenseTier != *tier {
		t.Fatalf("sonnet tier %v, profile %v", so.ExpenseTier, tier)
	}
	if rep.Rows[0].Model != sonnet {
		t.Fatalf("rows are sorted by cost, most first: %+v", rep.Rows)
	}

	my := byModel["mystery-1"]
	if my.Unpriced != 1 || my.EstimatedUSD != nil || my.CostPerDone != nil || my.ExpenseTier != nil {
		t.Fatalf("unpriced row %+v", my)
	}
	hk := byModel[haiku]
	if hk.Attempts != 1 || hk.Done != 0 || hk.CostPerDone != nil || hk.InputTokens != 500 {
		t.Fatalf("charged row %+v", hk)
	}
	near("haiku charged", hk.ReportedUSD, 0.25)

	if rep.Attempts != 4 || rep.Done != 3 || rep.Unpriced != 1 {
		t.Fatalf("totals %+v", rep.CostRowStats)
	}
	near("total estimate", rep.EstimatedUSD, 20)
	near("total reported", rep.ReportedUSD, 0.25)
	near("total per done", rep.CostPerDone, 20.25/3)

	all, err := s.CostReport(ctx, "", true)
	if err != nil || all.Attempts != 4 {
		t.Fatalf("all projects: %+v %v", all.CostRowStats, err)
	}
}

// The report names each model without a price with its tokens, whether they came with a task's
// telemetry, from an agent on a task or from one holding none (PTM-904).
func TestCostReportListsUnpricedModels(t *testing.T) {
	s, ctx := setupProject(t)
	runAttempts(t, s, ctx, 2, "mystery-1", "", 1000)
	runAttempts(t, s, ctx, 1, sonnet, "medium", 1000)
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	report := func(u model.UsageDelta) {
		t.Helper()
		if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "heron", Quiet: true, Usage: []model.UsageDelta{u}}); err != nil {
			t.Fatal(err)
		}
	}
	report(model.UsageDelta{Provider: "antigravity", Model: "mystery-2", InputTokens: 5, CachedTokens: 7000}) // no task
	charge := 0.1
	report(model.UsageDelta{Provider: "paid", Model: "mystery-3", InputTokens: 5, CostUSD: &charge}) // its cost is known
	tk := add(t, s, ctx, CreateTaskInput{Title: "Claimed"})
	if _, err := s.StartTask(WithAgent(ctx, "heron"), "RV", tk.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	report(model.UsageDelta{Provider: "antigravity", Model: "mystery-2", InputTokens: 6, CacheWriteTokens: 1})
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "OTH", Name: "Other"}); err != nil {
		t.Fatal(err)
	}

	want := []model.UnpricedModel{ // most tokens first
		{Provider: "antigravity", Model: "mystery-2", InputTokens: 11, CachedTokens: 7000, CacheWriteTokens: 1},
		{Provider: "claude", Model: "mystery-1", OutputTokens: 2000},
	}
	for _, c := range []struct {
		project string
		all     bool
		want    []model.UnpricedModel
	}{{"RV", false, want}, {"", true, want}, {"OTH", false, nil}} {
		rep, err := s.CostReport(ctx, c.project, c.all)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(rep.UnpricedModels, c.want) {
			t.Errorf("%q all=%v: %+v, want %+v", c.project, c.all, rep.UnpricedModels, c.want)
		}
	}
}
