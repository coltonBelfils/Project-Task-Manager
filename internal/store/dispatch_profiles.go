package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"ptm/internal/model"
)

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

// profileSlotErr names the refusal of a second profile for one provider, model and effort.
func profileSlotErr(err error, hint string) error {
	if strings.Contains(err.Error(), "UNIQUE") {
		return model.NewAppError(model.ErrCodeConflict, "a profile for this provider, model and effort already exists", hint)
	}
	return err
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
				return profileSlotErr(err, "Update it by id instead.")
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
				return profileSlotErr(err, "Change or remove that profile instead.")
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
