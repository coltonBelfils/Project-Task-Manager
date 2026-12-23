package store

import (
	"math"
	"slices"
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

// The shipped prices cover every paid model of the ladder and the models agents report today,
// and what a provider gives away costs nothing (PTM-904).
func TestDefaultPricesCoverCurrentModels(t *testing.T) {
	s, ctx := setupProject(t)
	var book priceBook
	if err := s.withReadTx(ctx, func(tx *Tx) (err error) { book, err = priceBookTx(ctx, tx); return err }); err != nil {
		t.Fatal(err)
	}
	for _, p := range DefaultModelProfiles {
		if _, ok := book.find(p.Provider, p.ModelSlug); !ok {
			t.Errorf("no price for the ladder's %s/%s", p.Provider, p.ModelSlug)
		}
	}
	const m = 1_000_000
	for _, c := range []struct {
		provider, name string
		want           float64 // a million of each token class
	}{
		{"claude", "claude-opus-5-6", 4 + 20 + 5 + 0.2},
		{"claude", "claude-sonnet-5-6[1m]", 2 + 10 + 2.5 + 0.1},
		{"gemini", "gemini-3.5-flash-lite", 0.30 + 2.50 + 0.30 + 0.03},
		{"groq", "openai/gpt-oss-20b", 0.17 + 0.36 + 0.17 + 0.09},
		{"gemini", "gemini-3.5-flash", 1.5 + 9 + 1.5 + 0.15},
		{"zai", "glm-5.3-flash", 0.15 + 0.50 + 0.15 + 0.03},
		{"openrouter", "openrouter/free", 0},
		{"openrouter", "meta/llama-9:free", 0},
	} {
		got, basis := book.estimate(c.provider, c.name, m, m, m, m)
		wantCost(t, c.provider+"/"+c.name, got, basis, model.CostEstimate, c.want)
	}
	// Only OpenRouter marks its free variants so, and another provider's price is not guessed.
	for _, c := range [][2]string{{"ollamacloud", "x:free"}, {"nvidia", "z-ai/glm-5.3-flash"}} {
		if got, basis := book.estimate(c[0], c[1], m, 0, 0, 0); got != nil || basis != model.CostUnpriced {
			t.Errorf("%s/%s should have no price: %v %s", c[0], c[1], got, basis)
		}
	}
}

// SpendOn says what the day's spend leaves out: usage with no price, unless the model is free.
func TestSpendOnListsUnpricedUsage(t *testing.T) {
	s, ctx := setupProject(t)
	if err := s.EnsureDefaultModelProfiles(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JoinTeam(ctx, model.JoinRequest{Project: "RV", Name: "heron", Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	charge := 0.42
	if _, err := s.ReportAgent(ctx, model.TeamEvent{Agent: "heron", Quiet: true, Usage: []model.UsageDelta{
		{Provider: "claude", Model: "claude-opus-5-5", OutputTokens: 1_000_000},
		{Provider: "claude", Model: "mystery-1", InputTokens: 1, OutputTokens: 2, CachedTokens: 3, CacheWriteTokens: 4},
		{Provider: "claude", Model: "mystery-1", InputTokens: 100, CostUSD: &charge},
		{Provider: "nvidia", Model: "z-ai/glm-5.3-flash", InputTokens: 1000},
		// Free on Groq's free tier, although it has a list price.
		{Provider: "groq", Model: "openai/gpt-oss-20b", InputTokens: 1_000_000},
		// Unless the provider charged for it after all.
		{Provider: "groq", Model: "openai/gpt-oss-20b", InputTokens: 1, CostUSD: &charge},
		// Seeded free but disabled: OpenAI gives it away only to users who share data.
		{Provider: "openai", Model: "gpt-6-luna", InputTokens: 1_000_000},
	}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.SpendOn(ctx, nowUTC()[:10])
	if err != nil {
		t.Fatal(err)
	}
	if want := 20 + 2*0.42 + 0.1; math.Abs(got.USD-want) > 1e-9 {
		t.Errorf("spent %v, want %v", got.USD, want)
	}
	if want := []model.UnpricedModel{{Provider: "claude", Model: "mystery-1", InputTokens: 1, OutputTokens: 2, CachedTokens: 3, CacheWriteTokens: 4}}; !slices.Equal(got.Unpriced, want) {
		t.Errorf("unpriced %+v, want %+v", got.Unpriced, want)
	}
}
