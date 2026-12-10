package dispatch

import (
	"testing"

	"ptm/internal/model"
)

func TestModelCompany(t *testing.T) {
	for slug, want := range map[string]string{
		"claude-opus-5-5":              CompanyAnthropic,
		"claude-sonnet-5-5":            CompanyAnthropic,
		"gemini-4-neon":                CompanyGoogle,
		"gemini-pro-orchestrator-neon": CompanyGoogle,
		"gemma-4-31B-it":               CompanyGoogle,
		"gpt-6.1-sol":                  CompanyOpenAI,
		"o4-mini":                      CompanyOpenAI,
		"openai/gpt-oss-120b":          CompanyOpenAI,
		"mistral-large-latest":         "mistral",
		"glm-4.5-flash":                "glm",
		"":                             "",
	} {
		if got := ModelCompany(slug); got != want {
			t.Errorf("ModelCompany(%q) = %q, want %q", slug, got, want)
		}
	}
}

func TestLateralAwayFromClaudeSkipsClaudeThroughAntigravity(t *testing.T) {
	profiles := []model.ModelProfile{
		{Band: 6, Provider: "claude", ModelSlug: "claude-opus-5-5", Effort: "medium", Enabled: true},
		{Band: 6, Provider: "antigravity", ModelSlug: "claude-opus-5-5", Effort: "medium", Enabled: true},
		{Band: 6, Provider: "antigravity", ModelSlug: "gemini-4-neon", Effort: "medium", Enabled: true},
	}
	ex := CompanyExclusions(profiles, ModelCompany("claude-opus-5-5"))
	in := RouteInput{Profiles: profiles, Exclude: ex}
	left := in.excluded(BandCandidates(profiles, 6, nil, nil))
	if len(left) != 1 || left[0].ModelSlug != "gemini-4-neon" {
		t.Fatalf("lateral candidates: %+v", left)
	}
	if got := LateralBands(6); len(got) != 3 || got[0] != 6 || got[1] != 5 || got[2] != 7 {
		t.Fatalf("LateralBands(6) = %v", got)
	}
	if got := LateralBands(9); len(got) != 2 || got[1] != 8 {
		t.Fatalf("LateralBands(9) = %v", got)
	}
}
