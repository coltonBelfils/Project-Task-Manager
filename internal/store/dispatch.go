package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ptm/internal/model"
	"ptm/internal/risk"
)

// Active dispatch persistence (PTM-292, spec §5.3). Every query filters by tx.userID.

func validationErr(msg string) error {
	return model.NewAppError(model.ErrCodeValidation, msg, "")
}

func notFoundErr(msg string) error {
	return model.NewAppError(model.ErrCodeNotFound, msg, "")
}

// jsonObject normalizes raw JSON that must be an object; empty means {}.
func jsonObject(name string, raw json.RawMessage) (string, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return "{}", nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return "", validationErr(name + " must be a JSON object")
	}
	b, _ := json.Marshal(m)
	return string(b), nil
}

// jsonArray normalizes raw JSON that must be an array; empty means [].
func jsonArray(name string, raw json.RawMessage) (string, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return "[]", nil
	}
	var a []any
	if err := json.Unmarshal(raw, &a); err != nil || a == nil {
		return "", validationErr(name + " must be a JSON array")
	}
	b, _ := json.Marshal(a)
	return string(b), nil
}

func validRisk(r string) bool {
	return r == model.RiskR0 || r == model.RiskR1 || r == model.RiskR2 || r == model.RiskR3
}

func cleanName(s string, max int) string {
	return clipRunes(strings.TrimSpace(s), max)
}

// ---------------------------------------------------------------------------------------------
// dispatch_settings

// GetDispatchSettings returns a project's dispatch settings, or the defaults if none are stored.
func (s *Store) GetDispatchSettings(ctx context.Context, projectKey string) (model.DispatchSettings, error) {
	var out model.DispatchSettings
	err := s.withReadTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, projectKey)
		if err != nil {
			return err
		}
		out, err = getDispatchSettingsTx(ctx, tx, p)
		return err
	})
	return out, err
}

func getDispatchSettingsTx(ctx context.Context, tx *Tx, p model.Project) (model.DispatchSettings, error) {
	ds := model.DefaultDispatchSettings(p.Key)
	var paused, allowTraining int
	var policy string
	err := tx.QueryRowContext(ctx, `SELECT mode, preferred_adapter, dispatch_paused, max_parallel_runs, soft_parallel_runs,
		max_verify_retries, max_escalations, max_failovers, autonomy_policy_json, daily_budget_usd, approve_from_expense, consult_band, review_band_offset, allow_training_free_tiers, start_band_target, explore_rate, explore_daily_cap, updated_at
		FROM dispatch_settings WHERE project_id = ? AND owner_id = ?`, p.ID, tx.userID).Scan(
		&ds.Mode, &ds.PreferredAdapter, &paused, &ds.MaxParallelRuns, &ds.SoftParallelRuns,
		&ds.MaxVerifyRetries, &ds.MaxEscalations, &ds.MaxFailovers, &policy, &ds.DailyBudgetUSD, &ds.ApproveFromExpense, &ds.ConsultBand, &ds.ReviewBandOffset, &allowTraining, &ds.StartBandTarget, &ds.ExploreRate, &ds.ExploreDailyCap, &ds.UpdatedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ds, err
	}
	// Learned starting bands (PTM-320) apply with or without a settings row.
	learned, lerr := startBandsTx(ctx, tx, p.ID)
	if lerr != nil {
		return ds, lerr
	}
	if len(learned) > 0 {
		ds.StartBands = learned
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ds, nil
	}
	ds.DispatchPaused = paused != 0
	ds.AllowTrainingFreeTiers = allowTraining != 0
	ds.AutonomyPolicy = json.RawMessage(policy)
	ds.Default = false
	return ds, nil
}

