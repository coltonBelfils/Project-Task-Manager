package store

import (
	"math"
	"testing"

	"ptm/internal/model"
)

func wantCost(t *testing.T, what string, got *float64, basis, wantBasis string, want float64) {
	t.Helper()
	if basis != wantBasis {
		t.Fatalf("%s: basis %q, want %q", what, basis, wantBasis)
	}
	if got == nil || math.Abs(*got-want) > 1e-9 {
		t.Fatalf("%s: cost %v, want %v", what, got, want)
	}
}

// Each token class has its own price; the seeded list prices are only estimates.
func TestPriceUsagePerTokenClass(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	const m = 1_000_000
	// claude-opus-5-5 seeds: input 4, output 20, cache write 5, cache read 0.2 per million.
	for i, c := range []struct {
		u    model.UsageDelta
		want float64
	}{
		{model.UsageDelta{InputTokens: m}, 4},
		{model.UsageDelta{OutputTokens: m}, 20},
		{model.UsageDelta{CacheWriteTokens: m}, 5},
		{model.UsageDelta{CachedTokens: m}, 0.2},
	} {
		c.u.Model = "claude-opus-5-5"
		c.u.Effort = []string{"low", "medium", "high", "max"}[i] // one report row each
		if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "heron", Usage: []model.UsageDelta{c.u}, Quiet: true}); err != nil {
			t.Fatal(err)
		}
		rep, err := s.EfficiencyReport(ctx, "RV", false)
		if err != nil {
			t.Fatal(err)
		}
		var found bool
		for _, r := range rep.Usage {
			if r.Effort == c.u.Effort {
				found = true
				wantCost(t, r.Effort, r.CostUSD, r.CostBasis, model.CostEstimate, c.want)
			}
		}
		if !found {
			t.Fatalf("no row for %s", c.u.Effort)
		}
	}
}

func TestPriceFreeUnpricedAndReported(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveModelPrice(ctx, model.ModelPrice{Provider: "groq", Model: "*"}); err != nil {
		t.Fatal(err)
	}
	charge := 0.42
	if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "heron", Quiet: true, Usage: []model.UsageDelta{
		{Provider: "groq", Model: "llama-9", InputTokens: 1000},
		{Provider: "claude", Model: "mystery-1", InputTokens: 1000},
		{Provider: "openai", Model: "claude-opus-5-5", InputTokens: 1000, CostUSD: &charge},
		{Provider: "openai", Model: "claude-opus-5-5", InputTokens: 1_000_000},
		// Dated and context-window variants price as their base model.
		{Provider: "claude", Model: "claude-haiku-5-5-20261001[1m]", OutputTokens: 1_000_000},
	}}); err != nil {
		t.Fatal(err)
	}
	rep, err := s.EfficiencyReport(ctx, "RV", false)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]model.UsageDelta{}
	for _, r := range rep.Usage {
		seen[r.Provider+"/"+r.Model+"/"+r.CostBasis] = r
	}
	if r, ok := seen["claude/mystery-1/"+model.CostUnpriced]; !ok || r.CostUSD != nil {
		t.Fatalf("unknown model must be unpriced without a cost: %+v", rep.Usage)
	}
	for key, want := range map[string]float64{
		"groq/llama-9/" + model.CostEstimate:                         0,
		"openai/claude-opus-5-5/" + model.CostReported:               0.42,
		"openai/claude-opus-5-5/" + model.CostEstimate:               4,
		"claude/claude-haiku-5-5-20261001[1m]/" + model.CostEstimate: 0.5,
	} {
		r, ok := seen[key]
		if !ok {
			t.Fatalf("no row %s in %+v", key, rep.Usage)
		}
		wantCost(t, key, r.CostUSD, r.CostBasis, r.CostBasis, want)
	}
}

