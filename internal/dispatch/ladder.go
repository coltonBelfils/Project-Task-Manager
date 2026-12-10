package dispatch

import (
	"sort"
	"strings"

	"ptm/internal/model"
)

// unknownHeadroom ranks a quota pool with no usage report between a full and an empty one.
const unknownHeadroom = 0.5

// Headroom is the fraction of each quota pool (model.QuotaPool) still available, 0..1.
// Pools without a report count as unknownHeadroom.
type Headroom map[string]float64

func (h Headroom) of(pool string) float64 {
	if v, ok := h[pool]; ok {
		return v
	}
	return unknownHeadroom
}

// BandCandidates returns the enabled profiles in band, in the order the router should try
// them (PTM-319). Candidates in a band are equal choices across providers: they are ordered
// by priority, then by quota headroom (more first), then cost_weight, so Claude and Gemini
// trade off as their limits drain. available reports whether a quota pool is usable now
// (provider_health cooldowns); nil means all are. profiles must be in ListModelProfiles
// order, where a project's profile comes before the global one for the same
// provider/model/effort; that global duplicate is dropped.
func BandCandidates(profiles []model.ModelProfile, band int, available func(pool string) bool, headroom Headroom) []model.ModelProfile {
	type key struct{ provider, model, effort string }
	seen := map[key]bool{}
	var out []model.ModelProfile
	for _, p := range profiles {
		k := key{p.Provider, p.ModelSlug, p.Effort}
		if seen[k] {
			continue
		}
		seen[k] = true // a disabled project override still hides the global profile
		if p.Band != band || !p.Enabled {
			continue
		}
		if available != nil && !available(model.QuotaPool(p.Provider, p.ModelSlug)) {
			continue
		}
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		ha, hb := headroom.of(model.QuotaPool(a.Provider, a.ModelSlug)), headroom.of(model.QuotaPool(b.Provider, b.ModelSlug))
		if ha != hb {
			return ha > hb
		}
		return a.CostWeight < b.CostWeight
	})
	return out
}

// NeedsApproval reports whether a run of a model at this expense tier needs the user's
// approval under settings. An unknown (nil) tier asks, unless the line is set to never.
func NeedsApproval(settings model.DispatchSettings, tier *int) bool {
	line := settings.ApproveFromExpense
	if line == 0 {
		line = model.DefaultApproveFromExpense
	}
	return line <= model.ExpenseMax && (tier == nil || *tier >= line)
}

// TrainingAllowed reports whether a profile with this trains_on_data flag may run a project's
// tasks: only if the project opted in with allow_training_free_tiers (PTM-306).
func TrainingAllowed(settings model.DispatchSettings, trainsOnData bool) bool {
	return !trainsOnData || settings.AllowTrainingFreeTiers
}

// Model companies, as ModelCompany reports them.
const (
	CompanyAnthropic = "anthropic"
	CompanyGoogle    = "google"
	CompanyOpenAI    = "openai"
)

// ModelCompany returns who made a model, from its slug: anthropic, google, openai, or the
// slug's first dash-separated word for others (mistral, llama, ...). It ignores the provider
// and quota pool on purpose: Antigravity also serves Claude models, and a lateral move away
// from a failing Claude model must not land on Claude-through-Antigravity (PTM-318).
func ModelCompany(slug string) string {
	s := strings.ToLower(strings.TrimSpace(slug))
	if i := strings.LastIndexByte(s, '/'); i >= 0 { // openrouter-style "vendor/model"
		if vendor := s[:i]; vendor != "" && !strings.Contains(vendor, "/") {
			switch vendor {
			case "anthropic", "google", "openai":
				return vendor
			}
		}
		s = s[i+1:]
	}
	switch {
	case s == "":
		return ""
	case strings.HasPrefix(s, "claude"):
		return CompanyAnthropic
	case strings.HasPrefix(s, "gemini"), strings.HasPrefix(s, "gemma"):
		return CompanyGoogle
	case strings.HasPrefix(s, "gpt"), strings.HasPrefix(s, "codex"), len(s) > 1 && s[0] == 'o' && s[1] >= '0' && s[1] <= '9':
		return CompanyOpenAI
	}
	if i := strings.IndexAny(s, "-_.:"); i > 0 {
		return s[:i]
	}
	return s
}

// CompanyExclusions excludes every profile whose model a company made, so a lateral move or a
// consult routes to another company's model (PTM-318).
func CompanyExclusions(profiles []model.ModelProfile, company string) []Exclusion {
	if company == "" {
		return nil
	}
	seen := map[[2]string]bool{}
	var out []Exclusion
	for _, p := range profiles {
		k := [2]string{p.Provider, p.ModelSlug}
		if seen[k] || ModelCompany(p.ModelSlug) != company {
			continue
		}
		seen[k] = true
		out = append(out, Exclusion{Provider: p.Provider, Model: p.ModelSlug})
	}
	return out
}

// LateralBands lists the bands a lateral move may use, nearest first: the band itself, then
// one below and one above.
func LateralBands(band int) []int {
	out := []int{band}
	for _, b := range []int{band - 1, band + 1} {
		if model.ValidBand(b, false) {
			out = append(out, b)
		}
	}
	return out
}