// ListAutoDispatchProjects returns the keys of the live projects whose dispatch mode is auto
// and not paused.
func (s *Store) ListAutoDispatchProjects(ctx context.Context) ([]string, error) {
	var out []string
	err := s.withReadTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT p.key FROM dispatch_settings d JOIN projects p ON p.id = d.project_id
			WHERE d.owner_id = ? AND p.owner_id = d.owner_id AND p.archived = 0 AND d.mode = ? AND d.dispatch_paused = 0
			ORDER BY p.key`, tx.userID, model.DispatchAuto)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			out = append(out, key)
		}
		return rows.Err()
	})
	return out, err
}

// UpdateDispatchSettings applies patch to a project's settings (creating the row from
// defaults) and returns the result. Callers must restrict this to the user (actorGuard):
// agents must not raise their own autonomy.
func (s *Store) UpdateDispatchSettings(ctx context.Context, projectKey string, patch model.DispatchSettingsPatch) (model.DispatchSettings, error) {
	var out model.DispatchSettings
	err := s.withTx(ctx, func(tx *Tx) error {
		p, err := resolveWritableProjectTx(ctx, tx, projectKey)
		if err != nil {
			return err
		}
		ds, err := getDispatchSettingsTx(ctx, tx, p)
		if err != nil {
			return err
		}
		if patch.Mode != nil {
			switch *patch.Mode {
			case model.DispatchManual, model.DispatchSupervised, model.DispatchAuto:
				ds.Mode = *patch.Mode
			default:
				return validationErr("mode must be manual, supervised or auto")
			}
		}
		if patch.PreferredAdapter != nil {
			a := cleanName(*patch.PreferredAdapter, 32)
			if a == "" {
				return validationErr("preferred_adapter cannot be empty")
			}
			ds.PreferredAdapter = a
		}
		if patch.DispatchPaused != nil {
			ds.DispatchPaused = *patch.DispatchPaused
		}
		if patch.AllowTrainingFreeTiers != nil {
			ds.AllowTrainingFreeTiers = *patch.AllowTrainingFreeTiers
		}
		for _, f := range []struct {
			name string
			in   *int
			dst  *int
			min  int
			max  int
		}{
			{"max_parallel_runs", patch.MaxParallelRuns, &ds.MaxParallelRuns, 1, 100},
			{"soft_parallel_runs", patch.SoftParallelRuns, &ds.SoftParallelRuns, 1, 100},
			{"max_verify_retries", patch.MaxVerifyRetries, &ds.MaxVerifyRetries, 0, 100},
			{"max_escalations", patch.MaxEscalations, &ds.MaxEscalations, 0, 100},
			{"max_failovers", patch.MaxFailovers, &ds.MaxFailovers, 0, 100},
			{"approve_from_expense", patch.ApproveFromExpense, &ds.ApproveFromExpense, 1, model.ExpenseMax + 1},
			{"consult_band", patch.ConsultBand, &ds.ConsultBand, model.BandMin, model.BandMax},
			{"review_band_offset", patch.ReviewBandOffset, &ds.ReviewBandOffset, 0, model.MaxReviewBandOffset},
			{"explore_daily_cap", patch.ExploreDailyCap, &ds.ExploreDailyCap, 0, 100},
		} {
			if f.in != nil {
				if *f.in < f.min || *f.in > f.max {
					return validationErr(fmt.Sprintf("%s must be between %d and %d", f.name, f.min, f.max))
				}
				*f.dst = *f.in
			}
		}
		if ds.SoftParallelRuns > ds.MaxParallelRuns {
			return validationErr("soft_parallel_runs cannot exceed max_parallel_runs")
		}
		if patch.AutonomyPolicy != nil {
			if err := validateAutonomyPolicy(*patch.AutonomyPolicy); err != nil {
				return err
			}
			ds.AutonomyPolicy = *patch.AutonomyPolicy
		}
		if patch.StartBandTarget != nil {
			if t := *patch.StartBandTarget; !(t > 0 && t <= 1) {
				return validationErr("start_band_target must be above 0 and at most 1")
			}
			ds.StartBandTarget = *patch.StartBandTarget
		}
		if patch.ExploreRate != nil {
			if r := *patch.ExploreRate; !(r >= 0 && r <= model.MaxExploreRate) {
				return validationErr(fmt.Sprintf("explore_rate must be between 0 and %g", model.MaxExploreRate))
			}
			ds.ExploreRate = *patch.ExploreRate
		}
		if patch.DailyBudgetUSD != nil {
			if *patch.DailyBudgetUSD < 0 {
				return validationErr("daily_budget_usd cannot be negative")
			}
			ds.DailyBudgetUSD = *patch.DailyBudgetUSD
		}
		if err := saveDispatchSettingsTx(ctx, tx, p, ds); err != nil {
			return err
		}
		out, err = getDispatchSettingsTx(ctx, tx, p)
		return err
	})
	return out, err
}

// saveDispatchSettingsTx upserts a project's settings row.
func saveDispatchSettingsTx(ctx context.Context, tx *Tx, p model.Project, ds model.DispatchSettings) error {
	policy, err := jsonObject("autonomy_policy", ds.AutonomyPolicy)
	if err != nil {
		return err
	}
	now := nowUTC()
	_, err = tx.ExecContext(ctx, `INSERT INTO dispatch_settings(project_id, owner_id, mode, preferred_adapter, dispatch_paused,
			max_parallel_runs, soft_parallel_runs, max_verify_retries, max_escalations, max_failovers,
			autonomy_policy_json, daily_budget_usd, approve_from_expense, consult_band, review_band_offset, allow_training_free_tiers, start_band_target, explore_rate, explore_daily_cap, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(project_id) DO UPDATE SET mode=excluded.mode, preferred_adapter=excluded.preferred_adapter,
			dispatch_paused=excluded.dispatch_paused, max_parallel_runs=excluded.max_parallel_runs,
			soft_parallel_runs=excluded.soft_parallel_runs, max_verify_retries=excluded.max_verify_retries,
			max_escalations=excluded.max_escalations, max_failovers=excluded.max_failovers,
			autonomy_policy_json=excluded.autonomy_policy_json, daily_budget_usd=excluded.daily_budget_usd,
			approve_from_expense=excluded.approve_from_expense, consult_band=excluded.consult_band, review_band_offset=excluded.review_band_offset,
			allow_training_free_tiers=excluded.allow_training_free_tiers, start_band_target=excluded.start_band_target,
			explore_rate=excluded.explore_rate, explore_daily_cap=excluded.explore_daily_cap, updated_at=excluded.updated_at WHERE dispatch_settings.owner_id = excluded.owner_id`,
		p.ID, tx.userID, ds.Mode, ds.PreferredAdapter, boolInt(ds.DispatchPaused), ds.MaxParallelRuns, ds.SoftParallelRuns,
		ds.MaxVerifyRetries, ds.MaxEscalations, ds.MaxFailovers, policy, ds.DailyBudgetUSD, ds.ApproveFromExpense, ds.ConsultBand, ds.ReviewBandOffset, boolInt(ds.AllowTrainingFreeTiers), ds.StartBandTarget, ds.ExploreRate, ds.ExploreDailyCap, now)
	return err
}

// validateAutonomyPolicy checks the shape of autonomy_policy_json: action class -> R0..R3.
// The safety floor itself is enforced by internal/dispatch when the policy is applied.
func validateAutonomyPolicy(raw json.RawMessage) error {
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return validationErr(`autonomy_policy must be a JSON object of action class to risk level, e.g. {"merge": "R2"}`)
	}
	for k, v := range m {
		if strings.TrimSpace(k) == "" || !validRisk(v) {
			return validationErr(fmt.Sprintf("autonomy_policy[%q] = %q: levels are R0, R1, R2, R3", k, v))
		}
	}
	return nil
}

// ---------------------------------------------------------------------------------------------
// model_profiles

// DefaultModelProfiles is the seeded capability ladder approved in PTM-319: every model the
// user has, at every effort level it offers, placed in a band. Claude and Gemini candidates in
// a band share one priority so neither is preferred; the router picks by quota headroom, then
// cost_weight. Sonnet and Opus are also seeded through Antigravity, whose partner-model quota
// is separate from Claude Code's. cost_weight is the list output price per million tokens
// scaled by effort (low 0.5, medium 1, high 1.5, xhigh 2.5): a relative quota-burn estimate,
// not a bill. The expense tiers, which decide approval, are the spec §5.4 "Expense ladder".
// They are data, not routing logic: the user edits, disables or adds profiles
// without recompiling ptm, and PTM-320 recalibrates bands from observed outcomes.
var DefaultModelProfiles = defaultLadder()

// DefaultFreeProfiles are the free-tier API models (PTM-308) run by ptm-link's OpenAI-compatible
// adapter. They are expense tier 0 (never need approval), cost_weight 0 and priority 5, so they
// rank before the paid profiles (priority 10) of their band; they sit in bands 1-3 only. A
// machine offers one only when its key is set (OpenAICompatRunner.Capabilities), so a profile
// needs no enabled switch for that. Each carries its quota envelope in capabilities_json
// ("quota": rpm, rpd, tpm, tpd, reset, cooldown_scope; 0 = unknown) and its provider's data
// terms from model.ProviderPresets. Slugs are the ones verified on 2026-12-10 (PTM-303, notes 24,
// 31, 32); they churn, and the user edits them like any profile.
//
// Left out on purpose: retired or no-longer-free endpoints (GitHub Models, Qwen Code OAuth,
// Hugging Face router, Together AI, Ollama Cloud), finite trial credits (Cerebras, Scaleway,
// Fireworks, Hyperbolic, Nebius), Pollinations (not OpenAI-compatible) and OpenCode Zen, whose
// free models rotate and are discovered at runtime rather than seeded by slug (PTM-311). OVHcloud
// is left out by the user's decision (PTM-394): anonymously it allows only 1 request per model
// per IP per calendar year, and a key is billed per token.
// OpenAI is seeded disabled: its free tokens need the data-sharing program, which an API key
// alone does not prove, and it trains on traffic (allow_training_free_tiers gates it).
var DefaultFreeProfiles = freeLadder()

// DeniedFreeEndpoints are base URLs that look free but are retired or charge (comment on
// PTM-308, from PTM-305). A free profile must never point at one.
var DeniedFreeEndpoints = []string{
	"models.github.ai", "router.huggingface.co", "api.together.xyz", "ollama.com/api", "portal.qwen.ai",
}

func freeLadder() []model.ModelProfile {
	type slot struct {
		band            int
		provider, model string
		q               model.QuotaEnvelope
		disabled        bool
	}
	utc, pt := model.QuotaResetUTC, model.QuotaResetPacific
	org, per := model.CooldownPerOrg, model.CooldownPerModel
	gemini := func(rpm, rpd int) model.QuotaEnvelope {
		return model.QuotaEnvelope{RPM: rpm, RPD: rpd, TPM: 250000, Reset: pt, CooldownScope: org}
	}
	nvidia := model.QuotaEnvelope{RPM: 40, Reset: utc, CooldownScope: org}
	samba := model.QuotaEnvelope{RPM: 20, RPD: 20, TPD: 200000, Reset: utc, CooldownScope: org}
	zai := model.QuotaEnvelope{Reset: utc, CooldownScope: per}
	slots := []slot{
		// Band 1: small models, about Haiku at low effort.
		// Groq: 10 RPM and 100 RPD per model from 2026-12-14 (was 30/1000; PTM-431), token caps
		// unchanged. Limits are per organization and independent per model, hence per_model.
		{1, "groq", "openai/gpt-oss-20b", model.QuotaEnvelope{RPM: 10, RPD: 100, TPM: 8000, TPD: 200000, Reset: utc, CooldownScope: per}, false},
		{1, "nvidia", "nvidia/nemotron-3.5-lightning-30b-a3b", nvidia, false},
		{1, "zai", "glm-4.5-flash", zai, false},
		// OpenRouter's free router picks a varying :free model. rpd is 50, or 1000 once the
		// account holds $10 of credit (PTM-311): edit the profile's capabilities to raise it.
		{1, "openrouter", "openrouter/free", model.QuotaEnvelope{RPM: 20, RPD: 50, Reset: utc, CooldownScope: org}, false},
		// Band 2: mid-size free models.
		{2, "gemini", "gemini-3.5-flash-lite", gemini(15, 1000), false},
		{2, "nvidia", "z-ai/glm-5.3-flash", nvidia, false},
		{2, "zai", "glm-4.7-flash", zai, false},
		{2, "sambanova", "gemma-4-31B-it", samba, false},
		// Band 3: the strongest free models, about Sonnet at low effort.
		{3, "gemini", "gemini-3.5-flash", gemini(10, 250), false},
		{3, "nvidia", "mistralai/mistral-large-4-1t-a52b", nvidia, false},
		{3, "sambanova", "gpt-oss-120b", samba, false},
		{3, "openai", "gpt-6-luna", model.QuotaEnvelope{TPD: 10000000, Reset: utc, CooldownScope: org}, true},
	}
	free := model.ExpenseFree
	out := make([]model.ModelProfile, 0, len(slots))
	for _, s := range slots {
		caps, _ := json.Marshal(map[string]any{"quota": s.q})
		pre := model.ProviderPresets[s.provider]
		out = append(out, model.ModelProfile{ExpenseTier: &free, Band: s.band, Provider: s.provider, ModelSlug: s.model,
			Locality: "cloud", Priority: 5, CostWeight: 0, Capabilities: caps, Enabled: !s.disabled,
			TrainsOnData: pre.TrainsOnData, NonCommercialOnly: pre.NonCommercialOnly, ZeroDataRetention: pre.ZeroDataRetention})
	}
	return out
}

// seedProfiles is every default profile: the paid ladder, then the free tier.
func seedProfiles() []model.ModelProfile {
	return append(append([]model.ModelProfile(nil), DefaultModelProfiles...), DefaultFreeProfiles...)
}

func defaultLadder() []model.ModelProfile {
	const (
		haiku    = "claude-haiku-5-5"
		sonnet   = "claude-sonnet-5-5"
		opus     = "claude-opus-5-5"
		hydrogen = "gemini-4-hydrogen"
		neon     = "gemini-4-neon"
		carbon   = "gemini-4-carbon"
	)
	outPrice := map[string]float64{haiku: 0.5, sonnet: 10, opus: 20, hydrogen: 7.5, neon: 15, carbon: 20}
	effortScale := map[string]float64{model.EffortLow: 0.5, model.EffortMedium: 1, model.EffortHigh: 1.5, model.EffortXHigh: 2.5}
	type slot struct {
		band            int
		provider, model string
		effort          string
	}
	L, M, H, X := model.EffortLow, model.EffortMedium, model.EffortHigh, model.EffortXHigh
	const cl, ag = "claude", "antigravity"
	// Expense tier by model and effort (low, medium, high, xhigh).
	expense := map[string][4]int{
		haiku: {1, 1, 1, 1}, hydrogen: {2, 2, 3, 4}, sonnet: {2, 3, 3, 4},
		neon: {2, 3, 4, 5}, opus: {3, 4, 5, 5}, carbon: {3, 4, 5, 5},
	}
	effortIndex := map[string]int{L: 0, M: 1, H: 2, X: 3}
	slots := []slot{
		{1, cl, haiku, L}, {1, cl, haiku, M},
		{2, cl, haiku, H}, {2, cl, haiku, X}, {2, ag, hydrogen, L},
		{3, cl, sonnet, L}, {3, ag, sonnet, L}, {3, ag, hydrogen, M},
		{4, cl, sonnet, M}, {4, ag, sonnet, M}, {4, ag, hydrogen, H},
		{5, cl, sonnet, H}, {5, ag, sonnet, H}, {5, cl, opus, L}, {5, ag, opus, L}, {5, ag, hydrogen, X}, {5, ag, neon, L},
		{6, cl, sonnet, X}, {6, cl, opus, M}, {6, ag, opus, M}, {6, ag, neon, M},
		{7, cl, opus, H}, {7, ag, opus, H}, {7, ag, neon, H},
		{8, cl, opus, X}, {8, ag, neon, X}, {8, ag, carbon, L}, {8, ag, carbon, M},
		{9, ag, carbon, H},
	}
	out := make([]model.ModelProfile, 0, len(slots))
	for _, s := range slots {
		tier := expense[s.model][effortIndex[s.effort]]
		out = append(out, model.ModelProfile{ExpenseTier: &tier, Band: s.band, Provider: s.provider, ModelSlug: s.model, Effort: s.effort,
			Priority: 10, CostWeight: outPrice[s.model] * effortScale[s.effort], Locality: "cloud", Enabled: true})
	}
	return out
}

const modelProfileCols = `mp.id, COALESCE(p.key, ''), mp.band, mp.provider, mp.model_slug, mp.effort, mp.options_json, mp.locality,
	mp.priority, mp.cost_weight, mp.capabilities_json, mp.machine_filter, mp.enabled, mp.source, mp.created_at, mp.updated_at,
	mp.expense_tier, mp.trains_on_data, mp.non_commercial_only, mp.zero_data_retention`

func scanModelProfile(r rowScanner) (model.ModelProfile, error) {
	var m model.ModelProfile
	var opts, caps string
	var enabled, trains, nonCommercial, zdr int
	err := r.Scan(&m.ID, &m.ProjectKey, &m.Band, &m.Provider, &m.ModelSlug, &m.Effort, &opts, &m.Locality,
		&m.Priority, &m.CostWeight, &caps, &m.MachineFilter, &enabled, &m.Source, &m.CreatedAt, &m.UpdatedAt, &m.ExpenseTier,
		&trains, &nonCommercial, &zdr)
	m.Options, m.Capabilities, m.Enabled = json.RawMessage(opts), json.RawMessage(caps), enabled != 0
	m.TrainsOnData, m.NonCommercialOnly, m.ZeroDataRetention = trains != 0, nonCommercial != 0, zdr != 0
	return m, err
}

// ModelProfileFilter narrows ListModelProfiles.
type ModelProfileFilter struct {
	ProjectKey  string // "" = global profiles only; otherwise the project's plus global ones
	Band        int    // 0 = all bands
	EnabledOnly bool
}

// ListModelProfiles returns profiles in ladder order (band, then project overrides, priority
// and cost). It first brings the defaults to the current ladder (syncModelLadderTx). Only that
// writes: with the user at the current ladder, this is a read.
func (s *Store) ListModelProfiles(ctx context.Context, f ModelProfileFilter) ([]model.ModelProfile, error) {
	behind := false
	if err := s.withReadTx(ctx, func(tx *Tx) (err error) {
		behind, err = ladderBehindTx(ctx, tx, currentLadderVersion())
		return err
	}); err != nil {
		return nil, err
	}
	if behind {
		if err := s.EnsureDefaultModelProfiles(ctx); err != nil {
			return nil, err
		}
	}
	var out []model.ModelProfile
	err := s.withReadTx(ctx, func(tx *Tx) error {
		q := `SELECT ` + modelProfileCols + ` FROM model_profiles mp LEFT JOIN projects p ON p.id = mp.project_id
			WHERE mp.owner_id = ?`
		args := []any{tx.userID}
		if f.ProjectKey != "" {
			p, err := resolveProjectTx(ctx, tx, f.ProjectKey)
			if err != nil {
				return err
			}
			q += ` AND (mp.project_id IS NULL OR mp.project_id = ?)`
			args = append(args, p.ID)
		} else {
			q += ` AND mp.project_id IS NULL`
		}
		if f.Band != 0 {
			if !model.ValidBand(f.Band, false) {
				return validationErr("band must be between 1 and 9")
			}
			q += ` AND mp.band = ?`
			args = append(args, f.Band)
		}
		if f.EnabledOnly {
			q += ` AND mp.enabled = 1`
		}
		q += ` ORDER BY mp.band, mp.project_id IS NULL, mp.priority, mp.cost_weight, mp.id`
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			m, err := scanModelProfile(rows)
			if err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}

// SaveModelProfile creates a profile (ID 0) or updates one. User-only.
func (s *Store) SaveModelProfile(ctx context.Context, m model.ModelProfile) (model.ModelProfile, error) {
	var out model.ModelProfile
	err := s.withTx(ctx, func(tx *Tx) error {
		m.Provider, m.ModelSlug = strings.ToLower(cleanName(m.Provider, 64)), cleanName(m.ModelSlug, 128)
		m.Effort = strings.ToLower(strings.TrimSpace(m.Effort))
		if !model.ValidBand(m.Band, false) {
			return validationErr("band must be between 1 and 9")
		}
		if !model.ValidEffort(m.Effort) {
			return validationErr("effort must be low, medium, high, xhigh, max or empty (provider default)")
		}
		if m.Provider == "" || m.ModelSlug == "" {
			return validationErr("provider and model_slug are required")
		}
		if m.Locality == "" {
			m.Locality = "cloud"
		}
		if m.Locality != "cloud" && m.Locality != "local" {
			return validationErr("locality must be cloud or local")
		}
		if m.ExpenseTier != nil && (*m.ExpenseTier < model.ExpenseFree || *m.ExpenseTier > model.ExpenseMax) {
			return validationErr("expense_tier must be between 0 (free) and 5, or empty (unknown: ask)")
		}
		if m.CostWeight < 0 {
			return validationErr("cost_weight cannot be negative")
		}
		if m.TrainsOnData && m.ZeroDataRetention {
			return validationErr("a profile cannot both train on data and retain none: set trains_on_data or zero_data_retention, not both")
		}
		// Provider API keys stay on the machine that runs the model (ptm-link's providers.env or
		// environment), never in ptm.db.
		for _, f := range []struct{ name, val string }{
			{"options", string(m.Options)}, {"capabilities", string(m.Capabilities)}, {"machine_filter", m.MachineFilter},
		} {
			if containsSecret(f.val) {
				return validationErr(f.name + " looks like it contains an API key or token. Keep provider keys on the ptm-link machine " +
					"(environment or ~/.config/ptm/providers.env), never in a model profile")
			}
		}
		opts, err := jsonObject("options", m.Options)
		if err != nil {
			return err
		}
		caps, err := jsonObject("capabilities", m.Capabilities)
		if err != nil {
			return err
		}
		var projectID any
		if m.ProjectKey != "" {
			p, err := resolveWritableProjectTx(ctx, tx, m.ProjectKey)
			if err != nil {
				return err
			}
			projectID = p.ID
		}
		now := nowUTC()
		id := m.ID
		if id == 0 {
			res, err := tx.ExecContext(ctx, `INSERT INTO model_profiles(owner_id, project_id, band, provider, model_slug, effort, options_json,
				locality, priority, cost_weight, capabilities_json, machine_filter, enabled, source, created_at, updated_at, expense_tier,
				trains_on_data, non_commercial_only, zero_data_retention)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?, 'user', ?, ?, ?, ?, ?, ?)`,
				tx.userID, projectID, m.Band, m.Provider, m.ModelSlug, m.Effort, opts, m.Locality, m.Priority, m.CostWeight, caps,
				cleanName(m.MachineFilter, 128), boolInt(m.Enabled), now, now, m.ExpenseTier,
				boolInt(m.TrainsOnData), boolInt(m.NonCommercialOnly), boolInt(m.ZeroDataRetention))
			if err != nil {
				if strings.Contains(err.Error(), "UNIQUE") {
					return model.NewAppError(model.ErrCodeConflict, "a profile for this provider, model and effort already exists", "Update it by id instead.")
				}
				return err
			}
			id, _ = res.LastInsertId()
		} else {
			res, err := tx.ExecContext(ctx, `UPDATE model_profiles SET project_id=?, band=?, provider=?, model_slug=?, effort=?, options_json=?,
				locality=?, priority=?, cost_weight=?, capabilities_json=?, machine_filter=?, enabled=?, updated_at=?, expense_tier=?,
				trains_on_data=?, non_commercial_only=?, zero_data_retention=?
				WHERE id = ? AND owner_id = ?`,
				projectID, m.Band, m.Provider, m.ModelSlug, m.Effort, opts, m.Locality, m.Priority, m.CostWeight, caps,
				cleanName(m.MachineFilter, 128), boolInt(m.Enabled), now, m.ExpenseTier,
				boolInt(m.TrainsOnData), boolInt(m.NonCommercialOnly), boolInt(m.ZeroDataRetention), id, tx.userID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return notFoundErr(fmt.Sprintf("model profile %d not found", id))
			}
			if err := forgetLadderVersionTx(ctx, tx); err != nil { // it may have left a default's place
				return err
			}
		}
		out, err = scanModelProfile(tx.QueryRowContext(ctx, `SELECT `+modelProfileCols+` FROM model_profiles mp
			LEFT JOIN projects p ON p.id = mp.project_id WHERE mp.id = ? AND mp.owner_id = ?`, id, tx.userID))
		return err
	})
	return out, err
}

// DeleteModelProfile removes a user profile, or disables a seeded default (so seeding does
// not bring it back). User-only.
func (s *Store) DeleteModelProfile(ctx context.Context, id int64) error {
	return s.withTx(ctx, func(tx *Tx) error {
		var source string
		err := tx.QueryRowContext(ctx, `SELECT source FROM model_profiles WHERE id = ? AND owner_id = ?`, id, tx.userID).Scan(&source)
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundErr(fmt.Sprintf("model profile %d not found", id))
		}
		if err != nil {
			return err
		}
		if source == "default" {
			_, err = tx.ExecContext(ctx, `UPDATE model_profiles SET enabled = 0, updated_at = ? WHERE id = ? AND owner_id = ?`, nowUTC(), id, tx.userID)
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM model_profiles WHERE id = ? AND owner_id = ?`, id, tx.userID); err != nil {
			return err
		}
		return forgetLadderVersionTx(ctx, tx) // it may have stood in a default's place
	})
}

