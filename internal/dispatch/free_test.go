package dispatch

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"ptm/internal/link/runner"
	"ptm/internal/model"
)

// freeProf is a free-tier profile as the store seeds it: tier 0, priority 5, cost 0, no effort,
// with a quota envelope.
func freeProf(id int64, band int, provider, slug string, q model.QuotaEnvelope) model.ModelProfile {
	caps, _ := json.Marshal(map[string]any{"quota": q})
	tier := model.ExpenseFree
	return model.ModelProfile{ID: id, Band: band, Provider: provider, ModelSlug: slug, Priority: 5, ExpenseTier: &tier,
		Locality: "cloud", Capabilities: caps, Enabled: true, Source: "default"}
}

func compat(providers ...string) runner.Capabilities {
	var offers []runner.ProviderOffering
	for _, p := range providers {
		offers = append(offers, offer(p))
	}
	return adapter(runner.AdapterOpenAICompat, offers...)
}

func TestFreePresetRanksFirstAndNeedsTheMachinesKey(t *testing.T) {
	in := baseInput(readyTask(model.DifficultyEasy)) // band 2
	in.Profiles = append(in.Profiles, freeProf(20, 2, "groq", "openai/gpt-oss-20b", model.QuotaEnvelope{TPM: 8000}))
	in.Machines = []model.MachineCapabilities{machine("mac", 4, append(t3All(), compat("groq"))...)}
	p := Select(in)
	if p.Deferred || !slices.Equal(profileIDs(p), []int64{20, 2, 3}) {
		t.Fatalf("free first: %v %+v", profileIDs(p), p)
	}
	if c := p.Candidates[0]; c.Adapter != runner.AdapterOpenAICompat || c.NeedsApproval || p.NeedsApproval {
		t.Fatalf("free candidate runs on openai_compat without approval: %+v", c)
	}

	// No key for groq on this machine (the adapter does not offer it): the free profile is hidden.
	for _, caps := range [][]runner.Capabilities{t3All(), append(t3All(), compat("nvidia"))} {
		in.Machines = []model.MachineCapabilities{machine("mac", 4, caps...)}
		if p := Select(in); !slices.Equal(profileIDs(p), []int64{2, 3}) {
			t.Fatalf("provider without a key offered: %v", profileIDs(p))
		}
	}
}

func TestTPMPreflightSkipsWithoutCooling(t *testing.T) {
	in := baseInput(readyTask(model.DifficultyEasy))
	in.Profiles = []model.ModelProfile{
		freeProf(20, 2, "groq", "openai/gpt-oss-20b", model.QuotaEnvelope{TPM: 8000}),
		freeProf(21, 2, "nvidia", "z-ai/glm-5.3-flash", model.QuotaEnvelope{RPM: 40}),
		prof(2, 2, "claude", "claude-haiku-5-5", "high", 10, 0.75),
	}
	in.Machines = []model.MachineCapabilities{machine("mac", 4, append(t3All(), compat("groq", "nvidia"))...)}

	in.PacketTokens = 1500 // 1500 + 2048 reserved fits 8K
	if p := Select(in); !slices.Equal(profileIDs(p), []int64{20, 21, 2}) {
		t.Fatalf("small packet: %v", profileIDs(p))
	}
	in.PacketTokens = 7000
	p := Select(in)
	if !slices.Equal(profileIDs(p), []int64{21, 2}) || !strings.Contains(strings.Join(p.Reasons, "; "), "openai/gpt-oss-20b skipped") {
		t.Fatalf("large packet must skip groq: %v %v", profileIDs(p), p.Reasons)
	}
	// A larger max_tokens option reserves more output.
	in.PacketTokens = 1500
	in.Profiles[0].Options = json.RawMessage(`{"max_tokens":7000}`)
	if p := Select(in); slices.Contains(profileIDs(p), 20) {
		t.Fatalf("max_tokens reserve ignored: %v", profileIDs(p))
	}
	// When the only profile is too small the band has no candidates; it is not cooling.
	in.Profiles = in.Profiles[:1]
	if p := Select(in); !p.Deferred || p.DeferCode != DeferNoProfiles || p.ResumeAt != "" {
		t.Fatalf("only an overflowing profile: %+v", p)
	}
}

func TestQuotaPoolScopesCooldowns(t *testing.T) {
	if got := model.QuotaPool("groq", "openai/gpt-oss-20b"); got != "groq:openai/gpt-oss-20b" {
		t.Fatalf("per-model pool = %q", got)
	}
	if got := model.QuotaPool("nvidia", "z-ai/glm-5.3-flash"); got != "nvidia" {
		t.Fatalf("per-org pool = %q", got)
	}
	in := baseInput(readyTask(model.DifficultyEasy))
	in.Profiles = []model.ModelProfile{
		freeProf(20, 2, "groq", "openai/gpt-oss-20b", model.QuotaEnvelope{}),
		freeProf(21, 2, "groq", "openai/gpt-oss-120b", model.QuotaEnvelope{}),
		freeProf(22, 2, "nvidia", "z-ai/glm-5.3-flash", model.QuotaEnvelope{}),
		freeProf(23, 2, "nvidia", "nvidia/nemotron-3.5-lightning-30b-a3b", model.QuotaEnvelope{}),
	}
	in.Machines = []model.MachineCapabilities{machine("mac", 4, compat("groq", "nvidia"))}
	cool := func(pool string) model.ProviderHealth {
		return model.ProviderHealth{Provider: pool, Scope: model.ProviderScopeGlobal, State: model.ProviderRateLimited,
			CooldownUntil: routeNow.Add(time.Hour).Format(time.RFC3339Nano)}
	}
	// A per-model cooldown leaves Groq's other model; a per-org one takes both NVIDIA models.
	in.Health = []model.ProviderHealth{cool(model.QuotaPool("groq", "openai/gpt-oss-20b")), cool(model.QuotaPool("nvidia", "z-ai/glm-5.3-flash"))}
	if p := Select(in); !slices.Equal(profileIDs(p), []int64{21}) {
		t.Fatalf("after cooling groq:20b and nvidia: %v", profileIDs(p))
	}
}

func TestQuotaEnvelopeNextReset(t *testing.T) {
	for _, c := range []struct {
		reset, now, want string
	}{
		{model.QuotaResetUTC, "2026-12-10T12:00:00Z", "2026-12-11T00:00:00Z"},
		{"", "2026-12-10T23:59:59Z", "2026-12-11T00:00:00Z"},
		{model.QuotaResetPacific, "2026-12-10T12:00:00Z", "2026-12-11T08:00:00Z"}, // 04:00 PST
		{model.QuotaResetPacific, "2026-12-11T07:30:00Z", "2026-12-11T08:00:00Z"}, // 23:30 PST
		{model.QuotaResetPacific, "2026-07-01T06:59:00Z", "2026-07-01T07:00:00Z"}, // PDT
	} {
		now, _ := time.Parse(time.RFC3339, c.now)
		if got := (model.QuotaEnvelope{Reset: c.reset}).NextReset(now).Format(time.RFC3339); got != c.want {
			t.Errorf("reset %q at %s: %s, want %s", c.reset, c.now, got, c.want)
		}
	}
	if _, ok := model.QuotaOf(json.RawMessage(`{}`)); ok {
		t.Fatal("empty capabilities have no envelope")
	}
	if q, ok := model.QuotaOf(json.RawMessage(`{"quota":{"tpm":8000,"reset":"UTC","cooldown_scope":"per_model"}}`)); !ok || q.TPM != 8000 || q.CooldownScope != model.CooldownPerModel {
		t.Fatalf("envelope = %+v %v", q, ok)
	}
}
