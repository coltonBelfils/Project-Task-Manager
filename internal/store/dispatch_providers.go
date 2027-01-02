package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"ptm/internal/model"
)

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
	harnesses, err := jsonArray("harnesses", m.Harnesses)
	if err != nil {
		return m, err
	}
	if m.MaxConcurrency < 0 {
		return m, validationErr("max_concurrency cannot be negative")
	}
	m.OS, m.Arch = cleanName(m.OS, 32), cleanName(m.Arch, 32)
	m.UpdatedAt = nowUTC()
	err = s.withTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO machines(owner_id, name, os, arch, adapters_json, providers_json,
			repos_json, harnesses_json, max_concurrency, dispatch_enabled, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(owner_id, name) DO UPDATE SET os=excluded.os, arch=excluded.arch, adapters_json=excluded.adapters_json,
			providers_json=excluded.providers_json, repos_json=excluded.repos_json, harnesses_json=excluded.harnesses_json,
			max_concurrency=excluded.max_concurrency, dispatch_enabled=excluded.dispatch_enabled, updated_at=excluded.updated_at`,
			tx.userID, m.Machine, m.OS, m.Arch, adapters, providers, repos, harnesses, m.MaxConcurrency, boolInt(m.DispatchEnabled), m.UpdatedAt)
		return err
	})
	m.Adapters, m.Providers, m.Repos, m.Harnesses = json.RawMessage(adapters), json.RawMessage(providers), json.RawMessage(repos), json.RawMessage(harnesses)
	return m, err
}

// SetMachineDisconnected stores when machine's last ptm-link stream closed ("" = it is
// connected). A machine that never reported its capabilities is not known, and stays so.
func (s *Store) SetMachineDisconnected(ctx context.Context, machine, at string) error {
	return s.withTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE machines SET disconnected_at = ? WHERE owner_id = ? AND name = ?`,
			at, tx.userID, cleanName(machine, 128))
		return err
	})
}

// ListMachineCapabilities returns the user's machines, most recently reported first.
func (s *Store) ListMachineCapabilities(ctx context.Context) ([]model.MachineCapabilities, error) {
	var out []model.MachineCapabilities
	err := s.withReadTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT name, os, arch, adapters_json, providers_json, repos_json, harnesses_json, max_concurrency,
			dispatch_enabled, updated_at, disconnected_at FROM machines WHERE owner_id = ? ORDER BY updated_at DESC, name`, tx.userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m model.MachineCapabilities
			var a, p, r, h string
			var en int
			if err := rows.Scan(&m.Machine, &m.OS, &m.Arch, &a, &p, &r, &h, &m.MaxConcurrency, &en, &m.UpdatedAt, &m.DisconnectedAt); err != nil {
				return err
			}
			m.Adapters, m.Providers, m.Repos, m.Harnesses, m.DispatchEnabled = json.RawMessage(a), json.RawMessage(p), json.RawMessage(r), json.RawMessage(h), en != 0
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}

// UnconfiguredHarnessesForAddr returns the machine mapped to addr and any installed harnesses on
// it whose ptm MCP entry needs setup or repair. Returns nil if the address is unknown, has no
// machine, or the user declined ptm-link notices there.
func (s *Store) UnconfiguredHarnessesForAddr(ctx context.Context, addr string) (string, []model.MachineHarness, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", nil, nil
	}
	var machine string
	var issues []model.MachineHarness
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var declined string
		err := tx.QueryRowContext(ctx, `SELECT machine, declined_at FROM machine_addresses WHERE owner_id = ? AND addr = ?`,
			tx.userID, addr).Scan(&machine, &declined)
		if errors.Is(err, sql.ErrNoRows) || declined != "" || machine == "" {
			return nil
		}
		if err != nil {
			return err
		}
		var raw string
		err = tx.QueryRowContext(ctx, `SELECT harnesses_json FROM machines WHERE owner_id = ? AND name = ?`,
			tx.userID, machine).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var list []model.MachineHarness
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return nil
		}
		for _, h := range list {
			if !h.Installed || h.Status == "inherited" || h.Status == "not_installed" {
				continue
			}
			if h.Status != "ok" || strings.Contains(h.Detail, "out of sync") {
				issues = append(issues, h)
			}
		}
		return nil
	})
	if len(issues) == 0 {
		return "", nil, err
	}
	return machine, issues, err
}