// ---------------------------------------------------------------------------------------------
// provider_health

// DefaultProviderCooldown applies when a rate limit gives no reset time.
const DefaultProviderCooldown = 15 * time.Minute

// degradedAfter consecutive non-rate-limit failures marks a provider degraded.
const degradedAfter = 3

func cleanScope(scope string) string {
	if scope = cleanName(scope, 128); scope == "" {
		return model.ProviderScopeGlobal
	}
	return scope
}

// ReportProviderRateLimited puts provider into cooldown until resumeAt (RFC3339), or for
// DefaultProviderCooldown when resumeAt is empty or unparsable.
func (s *Store) ReportProviderRateLimited(ctx context.Context, provider, scope, note, resumeAt string) (model.ProviderHealth, error) {
	until := time.Now().UTC().Add(DefaultProviderCooldown)
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(resumeAt)); err == nil && t.After(time.Now()) {
		until = t.UTC()
	}
	return s.upsertProviderHealth(ctx, provider, scope, func(h *model.ProviderHealth) {
		h.State = model.ProviderRateLimited
		h.CooldownUntil = until.Format(time.RFC3339Nano)
		h.StatusNote = cleanStatusNote(note)
	})
}

// ReportProviderFailure counts a non-rate-limit failure; after degradedAfter in a row the
// provider is degraded (with a short cooldown) until a success.
func (s *Store) ReportProviderFailure(ctx context.Context, provider, scope, note string) (model.ProviderHealth, error) {
	return s.upsertProviderHealth(ctx, provider, scope, func(h *model.ProviderHealth) {
		h.ConsecutiveFailures++
		h.StatusNote = cleanStatusNote(note)
		if h.ConsecutiveFailures >= degradedAfter && h.State != model.ProviderRateLimited {
			h.State = model.ProviderDegraded
			h.CooldownUntil = time.Now().UTC().Add(DefaultProviderCooldown).Format(time.RFC3339Nano)
		}
	})
}

