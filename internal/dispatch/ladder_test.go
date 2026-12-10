package dispatch

import (
	"testing"

	"ptm/internal/model"
)

func prof(id int64, band int, provider, slug, effort string, priority int, cost float64) model.ModelProfile {
	return model.ModelProfile{ID: id, Band: band, Provider: provider, ModelSlug: slug, Effort: effort,
		Priority: priority, CostWeight: cost, Enabled: true}
}

func ids(ps []model.ModelProfile) []int64 {
	out := make([]int64, len(ps))
	for i, p := range ps {
		out[i] = p.ID
	}
	return out
}

func eq(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestBandCandidatesTreatProvidersAsEquals(t *testing.T) {
	profiles := []model.ModelProfile{
		prof(1, 5, "claude", "claude-sonnet-5-5", "high", 10, 15),
		prof(2, 5, "antigravity", "claude-sonnet-5-5", "high", 10, 15),
		prof(3, 5, "antigravity", "gemini-4-neon", "low", 10, 7.5),
		prof(4, 6, "claude", "claude-opus-5-5", "medium", 10, 20),
	}
	// No usage reports: equal headroom, so the cheaper candidate leads; other bands excluded.
	if got := ids(BandCandidates(profiles, 5, nil, nil)); !eq(got, []int64{3, 1, 2}) {
		t.Fatalf("unknown headroom: %v", got)
	}
	// Gemini quota nearly gone: Claude candidates move ahead of it.
	h := Headroom{"antigravity:gemini": 0.03, "claude": 0.8, "antigravity:partner": 0.9}
	if got := ids(BandCandidates(profiles, 5, nil, h)); !eq(got, []int64{2, 1, 3}) {
		t.Fatalf("by headroom: %v", got)
	}
	// A pool in cooldown is skipped; Antigravity's partner pool is separate from Gemini's.
	avail := func(pool string) bool { return pool != "antigravity:gemini" }
	if got := ids(BandCandidates(profiles, 5, avail, nil)); !eq(got, []int64{1, 2}) {
		t.Fatalf("cooldown: %v", got)
	}
	// Priority still wins over headroom when the user sets one.
	profiles[0].Priority = 1
	if got := ids(BandCandidates(profiles, 5, nil, h)); got[0] != 1 {
		t.Fatalf("priority: %v", got)
	}
}

func TestBandCandidatesProjectOverrideHidesGlobal(t *testing.T) {
	override := prof(9, 3, "claude", "claude-sonnet-5-5", "low", 10, 5)
	override.ProjectKey, override.Enabled = "PTM", false
	profiles := []model.ModelProfile{override, prof(1, 3, "claude", "claude-sonnet-5-5", "low", 10, 5), prof(2, 3, "antigravity", "gemini-4-hydrogen", "medium", 10, 7.5)}
	if got := ids(BandCandidates(profiles, 3, nil, nil)); !eq(got, []int64{2}) {
		t.Fatalf("disabled override should hide the global profile: %v", got)
	}
}

func TestQuotaPoolsAndApproval(t *testing.T) {
	for _, c := range []struct{ provider, slug, want string }{
		{"claude", "claude-opus-5-5", "claude"},
		{"antigravity", "claude-opus-5-5", "antigravity:partner"},
		{"antigravity", "gemini-4-neon", "antigravity:gemini"},
		{"codex", "gpt-6-luna", "codex"},
	} {
		if got := model.QuotaPool(c.provider, c.slug); got != c.want {
			t.Errorf("%s/%s = %s, want %s", c.provider, c.slug, got, c.want)
		}
	}
	s := model.DefaultDispatchSettings("PTM")
	tier := func(n int) *int { return &n }
	if NeedsApproval(s, tier(0)) || NeedsApproval(s, tier(4)) || !NeedsApproval(s, tier(5)) || !NeedsApproval(s, nil) {
		t.Fatal("default approval line should be expense tier 5, and an unknown tier asks")
	}
	s.ApproveFromExpense = 6
	if NeedsApproval(s, tier(5)) || NeedsApproval(s, nil) {
		t.Fatal("approve_from_expense 6 never asks")
	}
}
