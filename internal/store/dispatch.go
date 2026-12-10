package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ptm/internal/model"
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

func validTier(t string, allowZero bool) bool {
	switch t {
	case model.TierFast, model.TierStandard, model.TierStrong:
		return true
	case model.TierZero:
		return allowZero
	}
	return false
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
	var paused int
	var policy string
	err := tx.QueryRowContext(ctx, `SELECT mode, preferred_adapter, dispatch_paused, max_parallel_runs, soft_parallel_runs,
		max_verify_retries, max_escalations, max_failovers, autonomy_policy_json, daily_budget_usd, updated_at
		FROM dispatch_settings WHERE project_id = ? AND owner_id = ?`, p.ID, tx.userID).Scan(
		&ds.Mode, &ds.PreferredAdapter, &paused, &ds.MaxParallelRuns, &ds.SoftParallelRuns,
		&ds.MaxVerifyRetries, &ds.MaxEscalations, &ds.MaxFailovers, &policy, &ds.DailyBudgetUSD, &ds.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ds, nil
	}
	if err != nil {
		return ds, err
	}
	ds.DispatchPaused = paused != 0
	ds.AutonomyPolicy = json.RawMessage(policy)
	ds.Default = false
	return ds, nil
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
		for _, f := range []struct {
			name string
			in   *int
			dst  *int
			min  int
		}{
			{"max_parallel_runs", patch.MaxParallelRuns, &ds.MaxParallelRuns, 1},
			{"soft_parallel_runs", patch.SoftParallelRuns, &ds.SoftParallelRuns, 1},
			{"max_verify_retries", patch.MaxVerifyRetries, &ds.MaxVerifyRetries, 0},
			{"max_escalations", patch.MaxEscalations, &ds.MaxEscalations, 0},
			{"max_failovers", patch.MaxFailovers, &ds.MaxFailovers, 0},
		} {
			if f.in != nil {
				if *f.in < f.min || *f.in > 100 {
					return validationErr(fmt.Sprintf("%s must be between %d and 100", f.name, f.min))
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
		if patch.DailyBudgetUSD != nil {
			if *patch.DailyBudgetUSD < 0 {
				return validationErr("daily_budget_usd cannot be negative")
			}
			ds.DailyBudgetUSD = *patch.DailyBudgetUSD
		}
		policy, err := jsonObject("autonomy_policy", ds.AutonomyPolicy)
		if err != nil {
			return err
		}
		now := nowUTC()
		_, err = tx.ExecContext(ctx, `INSERT INTO dispatch_settings(project_id, owner_id, mode, preferred_adapter, dispatch_paused,
			max_parallel_runs, soft_parallel_runs, max_verify_retries, max_escalations, max_failovers,
			autonomy_policy_json, daily_budget_usd, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(project_id) DO UPDATE SET mode=excluded.mode, preferred_adapter=excluded.preferred_adapter,
			dispatch_paused=excluded.dispatch_paused, max_parallel_runs=excluded.max_parallel_runs,
			soft_parallel_runs=excluded.soft_parallel_runs, max_verify_retries=excluded.max_verify_retries,
			max_escalations=excluded.max_escalations, max_failovers=excluded.max_failovers,
			autonomy_policy_json=excluded.autonomy_policy_json, daily_budget_usd=excluded.daily_budget_usd,
			updated_at=excluded.updated_at WHERE dispatch_settings.owner_id = excluded.owner_id`,
			p.ID, tx.userID, ds.Mode, ds.PreferredAdapter, boolInt(ds.DispatchPaused), ds.MaxParallelRuns, ds.SoftParallelRuns,
			ds.MaxVerifyRetries, ds.MaxEscalations, ds.MaxFailovers, policy, ds.DailyBudgetUSD, now)
		if err != nil {
			return err
		}
		out, err = getDispatchSettingsTx(ctx, tx, p)
		return err
	})
	return out, err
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

// DefaultModelProfiles are the seeded cloud tiers (PTM-263: cloud small/fast first). They are
// data, not routing logic: the user edits, disables or adds profiles (other providers, local
// models in PTM-266) through the registry without recompiling ptm.
var DefaultModelProfiles = []model.ModelProfile{
	{Tier: model.TierFast, Provider: "claude", ModelSlug: "claude-haiku-5-5", Priority: 10, CostWeight: 1},
	{Tier: model.TierStandard, Provider: "claude", ModelSlug: "claude-sonnet-5-5", Priority: 10, CostWeight: 3},
	{Tier: model.TierStrong, Provider: "claude", ModelSlug: "claude-opus-5-5", Priority: 10, CostWeight: 5},
}

// EnsureDefaultModelProfiles seeds DefaultModelProfiles for the user. Idempotent: a seeded
// profile the user deleted stays disabled and is not brought back.
func (s *Store) EnsureDefaultModelProfiles(ctx context.Context) error {
	return s.withTx(ctx, func(tx *Tx) error { return seedModelProfilesTx(ctx, tx) })
}

func seedModelProfilesTx(ctx context.Context, tx *Tx) error {
	now := nowUTC()
	for _, p := range DefaultModelProfiles {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO model_profiles(owner_id, project_id, tier, provider, model_slug,
			options_json, locality, priority, cost_weight, capabilities_json, enabled, source, created_at, updated_at)
			VALUES (?, NULL, ?, ?, ?, '{}', 'cloud', ?, ?, '{}', 1, 'default', ?, ?)`,
			tx.userID, p.Tier, p.Provider, p.ModelSlug, p.Priority, p.CostWeight, now, now); err != nil {
			return err
		}
	}
	return nil
}

const modelProfileCols = `mp.id, COALESCE(p.key, ''), mp.tier, mp.provider, mp.model_slug, mp.options_json, mp.locality,
	mp.priority, mp.cost_weight, mp.capabilities_json, mp.machine_filter, mp.enabled, mp.source, mp.created_at, mp.updated_at`

func scanModelProfile(r rowScanner) (model.ModelProfile, error) {
	var m model.ModelProfile
	var opts, caps string
	var enabled int
	err := r.Scan(&m.ID, &m.ProjectKey, &m.Tier, &m.Provider, &m.ModelSlug, &opts, &m.Locality,
		&m.Priority, &m.CostWeight, &caps, &m.MachineFilter, &enabled, &m.Source, &m.CreatedAt, &m.UpdatedAt)
	m.Options, m.Capabilities, m.Enabled = json.RawMessage(opts), json.RawMessage(caps), enabled != 0
	return m, err
}

// ModelProfileFilter narrows ListModelProfiles.
type ModelProfileFilter struct {
	ProjectKey  string // "" = global profiles only; otherwise the project's plus global ones
	Tier        string
	EnabledOnly bool
}

// ListModelProfiles returns profiles in routing order (project overrides first, then
// priority, then cost). It seeds the defaults on first use.
func (s *Store) ListModelProfiles(ctx context.Context, f ModelProfileFilter) ([]model.ModelProfile, error) {
	var out []model.ModelProfile
	err := s.withTx(ctx, func(tx *Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_profiles WHERE owner_id = ? AND source = 'default'`, tx.userID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if err := seedModelProfilesTx(ctx, tx); err != nil {
				return err
			}
		}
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
		if f.Tier != "" {
			if !validTier(f.Tier, false) {
				return validationErr("tier must be fast, standard or strong")
			}
			q += ` AND mp.tier = ?`
			args = append(args, f.Tier)
		}
		if f.EnabledOnly {
			q += ` AND mp.enabled = 1`
		}
		q += ` ORDER BY mp.project_id IS NULL, mp.priority, mp.cost_weight, mp.id`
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
		m.Tier, m.Provider, m.ModelSlug = strings.TrimSpace(m.Tier), strings.ToLower(cleanName(m.Provider, 64)), cleanName(m.ModelSlug, 128)
		if !validTier(m.Tier, false) {
			return validationErr("tier must be fast, standard or strong")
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
		if m.CostWeight < 0 {
			return validationErr("cost_weight cannot be negative")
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
			res, err := tx.ExecContext(ctx, `INSERT INTO model_profiles(owner_id, project_id, tier, provider, model_slug, options_json,
				locality, priority, cost_weight, capabilities_json, machine_filter, enabled, source, created_at, updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?, 'user', ?, ?)`,
				tx.userID, projectID, m.Tier, m.Provider, m.ModelSlug, opts, m.Locality, m.Priority, m.CostWeight, caps,
				cleanName(m.MachineFilter, 128), boolInt(m.Enabled), now, now)
			if err != nil {
				if strings.Contains(err.Error(), "UNIQUE") {
					return model.NewAppError(model.ErrCodeConflict, "a profile for this tier, provider and model already exists", "Update it by id instead.")
				}
				return err
			}
			id, _ = res.LastInsertId()
		} else {
			res, err := tx.ExecContext(ctx, `UPDATE model_profiles SET project_id=?, tier=?, provider=?, model_slug=?, options_json=?,
				locality=?, priority=?, cost_weight=?, capabilities_json=?, machine_filter=?, enabled=?, updated_at=?
				WHERE id = ? AND owner_id = ?`,
				projectID, m.Tier, m.Provider, m.ModelSlug, opts, m.Locality, m.Priority, m.CostWeight, caps,
				cleanName(m.MachineFilter, 128), boolInt(m.Enabled), now, id, tx.userID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return notFoundErr(fmt.Sprintf("model profile %d not found", id))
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
		_, err = tx.ExecContext(ctx, `DELETE FROM model_profiles WHERE id = ? AND owner_id = ?`, id, tx.userID)
		return err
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
	provider = strings.ToLower(cleanName(provider, 64))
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
	ok, until := true, ""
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
			if h.CooldownUntil > until {
				until = h.CooldownUntil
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

// ListMachineCapabilities returns the user's machines, most recently reported first.
func (s *Store) ListMachineCapabilities(ctx context.Context) ([]model.MachineCapabilities, error) {
	var out []model.MachineCapabilities
	err := s.withReadTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT machine, os, arch, adapters_json, providers_json, repos_json, max_concurrency,
			dispatch_enabled, updated_at FROM machine_capabilities WHERE owner_id = ? ORDER BY updated_at DESC, machine`, tx.userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m model.MachineCapabilities
			var a, p, r string
			var en int
			if err := rows.Scan(&m.Machine, &m.OS, &m.Arch, &a, &p, &r, &m.MaxConcurrency, &en, &m.UpdatedAt); err != nil {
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
	r.machine, r.adapter, r.provider, r.model, r.model_tier, r.options_json, r.parent_branch, r.task_branch, r.worktree_path,
	r.thread_id, r.thread_url, r.agent_name, r.state, r.risk_level, COALESCE(a.key, ''), r.verify_attempts, r.status_note,
	r.summary, r.error_code, r.created_at, r.updated_at, r.started_at, r.finished_at`

const dispatchRunFrom = ` FROM dispatch_runs r JOIN projects p ON p.id = r.project_id JOIN tasks t ON t.id = r.task_id
	LEFT JOIN tasks a ON a.id = r.approval_task_id`

func scanDispatchRun(row rowScanner) (model.DispatchRun, error) {
	var r model.DispatchRun
	var parent, failover sql.NullInt64
	var opts string
	err := row.Scan(&r.ID, &r.ProjectKey, &r.TaskKey, &r.TaskID, &parent, &failover, &r.AttemptNum, &r.ExecutionMode,
		&r.Machine, &r.Adapter, &r.Provider, &r.Model, &r.ModelTier, &opts, &r.ParentBranch, &r.TaskBranch, &r.WorktreePath,
		&r.ThreadID, &r.ThreadURL, &r.AgentName, &r.State, &r.RiskLevel, &r.ApprovalTaskKey, &r.VerifyAttempts, &r.StatusNote,
		&r.Summary, &r.ErrorCode, &r.CreatedAt, &r.UpdatedAt, &r.StartedAt, &r.FinishedAt)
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
		if in.ExecutionMode == "" {
			in.ExecutionMode = model.ExecSingleAgent
		}
		switch in.ExecutionMode {
		case model.ExecScript, model.ExecSingleAgent, model.ExecMultiAgent:
		default:
			return validationErr("execution_mode must be script, single_agent or multi_agent")
		}
		if in.ModelTier == "" {
			in.ModelTier = model.TierStandard
			if in.ExecutionMode == model.ExecScript {
				in.ModelTier = model.TierZero
			}
		}
		if !validTier(in.ModelTier, true) {
			return validationErr("model_tier must be zero, fast, standard or strong")
		}
		if in.RiskLevel == "" {
			in.RiskLevel = model.RiskR1
		}
		if !validRisk(in.RiskLevel) {
			return validationErr("risk_level must be R0, R1, R2 or R3")
		}
		if in.State == "" {
			in.State = model.RunQueued
		}
		if in.State != model.RunQueued && in.State != model.RunAwaitingApproval {
			return validationErr("a new run starts queued or awaiting_approval")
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
		now := nowUTC()
		res, err := tx.ExecContext(ctx, `INSERT INTO dispatch_runs(owner_id, project_id, task_id, parent_run_id, failover_from_run_id,
			attempt_num, execution_mode, machine, adapter, provider, model, model_tier, options_json, parent_branch, task_branch,
			agent_name, state, risk_level, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			tx.userID, t.ProjectID, t.ID, parent, failover, attempt, in.ExecutionMode, cleanName(in.Machine, 128),
			cleanName(in.Adapter, 32), cleanProvider(in.Provider), cleanModel(in.Model), in.ModelTier, opts,
			cleanName(in.ParentBranch, 255), cleanName(in.TaskBranch, 255), cleanName(in.AgentName, 64), in.State, in.RiskLevel, now, now)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		out, err = getDispatchRunTx(ctx, tx, id)
		return err
	})
	return out, err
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

// DispatchRunFilter narrows ListDispatchRuns.
type DispatchRunFilter struct {
	ProjectKey string // "" = all the user's projects
	TaskKey    string
	Machine    string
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
		sets := []string{}
		args := []any{}
		set := func(col string, v any) { sets = append(sets, col+" = ?"); args = append(args, v) }
		now := nowUTC()
		if patch.ApprovalTaskKey != nil {
			if *patch.ApprovalTaskKey == "" {
				set("approval_task_id", nil)
			} else {
				at, err := resolveTaskTx(ctx, tx, r.ProjectKey, *patch.ApprovalTaskKey)
				if err != nil {
					return err
				}
				if at.OwnerRole != model.OwnerUser {
					return validationErr("approval task must be a for:user task")
				}
				set("approval_task_id", at.ID)
				r.ApprovalTaskKey = at.Key
			}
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
		if len(sets) > 0 {
			set("updated_at", now)
			args = append(args, id, tx.userID)
			if _, err := tx.ExecContext(ctx, `UPDATE dispatch_runs SET `+strings.Join(sets, ", ")+` WHERE id = ? AND owner_id = ?`, args...); err != nil {
				return err
			}
		}
		out, err = getDispatchRunTx(ctx, tx, id)
		return err
	})
	return out, err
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
		res := ""
		if len(strings.TrimSpace(string(result))) > 0 {
			if !json.Valid(result) {
				return validationErr("result must be JSON")
			}
			res = Redact(string(result))
			if len(res) > 64<<10 {
				return validationErr("result is larger than 64 KiB")
			}
		}
		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `UPDATE link_commands SET status = ?, result_json = ?, error = ?, duration_ms = ?, finished_at = ?
			WHERE id = ? AND owner_id = ?`, status, res, clipRunes(Redact(errText), 4000), durationMS, now, id, tx.userID); err != nil {
			return err
		}
		out, err = scanLinkCommand(tx.QueryRowContext(ctx, `SELECT `+linkCommandCols+` FROM link_commands WHERE id = ? AND owner_id = ?`, id, tx.userID))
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