// ReportProviderSuccess marks the provider healthy and clears its cooldown.
func (s *Store) ReportProviderSuccess(ctx context.Context, provider, scope string) (model.ProviderHealth, error) {
	return s.upsertProviderHealth(ctx, provider, scope, func(h *model.ProviderHealth) {
		h.State, h.CooldownUntil, h.StatusNote, h.ConsecutiveFailures = model.ProviderHealthy, "", "", 0
	})
}

func (s *Store) upsertProviderHealth(ctx context.Context, provider, scope string, apply func(*model.ProviderHealth)) (model.ProviderHealth, error) {
	var h model.ProviderHealth
	provider = strings.ToLower(cleanName(provider, 192)) // a quota pool: provider, or provider:model
	if provider == "" {
		return h, validationErr("provider is required")
	}
	scope = cleanScope(scope)
	err := s.withTx(ctx, func(tx *Tx) error {
		var err error
		h, err = getProviderHealthTx(ctx, tx, provider, scope)
		if err != nil {
			return err
		}
		apply(&h)
		h.UpdatedAt = nowUTC()
		_, err = tx.ExecContext(ctx, `INSERT INTO provider_health(owner_id, provider, scope, state, status_note, cooldown_until,
			consecutive_failures, updated_at) VALUES (?,?,?,?,?,?,?,?)
			ON CONFLICT(owner_id, provider, scope) DO UPDATE SET state=excluded.state, status_note=excluded.status_note,
			cooldown_until=excluded.cooldown_until, consecutive_failures=excluded.consecutive_failures, updated_at=excluded.updated_at`,
			tx.userID, provider, scope, h.State, h.StatusNote, h.CooldownUntil, h.ConsecutiveFailures, h.UpdatedAt)
		return err
	})
	return h, err
}

func getProviderHealthTx(ctx context.Context, tx *Tx, provider, scope string) (model.ProviderHealth, error) {
	h := model.ProviderHealth{Provider: provider, Scope: scope, State: model.ProviderHealthy}
	err := tx.QueryRowContext(ctx, `SELECT state, status_note, cooldown_until, consecutive_failures, updated_at
		FROM provider_health WHERE owner_id = ? AND provider = ? AND scope = ?`, tx.userID, provider, scope).Scan(
		&h.State, &h.StatusNote, &h.CooldownUntil, &h.ConsecutiveFailures, &h.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return h, nil
	}
	return h, err
}

// ListProviderHealth returns every recorded provider health row for the user.
func (s *Store) ListProviderHealth(ctx context.Context) ([]model.ProviderHealth, error) {
	var out []model.ProviderHealth
	err := s.withReadTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT provider, scope, state, status_note, cooldown_until, consecutive_failures, updated_at
			FROM provider_health WHERE owner_id = ? ORDER BY provider, scope`, tx.userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var h model.ProviderHealth
			if err := rows.Scan(&h.Provider, &h.Scope, &h.State, &h.StatusNote, &h.CooldownUntil, &h.ConsecutiveFailures, &h.UpdatedAt); err != nil {
				return err
			}
			out = append(out, h)
		}
		return rows.Err()
	})
	return out, err
}

// ProviderAvailable reports whether provider may take new work on machine at now: neither its
// global row nor its machine row is in an unexpired cooldown. An expired cooldown counts as
// healthy, so routing recovers without a write.
func (s *Store) ProviderAvailable(ctx context.Context, provider, machine string, now time.Time) (bool, string, error) {
	ok, until, last := true, "", time.Time{}
	provider = strings.ToLower(strings.TrimSpace(provider))
	err := s.withReadTx(ctx, func(tx *Tx) error {
		for _, scope := range []string{model.ProviderScopeGlobal, cleanScope(machine)} {
			h, err := getProviderHealthTx(ctx, tx, provider, scope)
			if err != nil {
				return err
			}
			if h.State == model.ProviderHealthy || h.CooldownUntil == "" {
				continue
			}
			t, err := time.Parse(time.RFC3339Nano, h.CooldownUntil)
			if err == nil && !now.Before(t) {
				continue
			}
			ok = false
			if until == "" || t.After(last) {
				until, last = h.CooldownUntil, t
			}
		}
		return nil
	})
	return ok, until, err
}

// ---------------------------------------------------------------------------------------------
// machine_capabilities

// UpsertMachineCapabilities records what a ptm-link machine reported.
func (s *Store) UpsertMachineCapabilities(ctx context.Context, m model.MachineCapabilities) (model.MachineCapabilities, error) {
	m.Machine = cleanName(m.Machine, 128)
	if m.Machine == "" {
		return m, validationErr("machine is required")
	}
	adapters, err := jsonArray("adapters", m.Adapters)
	if err != nil {
		return m, err
	}
	providers, err := jsonArray("providers", m.Providers)
	if err != nil {
		return m, err
	}
	repos, err := jsonArray("repos", m.Repos)
	if err != nil {
		return m, err
	}
	if m.MaxConcurrency < 0 {
		return m, validationErr("max_concurrency cannot be negative")
	}
	m.OS, m.Arch = cleanName(m.OS, 32), cleanName(m.Arch, 32)
	m.UpdatedAt = nowUTC()
	err = s.withTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO machine_capabilities(owner_id, machine, os, arch, adapters_json, providers_json,
			repos_json, max_concurrency, dispatch_enabled, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(owner_id, machine) DO UPDATE SET os=excluded.os, arch=excluded.arch, adapters_json=excluded.adapters_json,
			providers_json=excluded.providers_json, repos_json=excluded.repos_json, max_concurrency=excluded.max_concurrency,
			dispatch_enabled=excluded.dispatch_enabled, updated_at=excluded.updated_at`,
			tx.userID, m.Machine, m.OS, m.Arch, adapters, providers, repos, m.MaxConcurrency, boolInt(m.DispatchEnabled), m.UpdatedAt)
		return err
	})
	m.Adapters, m.Providers, m.Repos = json.RawMessage(adapters), json.RawMessage(providers), json.RawMessage(repos)
	return m, err
}