// An attempt is priced from its own usage records, so a helper model keeps its own price.
func TestAttemptCost(t *testing.T) {
	s, ctx := setupProject(t)
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	task := add(t, s, ctx, CreateTaskInput{Title: "Claimed"})
	if _, err := s.StartTask(WithAgent(ctx, "heron"), "RV", task.Key, false, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	report := func(u ...model.UsageDelta) {
		t.Helper()
		if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "heron", Usage: u, Quiet: true}); err != nil {
			t.Fatal(err)
		}
	}
	attempt := func() model.TaskAttempt {
		t.Helper()
		a, err := s.ListTaskAttempts(ctx, "RV", task.Key)
		if err != nil || len(a) != 1 {
			t.Fatalf("attempts %+v %v", a, err)
		}
		return a[0]
	}
	if a := attempt(); a.CostUSD != nil || a.CostBasis != "" {
		t.Fatalf("no tokens, no cost: %+v", a)
	}
	report(model.UsageDelta{Model: "claude-opus-5-5", OutputTokens: 1_000_000},
		model.UsageDelta{Model: "claude-haiku-5-5", OutputTokens: 1_000_000})
	a := attempt()
	wantCost(t, "attempt", a.CostUSD, a.CostBasis, model.CostEstimate, 20.5)

	report(model.UsageDelta{Model: "mystery-1", OutputTokens: 1})
	if a := attempt(); a.CostUSD != nil || a.CostBasis != model.CostUnpriced {
		t.Fatalf("a partly unpriced attempt has no total: %+v", a)
	}
}

// Tokens recorded without usage records (ptm_done telemetry) are priced with the attempt's model.
func TestAttemptCostFromTelemetry(t *testing.T) {
	s, ctx := setupProject(t)
	task := add(t, s, ctx, CreateTaskInput{Title: "Manual"})
	in, out := int64(1_000_000), int64(1_000_000)
	a, err := s.RecordTaskTelemetry(ctx, "RV", task.Key, model.TelemetryInput{
		Provider: "claude", Model: "claude-sonnet-5-5", InputTokens: &in, OutputTokens: &out})
	if err != nil {
		t.Fatal(err)
	}
	wantCost(t, "telemetry", a.CostUSD, a.CostBasis, model.CostEstimate, 12)
}

// Refreshing a price is a per-user override that deleting restores to the default.
func TestSaveModelPriceOverridesDefault(t *testing.T) {
	s, ctx := setupProject(t)
	find := func(name string) model.ModelPrice {
		t.Helper()
		all, err := s.ListModelPrices(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var found []model.ModelPrice
		for _, p := range all {
			if p.Model == name {
				found = append(found, p)
			}
		}
		if len(found) != 1 {
			t.Fatalf("%s: %+v", name, found)
		}
		return found[0]
	}
	if p := find("claude-opus-5-5"); p.Source != "default" || p.Input != 4 {
		t.Fatalf("default %+v", p)
	}
	for _, input := range []float64{6, 7} {
		if _, err := s.SaveModelPrice(ctx, model.ModelPrice{Model: "claude-opus-5-5", Input: input}); err != nil {
			t.Fatal(err)
		}
		if p := find("claude-opus-5-5"); p.Source != "user" || p.Input != input {
			t.Fatalf("override %+v", p)
		}
	}
	if err := s.DeleteModelPrice(ctx, "", "claude-opus-5-5"); err != nil {
		t.Fatal(err)
	}
	if p := find("claude-opus-5-5"); p.Source != "default" || p.Input != 4 {
		t.Fatalf("restored %+v", p)
	}
	if err := s.DeleteModelPrice(ctx, "", "claude-opus-5-5"); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("a default cannot be deleted: %v", err)
	}
	if _, err := s.SaveModelPrice(ctx, model.ModelPrice{Model: "x", Output: -1}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("negative price: %v", err)
	}
	if _, err := s.SaveModelPrice(ctx, model.ModelPrice{Input: 1}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("missing model: %v", err)
	}
}
