package dispatch

import (
	"encoding/json"
	"strings"
	"testing"

	"ptm/internal/model"
)

func withQuota(p model.ModelProfile, q model.QuotaEnvelope) model.ModelProfile {
	p.Capabilities, _ = json.Marshal(map[string]any{"quota": q})
	return p
}

// PTM-469: headroom comes from today's usage against the profiles' daily limits.
func TestComputeHeadroom(t *testing.T) {
	perModel := model.QuotaEnvelope{RPD: 100, CooldownScope: model.CooldownPerModel}
	// groq is a per-model provider: each model is its own pool. busy costs less, so it would
	// win on cost if headroom did not separate them.
	idle := withQuota(prof(1, 1, "groq", "idle-model", "", 5, 1), perModel)
	busy := withQuota(prof(2, 1, "groq", "busy-model", "", 5, 0), perModel)
	open := prof(3, 1, "claude", "claude-haiku-5-5", "low", 5, 2) // no quota envelope
	usage := []model.UsageDelta{
		{Provider: "groq", Model: "idle-model", Requests: 10},
		{Provider: "groq", Model: "busy-model", Requests: 95},
		{Provider: "claude", Model: "claude-haiku-5-5", Requests: 500},
	}
	h := ComputeHeadroom([]model.ModelProfile{idle, busy, open}, usage)
	near := func(got, want float64) bool { return got > want-1e-9 && got < want+1e-9 }
	if !near(h.of("groq:idle-model"), 0.9) || !near(h.of("groq:busy-model"), 0.05) {
		t.Fatalf("headroom = %v", h)
	}
	if _, ok := h["claude"]; ok || h.of("claude") != unknownHeadroom {
		t.Fatalf("a pool without a quota must stay unknown: %v", h)
	}
	if got := ids(BandCandidates([]model.ModelProfile{busy, idle, open}, 1, nil, h)); !eq(got, []int64{1, 3, 2}) {
		t.Fatalf("order = %v, want the 10%%-used pool first and the 95%%-used pool last", got)
	}
	// Without usage reports the order is as before: equal headroom, then cost.
	if got := ids(BandCandidates([]model.ModelProfile{busy, idle, open}, 1, nil, nil)); !eq(got, []int64{2, 1, 3}) {
		t.Fatalf("order without headroom = %v", got)
	}

	// A per-org pool sums its models' usage; the tightest limit (here tpd) wins, and a spent
	// limit clamps to 0.
	org := model.QuotaEnvelope{RPD: 20, TPD: 1000, CooldownScope: model.CooldownPerOrg}
	a := withQuota(prof(4, 2, "sambanova", "m-a", "", 5, 0), org)
	b := withQuota(prof(5, 2, "sambanova", "m-b", "", 5, 0), org)
	h = ComputeHeadroom([]model.ModelProfile{a, b}, []model.UsageDelta{
		{Provider: "sambanova", Model: "m-a", Requests: 2, InputTokens: 300, OutputTokens: 100},
		{Provider: "SambaNova", Model: "m-b", Requests: 2, InputTokens: 300},
	})
	if !near(h.of("sambanova"), 0.3) {
		t.Fatalf("per-org headroom = %v, want 0.3 (700 of 1000 tokens)", h)
	}
	h = ComputeHeadroom([]model.ModelProfile{a}, []model.UsageDelta{{Provider: "sambanova", Model: "m-a", Requests: 40}})
	if h.of("sambanova") != 0 {
		t.Fatalf("spent pool = %v, want 0", h)
	}
	// A disabled profile or one with only per-minute limits sets nothing.
	off := withQuota(prof(6, 1, "groq", "off", "", 5, 0), perModel)
	off.Enabled = false
	rpmOnly := withQuota(prof(7, 1, "nvidia", "n", "", 5, 0), model.QuotaEnvelope{RPM: 40})
	if h := ComputeHeadroom([]model.ModelProfile{off, rpmOnly}, usage); len(h) != 0 {
		t.Fatalf("headroom = %v, want none", h)
	}
}

// PTM-469: exploration is refused when today's usage leaves the lower band's best pool under
// ExploreMinHeadroom, and allowed when it does not.
func TestExploreUsesComputedHeadroom(t *testing.T) {
	for _, tc := range []struct {
		used     int64
		explores bool
	}{{80, false}, {10, true}} {
		in := exploreInput(t, model.DifficultyHard, true)
		for i, p := range in.Profiles {
			if p.Band == 4 {
				in.Profiles[i] = withQuota(p, model.QuotaEnvelope{RPD: 100, CooldownScope: model.CooldownPerOrg})
			}
		}
		var usage []model.UsageDelta
		for _, p := range in.Profiles {
			if p.Band == 4 {
				usage = append(usage, model.UsageDelta{Provider: p.Provider, Model: p.ModelSlug, Requests: tc.used})
			}
		}
		in.Headroom = ComputeHeadroom(in.Profiles, usage)
		p := Select(in)
		if tc.explores {
			if p.Band != 4 || p.ExploredFrom != 5 {
				t.Fatalf("used %d: plan = %+v, want exploring band 4", tc.used, p)
			}
			continue
		}
		if p.Band != 5 || p.ExploredFrom != 0 || !strings.Contains(strings.Join(p.Reasons, "|"), "quota headroom") {
			t.Fatalf("used %d: plan = %+v, want band 5 with a quota headroom reason", tc.used, p)
		}
	}
}

// A project's own profile hides the global one, limits included, even when it is disabled (PTM-842).
func TestHeadroomIgnoresOverriddenProfiles(t *testing.T) {
	limit := model.QuotaEnvelope{RPD: 100, CooldownScope: model.CooldownPerModel}
	own := prof(1, 1, "groq", "m", "low", 5, 1)
	own.Enabled = false
	global := withQuota(prof(2, 1, "groq", "m", "low", 5, 1), limit)
	usage := []model.UsageDelta{{Provider: "groq", Model: "m", Requests: 90}}
	if h := ComputeHeadroom([]model.ModelProfile{own, global}, usage); len(h) != 0 {
		t.Fatalf("headroom = %v, want none", h)
	}
	other := withQuota(prof(3, 1, "groq", "m", "high", 5, 1), limit)
	if h := ComputeHeadroom([]model.ModelProfile{own, global, other}, usage); len(h) != 1 {
		t.Fatalf("headroom = %v, want that of the other effort", h)
	}
}