// SetMachineDisconnected stores when machine's last ptm-link stream closed ("" = it is
// connected). A machine that never reported its capabilities is not known, and stays so.
func (s *Store) SetMachineDisconnected(ctx context.Context, machine, at string) error {
	return s.withTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE machine_capabilities SET disconnected_at = ? WHERE owner_id = ? AND machine = ?`,
			at, tx.userID, cleanName(machine, 128))
		return err
	})
}

// ListMachineCapabilities returns the user's machines, most recently reported first.
func (s *Store) ListMachineCapabilities(ctx context.Context) ([]model.MachineCapabilities, error) {
	var out []model.MachineCapabilities
	err := s.withReadTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT machine, os, arch, adapters_json, providers_json, repos_json, max_concurrency,
			dispatch_enabled, updated_at, disconnected_at FROM machine_capabilities WHERE owner_id = ? ORDER BY updated_at DESC, machine`, tx.userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m model.MachineCapabilities
			var a, p, r string
			var en int
			if err := rows.Scan(&m.Machine, &m.OS, &m.Arch, &a, &p, &r, &m.MaxConcurrency, &en, &m.UpdatedAt, &m.DisconnectedAt); err != nil {
				return err
			}
			m.Adapters, m.Providers, m.Repos, m.DispatchEnabled = json.RawMessage(a), json.RawMessage(p), json.RawMessage(r), en != 0
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}

// ---------------------------------------------------------------------------------------------
// dispatch_runs

const dispatchRunCols = `r.id, p.key, t.key, r.task_id, r.parent_run_id, r.failover_from_run_id, r.attempt_num, r.execution_mode,
	r.machine, r.adapter, r.provider, r.model, r.band, r.effort, r.options_json, r.parent_branch, r.task_branch, r.worktree_path,
	r.thread_id, r.thread_url, r.agent_name, r.role, r.move, r.state, r.risk_level, COALESCE(a.key, ''), r.verify_attempts, r.status_note,
	r.summary, r.error_code, r.created_at, r.updated_at, r.started_at, r.finished_at, r.explore_from_band, r.purpose,
	r.phase, COALESCE(rv.key, ''), COALESCE(gu.key, ''), r.meta_json`

const dispatchRunFrom = ` FROM dispatch_runs r JOIN projects p ON p.id = r.project_id JOIN tasks t ON t.id = r.task_id
	LEFT JOIN tasks a ON a.id = r.approval_task_id LEFT JOIN tasks rv ON rv.id = r.review_task_id
	LEFT JOIN tasks gu ON gu.id = r.give_up_task_id`

func scanDispatchRun(row rowScanner) (model.DispatchRun, error) {
	var r model.DispatchRun
	var parent, failover sql.NullInt64
	var opts, meta string
	err := row.Scan(&r.ID, &r.ProjectKey, &r.TaskKey, &r.TaskID, &parent, &failover, &r.AttemptNum, &r.ExecutionMode,
		&r.Machine, &r.Adapter, &r.Provider, &r.Model, &r.Band, &r.Effort, &opts, &r.ParentBranch, &r.TaskBranch, &r.WorktreePath,
		&r.ThreadID, &r.ThreadURL, &r.AgentName, &r.Role, &r.Move, &r.State, &r.RiskLevel, &r.ApprovalTaskKey, &r.VerifyAttempts, &r.StatusNote,
		&r.Summary, &r.ErrorCode, &r.CreatedAt, &r.UpdatedAt, &r.StartedAt, &r.FinishedAt, &r.ExploreFromBand, &r.Purpose,
		&r.Phase, &r.ReviewTaskKey, &r.GiveUpTaskKey, &meta)
	if err == nil {
		if err = json.Unmarshal([]byte(meta), &r.Meta); err != nil {
			err = fmt.Errorf("dispatch run %d metadata: %w", r.ID, err)
		}
	}
	if parent.Valid {
		r.ParentRunID = &parent.Int64
	}
	if failover.Valid {
		r.FailoverFromRunID = &failover.Int64
	}
	r.Options = json.RawMessage(opts)
	return r, err
}

func getDispatchRunTx(ctx context.Context, tx *Tx, id int64) (model.DispatchRun, error) {
	r, err := scanDispatchRun(tx.QueryRowContext(ctx, `SELECT `+dispatchRunCols+dispatchRunFrom+` WHERE r.id = ? AND r.owner_id = ?`, id, tx.userID))
	if errors.Is(err, sql.ErrNoRows) {
		return r, notFoundErr(fmt.Sprintf("dispatch run %d not found", id))
	}
	return r, err
}

// ownRunIDTx checks that a referenced run belongs to the user.
func ownRunIDTx(ctx context.Context, tx *Tx, id *int64) (any, error) {
	if id == nil {
		return nil, nil
	}
	if _, err := getDispatchRunTx(ctx, tx, *id); err != nil {
		return nil, err
	}
	return *id, nil
}

// CreateDispatchRun records a new attempt at a task. attempt_num counts the task's runs.
func (s *Store) CreateDispatchRun(ctx context.Context, in model.NewDispatchRun) (model.DispatchRun, error) {
	var out model.DispatchRun
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, in.ProjectKey, in.TaskKey)
		if err != nil {
			return err
		}
		// The guardrails below are the task's own project's: a full task key wins over ProjectKey.
		p, err := resolveProjectTx(ctx, tx, t.ProjectKey)
		if err != nil {
			return err
		}
		if strings.TrimSpace(in.ProjectKey) != "" {
			given, err := resolveProjectTx(ctx, tx, in.ProjectKey)
			if err != nil {
				return err
			}
			if given.ID != p.ID {
				return validationErr(fmt.Sprintf("task %s is not in project %s", t.Key, given.Key))
			}
		}
		if in.ExecutionMode == "" {
			in.ExecutionMode = model.ExecSingleAgent
		}
		switch in.ExecutionMode {
		case model.ExecScript, model.ExecSingleAgent:
		default:
			return validationErr("execution_mode must be script or single_agent; several agents on one task is not implemented")
		}
		band := model.DefaultRunBand
		if in.ExecutionMode == model.ExecScript {
			band = model.BandScript
		}
		if in.Band != nil {
			band = *in.Band
		}
		if !model.ValidBand(band, true) {
			return validationErr("band must be 0 (script) or between 1 and 9")
		}
		if (band == model.BandScript) != (in.ExecutionMode == model.ExecScript) {
			return validationErr("band 0 is for script runs, and script runs use band 0")
		}
		effort := strings.ToLower(strings.TrimSpace(in.Effort))
		if !model.ValidEffort(effort) {
			return validationErr("effort must be low, medium, high, xhigh, max or empty")
		}
		if in.Role == "" {
			in.Role = model.RoleWorker
		}
		if !model.ValidRunRole(in.Role) {
			return validationErr("role must be worker or consult")
		}
		if !model.ValidRunMove(in.Move) {
			return validationErr("move must be empty, triage_retry, consult, plan_retry, jump, lateral, failover or resume")
		}
		if !model.ValidRunPurpose(in.Purpose) || (in.Purpose != "" && in.Role != model.RoleConsult) {
			return validationErr("purpose must be empty, or review on a consult run")
		}
		if in.ExploreFromBand != 0 && (!model.ValidBand(in.ExploreFromBand, false) || in.ExploreFromBand <= band) {
			return validationErr("explore_from_band must be a band above the run's band, or 0")
		}
		if in.RiskLevel == "" {
			in.RiskLevel = model.RiskR1
		}
		if !validRisk(in.RiskLevel) {
			return validationErr("risk_level must be R0, R1, R2 or R3")
		}
		// Expensive models are a high-cost action the user approves first (PTM-319): the run is
		// R3 whatever the caller asked for. A script run uses no model.
		ds, err := getDispatchSettingsTx(ctx, tx, p)
		if err != nil {
			return err
		}
		var tier *int
		expensive := false
		if band != model.BandScript {
			var trains bool
			if tier, trains, err = profileTermsTx(ctx, tx, p.ID, cleanProvider(in.Provider), cleanModel(in.Model), effort); err != nil {
				return err
			}
			if !risk.TrainingAllowed(ds, trains) {
				return model.NewAppError(model.ErrCodeGuardrailUserTask,
					fmt.Sprintf("%s/%s trains on the data it is sent, and project %s has not opted in", cleanProvider(in.Provider), cleanModel(in.Model), p.Key),
					"Route to a model that does not train on data, or have the user set allow_training_free_tiers for this project (only for public or non-sensitive code).")
			}
			expensive = risk.NeedsApproval(ds, tier)
		}
		if expensive {
			in.RiskLevel = model.RiskR3
		}
		if in.State == "" {
			in.State = model.RunQueued
		}
		if in.State != model.RunQueued && in.State != model.RunAwaitingApproval {
			return validationErr("a new run starts queued or awaiting_approval")
		}
		if expensive && in.State != model.RunAwaitingApproval {
			what := "a model with no known expense tier"
			if tier != nil {
				what = fmt.Sprintf("expense tier %d", *tier)
			}
			return model.NewAppError(model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s needs the user's approval (tiers %d and above, and unknown models)", what, ds.ApproveFromExpense),
				"Create it with state awaiting_approval and link a for:user approval task, or route to a cheaper model.")
		}
		if in.RiskLevel == model.RiskR3 && in.State != model.RunAwaitingApproval {
			return model.NewAppError(model.ErrCodeGuardrailUserTask, "an R3 run must start awaiting_approval", "Create it with state awaiting_approval and link a for:user approval task.")
		}
		opts, err := jsonObject("options", in.Options)
		if err != nil {
			return err
		}
		parent, err := ownRunIDTx(ctx, tx, in.ParentRunID)
		if err != nil {
			return err
		}
		failover, err := ownRunIDTx(ctx, tx, in.FailoverFromRunID)
		if err != nil {
			return err
		}
		var attempt int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(attempt_num), 0) + 1 FROM dispatch_runs WHERE task_id = ? AND owner_id = ?`, t.ID, tx.userID).Scan(&attempt); err != nil {
			return err
		}
		meta, err := json.Marshal(in.Meta)
		if err != nil {
			return err
		}
		now := nowUTC()
		res, err := tx.ExecContext(ctx, `INSERT INTO dispatch_runs(owner_id, project_id, task_id, parent_run_id, failover_from_run_id,
			attempt_num, execution_mode, machine, adapter, provider, model, band, effort, options_json, parent_branch, task_branch,
			agent_name, role, move, purpose, state, risk_level, explore_from_band, meta_json, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			tx.userID, t.ProjectID, t.ID, parent, failover, attempt, in.ExecutionMode, cleanName(in.Machine, 128),
			cleanName(in.Adapter, 32), cleanProvider(in.Provider), cleanModel(in.Model), band, effort, opts,
			cleanName(in.ParentBranch, 255), cleanName(in.TaskBranch, 255), cleanName(in.AgentName, 64), in.Role, in.Move, in.Purpose, in.State, in.RiskLevel, in.ExploreFromBand, string(meta), now, now)
		if err != nil && in.Role == model.RoleWorker && isActiveWorkerConflict(err) {
			return activeWorkerConflictTx(ctx, tx, t)
		}
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		if in.Role == model.RoleWorker {
			if err := stampDispatchRunOnAttemptsTx(ctx, tx, t.ID, cleanName(in.AgentName, 64)); err != nil {
				return err
			}
		}
		out, err = getDispatchRunTx(ctx, tx, id)
		return err
	})
	return out, err
}

// isActiveWorkerConflict reports whether err is the unique index that allows a task one active
// worker run (migration 034, PTM-447) rejecting an insert.
func isActiveWorkerConflict(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE") && strings.Contains(msg, "dispatch_runs.task_id")
}

// activeWorkerConflictTx is the CONFLICT for a second active worker run of t, naming the
// active one, worded like Orchestrator.Dispatch's own check.
func activeWorkerConflictTx(ctx context.Context, tx *Tx, t model.Task) error {
	var id int64
	var state string
	err := tx.QueryRowContext(ctx, `SELECT id, state FROM dispatch_runs WHERE task_id = ? AND role = 'worker'
		AND state NOT IN ('succeeded', 'failed', 'cancelled') ORDER BY id DESC LIMIT 1`, t.ID).Scan(&id, &state)
	if err != nil {
		return model.NewAppError(model.ErrCodeConflict, t.Key+" already has an active dispatch run", "")
	}
	return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s already has dispatch run %d (%s)", t.Key, id, state), "")
}

// profileTermsTx returns the expense tier and trains_on_data flag of the profile a run uses,
// preferring the project's own over the global one. A nil tier means unknown: no profile, or a
// profile without a tier. A model with no profile is not known to train on data.
func profileTermsTx(ctx context.Context, tx *Tx, projectID int64, provider, slug, effort string) (*int, bool, error) {
	if err := ensureModelLadderTx(ctx, tx); err != nil {
		return nil, false, err
	}
	var tier *int
	var trains int
	err := tx.QueryRowContext(ctx, `SELECT expense_tier, trains_on_data FROM model_profiles
		WHERE owner_id = ? AND (project_id IS NULL OR project_id = ?) AND provider = ? AND model_slug = ? AND effort = ?
		ORDER BY project_id IS NULL LIMIT 1`, tx.userID, projectID, provider, slug, effort).Scan(&tier, &trains)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return tier, trains != 0, err
}

// GetDispatchRun returns one of the user's runs.
func (s *Store) GetDispatchRun(ctx context.Context, id int64) (model.DispatchRun, error) {
	var out model.DispatchRun
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		out, err = getDispatchRunTx(ctx, tx, id)
		return err
	})
	return out, err
}

// ActiveDispatchRun returns the newest open dispatch run on the task ref names, nil when none.
func (s *Store) ActiveDispatchRun(ctx context.Context, projectKey, ref string) (*model.DispatchRun, error) {
	var out *model.DispatchRun
	err := s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		out, err = activeDispatchRunTx(ctx, tx, t.ID, false)
		return err
	})
	return out, err
}

// activeDispatchRunTx is the newest open run on the task or, with subtree, on it or any of its
// descendants; nil when none.
func activeDispatchRunTx(ctx context.Context, tx *Tx, taskID int64, subtree bool) (*model.DispatchRun, error) {
	ids := `SELECT ?`
	if subtree {
		ids = `WITH RECURSIVE sub(id) AS (SELECT ? UNION SELECT c.id FROM tasks c JOIN sub ON c.parent_id = sub.id) SELECT id FROM sub`
	}
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT r.id FROM dispatch_runs r WHERE r.owner_id = ? AND r.task_id IN (`+ids+`)
		AND r.state NOT IN ('succeeded', 'failed', 'cancelled') ORDER BY r.id DESC LIMIT 1`, tx.userID, taskID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := getDispatchRunTx(ctx, tx, id)
	return &r, err
}

const stopRunHint = "To stop it, the user cancels the run (web UI Dispatch tab), which hands the task back."

// guardDispatchedTx refuses a change to a task a dispatch run is working (with subtree, also to
// a parent of one), whoever makes it: the task belongs to its run until the run ends, and the
// user ends it through the dispatch controls, not by changing the task (PTM-452, PTM-848). The
// caller's name is no proof of who calls, so only the orchestrator itself (AsOrchestrator) and
// ptm's own completions (asSystem) get past it.
func guardDispatchedTx(ctx context.Context, tx *Tx, taskID int64, subtree bool) error {
	if mayChangeRunTasks(ctx) {
		return nil
	}
	run, err := activeDispatchRunTx(ctx, tx, taskID, subtree)
	if err != nil || run == nil {
		return err
	}
	return model.NewAppError(model.ErrCodeConflict,
		fmt.Sprintf("%s is being worked by dispatch run %d (%s): ptm verifies, merges and completes it", run.TaskKey, run.ID, run.State),
		"If you are its worker, end your turn with a short report; to give up, ptm_update {action: \"escalate\", reason}. "+stopRunHint)
}

// guardRunAgentTx refuses to take a run's agent off the team while the run is open: that would
// hand its task back under the run (PTM-499).
func guardRunAgentTx(ctx context.Context, tx *Tx, agent string) error {
	if mayChangeRunTasks(ctx) {
		return nil
	}
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM dispatch_runs WHERE owner_id = ? AND LOWER(agent_name) = LOWER(?)
		AND state NOT IN ('succeeded', 'failed', 'cancelled') ORDER BY id DESC LIMIT 1`, tx.userID, agent).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	run, err := getDispatchRunTx(ctx, tx, id)
	if err != nil {
		return err
	}
	return model.NewAppError(model.ErrCodeConflict,
		fmt.Sprintf("agent %s works %s for dispatch run %d (%s) and stays until the run ends", agent, run.TaskKey, run.ID, run.State), stopRunHint)
}

func mayChangeRunTasks(ctx context.Context) bool {
	orchestrator, _ := ctx.Value(orchestratorCtxKey{}).(bool)
	system, _ := ctx.Value(systemCtxKey{}).(bool)
	return orchestrator || system
}

// RefuseActiveDispatch returns guardDispatchedTx's refusal ahead of work that would only end
// in it.
func (s *Store) RefuseActiveDispatch(ctx context.Context, projectKey, ref string) error {
	return s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		return guardDispatchedTx(ctx, tx, t.ID, false)
	})
}

// AsOrchestrator marks the writes of the dispatch orchestrator, which owns the tasks of its runs.
func AsOrchestrator(ctx context.Context) context.Context {
	return context.WithValue(ctx, orchestratorCtxKey{}, true)
}

// DispatchRunFilter narrows ListDispatchRuns.
type DispatchRunFilter struct {
	ProjectKey string // "" = all the user's projects
	TaskKey    string
	Machine    string
	AgentName  string // runs whose pre-claimed agent has this name (case-insensitive)
	ActiveOnly bool
	Limit      int // default 100
}

// ListDispatchRuns returns runs, newest first.
func (s *Store) ListDispatchRuns(ctx context.Context, f DispatchRunFilter) ([]model.DispatchRun, error) {
	var out []model.DispatchRun
	err := s.withReadTx(ctx, func(tx *Tx) error {
		q := `SELECT ` + dispatchRunCols + dispatchRunFrom + ` WHERE r.owner_id = ?`
		args := []any{tx.userID}
		if f.ProjectKey != "" {
			p, err := resolveProjectTx(ctx, tx, f.ProjectKey)
			if err != nil {
				return err
			}
			q += ` AND r.project_id = ?`
			args = append(args, p.ID)
		}
		if f.TaskKey != "" {
			t, err := resolveTaskTx(ctx, tx, f.ProjectKey, f.TaskKey)
			if err != nil {
				return err
			}
			q += ` AND r.task_id = ?`
			args = append(args, t.ID)
		}
		if f.Machine != "" {
			q += ` AND r.machine = ?`
			args = append(args, f.Machine)
		}
		if f.AgentName != "" {
			q += ` AND LOWER(r.agent_name) = LOWER(?)`
			args = append(args, strings.TrimSpace(f.AgentName))
		}
		if f.ActiveOnly {
			q += ` AND r.state NOT IN ('succeeded', 'failed', 'cancelled')`
		}
		if f.Limit <= 0 || f.Limit > 1000 {
			f.Limit = 100
		}
		q += ` ORDER BY r.id DESC LIMIT ?`
		args = append(args, f.Limit)
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanDispatchRun(rows)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// UpdateDispatchRun applies patch. A finished run cannot change state again, and an R3 run
// cannot leave awaiting_approval until its approval task was resolved by the user.
func (s *Store) UpdateDispatchRun(ctx context.Context, id int64, patch model.DispatchRunPatch) (model.DispatchRun, error) {
	var out model.DispatchRun
	err := s.withTx(ctx, func(tx *Tx) error {
		r, err := getDispatchRunTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if patch.ExpectState != "" && r.State != patch.ExpectState {
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("dispatch run %d is %s, not %s", id, r.State, patch.ExpectState), "Re-read the run and retry.")
		}
		if patch.ExpectPhase != nil && r.Phase != *patch.ExpectPhase {
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("dispatch run %d is in phase %q, not %q", id, r.Phase, *patch.ExpectPhase), "Re-read the run and retry.")
		}
		sets := []string{}
		args := []any{}
		set := func(col string, v any) { sets = append(sets, col+" = ?"); args = append(args, v) }
		now := nowUTC()
		for _, d := range []struct {
			col, what string
			key       *string
			cur       *string
		}{
			{"approval_task_id", "approval", patch.ApprovalTaskKey, &r.ApprovalTaskKey},
			{"review_task_id", "review", patch.ReviewTaskKey, &r.ReviewTaskKey},
			{"give_up_task_id", "give-up", patch.GiveUpTaskKey, &r.GiveUpTaskKey},
		} {
			switch {
			case d.key == nil:
			case *d.key == "":
				set(d.col, nil)
			default:
				t, err := resolveTaskTx(ctx, tx, r.ProjectKey, *d.key)
				if err != nil {
					return err
				}
				if t.OwnerRole != model.OwnerUser {
					return validationErr(d.what + " task must be a for:user task")
				}
				set(d.col, t.ID)
				*d.cur = t.Key
			}
		}
		state, phase := r.State, r.Phase
		if patch.State != nil && *patch.State != r.State {
			state, phase = *patch.State, ""
		}
		if patch.Phase != nil {
			phase = *patch.Phase
		}
		if phase != "" && model.PhaseState(phase) != state {
			return validationErr(fmt.Sprintf("a %s dispatch run cannot be in phase %q", state, phase))
		}
		if phase != r.Phase {
			set("phase", string(phase))
		}
		if patch.Meta != nil {
			raw, err := json.Marshal(*patch.Meta)
			if err != nil {
				return err
			}
			set("meta_json", string(raw))
		}
		if patch.State != nil && *patch.State != r.State {
			next := *patch.State
			if !model.ValidRunState(next) {
				return validationErr(fmt.Sprintf("unknown dispatch run state %q", next))
			}
			if model.RunStateTerminal(r.State) {
				return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("dispatch run %d already %s", id, r.State), "Create a new run to retry.")
			}
			if r.RiskLevel == model.RiskR3 && r.State == model.RunAwaitingApproval && next != model.RunCancelled {
				if err := requireUserApprovalTx(ctx, tx, r.ApprovalTaskKey, r.ProjectKey); err != nil {
					return err
				}
			}
			set("state", next)
			if next == model.RunRunning && r.StartedAt == "" {
				set("started_at", now)
			}
			if model.RunStateTerminal(next) {
				set("finished_at", now)
			}
		}
		for _, f := range []struct {
			col string
			v   *string
			max int
		}{
			{"machine", patch.Machine, 128}, {"worktree_path", patch.WorktreePath, 1024}, {"task_branch", patch.TaskBranch, 255},
			{"thread_id", patch.ThreadID, 128}, {"thread_url", patch.ThreadURL, 1024}, {"agent_name", patch.AgentName, 64},
			{"error_code", patch.ErrorCode, 64},
		} {
			if f.v != nil {
				set(f.col, cleanName(*f.v, f.max))
			}
		}
		if patch.Provider != nil {
			set("provider", cleanProvider(*patch.Provider))
		}
		if patch.Model != nil {
			set("model", cleanModel(*patch.Model))
		}
		if patch.StatusNote != nil {
			set("status_note", cleanStatusNote(*patch.StatusNote))
		}
		if patch.Summary != nil {
			set("summary", clipRunes(Redact(*patch.Summary), 4000))
		}
		if patch.VerifyAttempts != nil {
			if *patch.VerifyAttempts < 0 {
				return validationErr("verify_attempts cannot be negative")
			}
			set("verify_attempts", *patch.VerifyAttempts)
		}
		if patch.State != nil && model.RunStateTerminal(*patch.State) {
			set("turn_finished_at", "")
		} else if patch.TurnFinished {
			set("turn_finished_at", now)
		}
		if len(sets) > 0 {
			set("updated_at", now)
			args = append(args, id, tx.userID)
			if _, err := tx.ExecContext(ctx, `UPDATE dispatch_runs SET `+strings.Join(sets, ", ")+` WHERE id = ? AND owner_id = ?`, args...); err != nil {
				return err
			}
		}
		if patch.State != nil && model.RunStateTerminal(*patch.State) {
			if err := cancelRunStepsTx(ctx, tx, id, now); err != nil {
				return err
			}
		}
		out, err = getDispatchRunTx(ctx, tx, id)
		return err
	})
	return out, err
}

// TakeFinishedTurn reports whether the worker of run id called ptm_finish in the turn that has
// just ended, and forgets it, so the end of its next turn counts.
func (s *Store) TakeFinishedTurn(ctx context.Context, id int64) (bool, error) {
	taken := false
	err := s.withTx(ctx, func(tx *Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE dispatch_runs SET turn_finished_at = '' WHERE id = ? AND owner_id = ? AND turn_finished_at != ''`, id, tx.userID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		taken = n > 0
		return err
	})
	return taken, err
}

// cancelRunStepsTx cancels an ended run's unanswered steps, so ptm-link is not sent them again:
// a server that stopped leaves them open for its successor, which may end the run instead.
func cancelRunStepsTx(ctx context.Context, tx *Tx, runID int64, now string) error {
	args := []any{now, runID, tx.userID}
	kinds := slices.Concat(model.RunStepCommands, model.RunLaunchCommands)
	for _, k := range kinds {
		args = append(args, k)
	}
	_, err := tx.ExecContext(ctx, `UPDATE link_commands SET status = 'cancelled', error = 'the run ended', finished_at = ?
		WHERE run_id = ? AND owner_id = ? AND status IN ('queued', 'dispatched')
		AND kind IN (?`+strings.Repeat(", ?", len(kinds)-1)+`)`, args...)
	return err
}

// requireUserApprovalTx passes only when approvalKey names a for:user task completed by the
// user. Agents cannot complete for:user tasks (GUARDRAIL_USER_TASK), so this cannot be forged
// by an agent or an agent message.
func requireUserApprovalTx(ctx context.Context, tx *Tx, approvalKey, projectKey string) error {
	deny := model.NewAppError(model.ErrCodeGuardrailUserTask, "this R3 run needs the user's approval first",
		"Link a for:user approval task (ptm_ask) and have the user resolve it.")
	if approvalKey == "" {
		return deny
	}
	t, err := resolveTaskTx(ctx, tx, projectKey, approvalKey)
	if err != nil {
		return err
	}
	if t.OwnerRole != model.OwnerUser || t.Status != model.StatusDone {
		return deny
	}
	return nil
}

// Redact removes credentials from multi-line text (excerpts, summaries) but keeps its lines.
func Redact(s string) string {
	for _, pat := range statusSecretPatterns {
		s = pat.ReplaceAllString(s, "[redacted]")
	}
	return s
}

// ---------------------------------------------------------------------------------------------
// link_commands

func newCommandID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "cmd_" + hex.EncodeToString(b[:])
}

// EnqueueLinkCommand queues a command for one of the user's ptm-link machines.
func (s *Store) EnqueueLinkCommand(ctx context.Context, c model.LinkCommand) (model.LinkCommand, error) {
	c.Machine, c.Kind = cleanName(c.Machine, 128), cleanName(c.Kind, 64)
	if c.Machine == "" || c.Kind == "" {
		return c, validationErr("machine and kind are required")
	}
	if c.TimeoutSec < 0 {
		return c, validationErr("timeout_sec cannot be negative")
	}
	payload, err := jsonObject("payload", c.Payload)
	if err != nil {
		return c, err
	}
	if c.ID == "" {
		c.ID = newCommandID()
	}
	err = s.withTx(ctx, func(tx *Tx) error {
		var runID any
		if c.RunID != 0 {
			r, err := getDispatchRunTx(ctx, tx, c.RunID)
			if err != nil {
				return err
			}
			runID = r.ID
			if c.ProjectKey == "" {
				c.ProjectKey, c.TaskKey = r.ProjectKey, r.TaskKey
			}
		}
		c.Status, c.CreatedAt, c.Payload = model.CommandQueued, nowUTC(), json.RawMessage(payload)
		_, err := tx.ExecContext(ctx, `INSERT INTO link_commands(id, owner_id, machine, run_id, project_key, task_key, kind,
			payload_json, timeout_sec, status, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			c.ID, tx.userID, c.Machine, runID, c.ProjectKey, c.TaskKey, c.Kind, payload, c.TimeoutSec, c.Status, c.CreatedAt)
		if err != nil && strings.Contains(err.Error(), "UNIQUE") {
			return model.NewAppError(model.ErrCodeConflict, "command id already exists", "")
		}
		return err
	})
	return c, err
}

const linkCommandCols = `id, machine, kind, project_key, task_key, COALESCE(run_id, 0), timeout_sec, payload_json, status,
	result_json, error, duration_ms, created_at, dispatched_at, finished_at`

func scanLinkCommand(row rowScanner) (model.LinkCommand, error) {
	var c model.LinkCommand
	var payload, result string
	err := row.Scan(&c.ID, &c.Machine, &c.Kind, &c.ProjectKey, &c.TaskKey, &c.RunID, &c.TimeoutSec, &payload, &c.Status,
		&result, &c.Error, &c.DurationMS, &c.CreatedAt, &c.DispatchedAt, &c.FinishedAt)
	c.Payload = json.RawMessage(payload)
	if result != "" {
		c.Result = json.RawMessage(result)
	}
	return c, err
}

// ClaimLinkCommands marks the machine's queued commands dispatched, plus dispatched ones
// older than redeliverAfter (lost by a dropped stream), and returns them oldest first.
// Delivery is at-least-once; ptm-link deduplicates by ID.
func (s *Store) ClaimLinkCommands(ctx context.Context, machine string, redeliverAfter time.Duration, limit int) ([]model.LinkCommand, error) {
	var out []model.LinkCommand
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	err := s.withTx(ctx, func(tx *Tx) error {
		now := time.Now().UTC()
		stale := now.Add(-redeliverAfter).Format(time.RFC3339Nano)
		rows, err := tx.QueryContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands
			WHERE owner_id = ? AND machine = ? AND (status = 'queued' OR (status = 'dispatched' AND dispatched_at < ?))
			ORDER BY created_at, id LIMIT ?`, tx.userID, machine, stale, limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			c, err := scanLinkCommand(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out = append(out, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		at := now.Format(time.RFC3339Nano)
		for i := range out {
			if _, err := tx.ExecContext(ctx, `UPDATE link_commands SET status = 'dispatched', dispatched_at = ? WHERE id = ? AND owner_id = ?`,
				at, out[i].ID, tx.userID); err != nil {
				return err
			}
			out[i].Status, out[i].DispatchedAt = model.CommandDispatched, at
		}
		return nil
	})
	return out, err
}

// CompleteLinkCommand records a command's result. Completing an already finished command is
// a no-op that returns the stored result (idempotent re-posts).
func (s *Store) CompleteLinkCommand(ctx context.Context, id, status string, result json.RawMessage, errText string, durationMS int64) (model.LinkCommand, error) {
	switch status {
	case model.CommandSucceeded, model.CommandFailed, model.CommandTimedOut, model.CommandCancelled:
	default:
		return model.LinkCommand{}, validationErr("status must be succeeded, failed, timed_out or cancelled")
	}
	if durationMS < 0 {
		durationMS = 0
	}
	var out model.LinkCommand
	err := s.withTx(ctx, func(tx *Tx) error {
		c, err := scanLinkCommand(tx.QueryRowContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands WHERE id = ? AND owner_id = ?`, id, tx.userID))
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundErr(fmt.Sprintf("link command %s not found", id))
		}
		if err != nil {
			return err
		}
		if c.Status != model.CommandQueued && c.Status != model.CommandDispatched {
			out = c
			return nil
		}
		res, err := cleanLinkResult(result)
		if err != nil {
			return err
		}
		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `UPDATE link_commands SET status = ?, result_json = ?, error = ?, duration_ms = ?, finished_at = ?,
			payload_json = ? WHERE id = ? AND owner_id = ?`, status, res, clipRunes(Redact(errText), 4000), durationMS, now,
			string(scrubWorkerToken(c.Payload)), id, tx.userID); err != nil {
			return err
		}
		if status == model.CommandSucceeded {
			if err := recordIntegrationBranchesTx(ctx, tx, c, res); err != nil {
				return err
			}
		}
		out, err = scanLinkCommand(tx.QueryRowContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands WHERE id = ? AND owner_id = ?`, id, tx.userID))
		return err
	})
	return out, err
}

// cleanLinkResult is a command's result as it is stored: redacted JSON, or "" for none.
func cleanLinkResult(result json.RawMessage) (string, error) {
	if len(strings.TrimSpace(string(result))) == 0 {
		return "", nil
	}
	if !json.Valid(result) {
		return "", validationErr("result must be JSON")
	}
	res := Redact(string(result))
	if len(res) > model.MaxLinkResultBytes {
		return "", validationErr(fmt.Sprintf("result is larger than %d MiB", model.MaxLinkResultBytes>>20))
	}
	return res, nil
}

// RecordLateLinkResult keeps the result of a command whose caller had stopped waiting, and puts
// comment on its task. The command stays timed out or cancelled, as its caller was told. Only the
// first late result counts: ptm-link may send one again.
func (s *Store) RecordLateLinkResult(ctx context.Context, id string, ok bool, result json.RawMessage, comment string) error {
	res, err := cleanLinkResult(result)
	if err != nil {
		return err
	}
	if res == "" {
		res = "{}"
	}
	return s.withTx(ctx, func(tx *Tx) error {
		c, err := scanLinkCommand(tx.QueryRowContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands WHERE id = ? AND owner_id = ?`, id, tx.userID))
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundErr(fmt.Sprintf("link command %s not found", id))
		}
		if err != nil {
			return err
		}
		if (c.Status != model.CommandTimedOut && c.Status != model.CommandCancelled) || len(c.Result) > 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE link_commands SET result_json = ? WHERE id = ? AND owner_id = ?`, res, id, tx.userID); err != nil {
			return err
		}
		if ok {
			if err := recordIntegrationBranchesTx(ctx, tx, c, res); err != nil {
				return err
			}
		}
		if c.TaskKey == "" || comment == "" {
			return nil
		}
		_, err = addCommentTx(ctx, tx, c.ProjectKey, c.TaskKey, clipRunes(Redact(comment), 4000), model.OwnerAgent, "ptm-link")
		return err
	})
}

// StoppedLinkCommands lists the commands sent to machine that ended since then without their
// result, because their caller timed out or went away, and that ptm-link should stop.
func (s *Store) StoppedLinkCommands(ctx context.Context, machine string, since time.Time) ([]string, error) {
	var out []string
	err := s.withReadTx(ctx, func(tx *Tx) error {
		out = nil
		rows, err := tx.QueryContext(ctx, `SELECT id, kind, status FROM link_commands
			WHERE owner_id = ? AND machine = ? AND status IN ('timed_out', 'cancelled') AND dispatched_at <> '' AND finished_at > ?
			ORDER BY finished_at, id`, tx.userID, machine, since.UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, kind, status string
			if err := rows.Scan(&id, &kind, &status); err != nil {
				return err
			}
			if status == model.CommandTimedOut || !model.FinishesAlone(kind) {
				out = append(out, id)
			}
		}
		return rows.Err()
	})
	return out, err
}

// scrubWorkerToken blanks a runner.launch payload's worker token (PTM-494) once its command has
// finished: nothing needs it again, and the stored command must not keep a live credential.
func scrubWorkerToken(payload json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(payload, &m) != nil || len(m["worker_mcp"]) == 0 {
		return payload
	}
	var w map[string]any
	if json.Unmarshal(m["worker_mcp"], &w) != nil || w == nil {
		return payload
	}
	w["token"] = "[redacted]"
	b, err := json.Marshal(w)
	if err != nil {
		return payload
	}
	m["worker_mcp"] = b
	out, err := json.Marshal(m)
	if err != nil {
		return payload
	}
	return out
}

// LastLinkCommand returns the command of one of kinds queued last for a dispatch run, or nil.
func (s *Store) LastLinkCommand(ctx context.Context, runID int64, kinds ...string) (*model.LinkCommand, error) {
	if len(kinds) == 0 {
		return nil, validationErr("a command kind is required")
	}
	var out *model.LinkCommand
	err := s.withReadTx(ctx, func(tx *Tx) error {
		args := []any{runID, tx.userID}
		for _, k := range kinds {
			args = append(args, k)
		}
		c, err := scanLinkCommand(tx.QueryRowContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands
			WHERE run_id = ? AND owner_id = ? AND kind IN (?`+strings.Repeat(", ?", len(kinds)-1)+`) ORDER BY rowid DESC LIMIT 1`, args...))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err == nil {
			out = &c
		}
		return err
	})
	return out, err
}

// GetLinkCommand returns one of the user's commands.
func (s *Store) GetLinkCommand(ctx context.Context, id string) (model.LinkCommand, error) {
	var out model.LinkCommand
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		out, err = scanLinkCommand(tx.QueryRowContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands WHERE id = ? AND owner_id = ?`, id, tx.userID))
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundErr(fmt.Sprintf("link command %s not found", id))
		}
		return err
	})
	return out, err
}
