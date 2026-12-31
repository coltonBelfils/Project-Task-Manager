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
		max_verify_retries, max_escalations, max_failovers, autonomy_policy_json, daily_budget_usd, approve_from_expense,
		agent_approve_from_expense, agent_max_active_runs, agent_max_spawns_per_hour, agent_max_pending_approvals,
		consult_band, review_band_offset, allow_training_free_tiers, start_band_target, explore_rate, explore_daily_cap, dispatch_updated_at
		FROM project_settings WHERE project_id = ? AND dispatch_updated_at != ''`, p.ID).Scan(
		&ds.Mode, &ds.PreferredAdapter, &paused, &ds.MaxParallelRuns, &ds.SoftParallelRuns,
		&ds.MaxVerifyRetries, &ds.MaxEscalations, &ds.MaxFailovers, &policy, &ds.DailyBudgetUSD, &ds.ApproveFromExpense,
		&ds.AgentApproveFromExpense, &ds.AgentMaxActiveRuns, &ds.AgentMaxSpawnsPerHour, &ds.AgentMaxPendingApprovals,
		&ds.ConsultBand, &ds.ReviewBandOffset, &allowTraining, &ds.StartBandTarget, &ds.ExploreRate, &ds.ExploreDailyCap, &ds.UpdatedAt)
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
		rows, err := tx.QueryContext(ctx, `SELECT p.key FROM project_settings d JOIN projects p ON p.id = d.project_id
			WHERE `+ownedBy+` AND p.archived = 0 AND d.mode = ? AND d.dispatch_paused = 0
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
			{"agent_approve_from_expense", patch.AgentApproveFromExpense, &ds.AgentApproveFromExpense, model.ExpenseFree, model.ExpenseMax + 1},
			{"agent_max_active_runs", patch.AgentMaxActiveRuns, &ds.AgentMaxActiveRuns, 0, 100},
			{"agent_max_spawns_per_hour", patch.AgentMaxSpawnsPerHour, &ds.AgentMaxSpawnsPerHour, 0, 1000},
			{"agent_max_pending_approvals", patch.AgentMaxPendingApprovals, &ds.AgentMaxPendingApprovals, 0, 50},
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

// saveDispatchSettingsTx stores the dispatch half of a project's settings row.
func saveDispatchSettingsTx(ctx context.Context, tx *Tx, p model.Project, ds model.DispatchSettings) error {
	policy, err := jsonObject("autonomy_policy", ds.AutonomyPolicy)
	if err != nil {
		return err
	}
	now := nowUTC()
	_, err = tx.ExecContext(ctx, `INSERT INTO project_settings(project_id, mode, preferred_adapter, dispatch_paused,
			max_parallel_runs, soft_parallel_runs, max_verify_retries, max_escalations, max_failovers,
			autonomy_policy_json, daily_budget_usd, approve_from_expense,
			agent_approve_from_expense, agent_max_active_runs, agent_max_spawns_per_hour, agent_max_pending_approvals,
			consult_band, review_band_offset, allow_training_free_tiers, start_band_target, explore_rate, explore_daily_cap, dispatch_updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(project_id) DO UPDATE SET mode=excluded.mode, preferred_adapter=excluded.preferred_adapter,
			dispatch_paused=excluded.dispatch_paused, max_parallel_runs=excluded.max_parallel_runs,
			soft_parallel_runs=excluded.soft_parallel_runs, max_verify_retries=excluded.max_verify_retries,
			max_escalations=excluded.max_escalations, max_failovers=excluded.max_failovers,
			autonomy_policy_json=excluded.autonomy_policy_json, daily_budget_usd=excluded.daily_budget_usd,
			approve_from_expense=excluded.approve_from_expense,
			agent_approve_from_expense=excluded.agent_approve_from_expense, agent_max_active_runs=excluded.agent_max_active_runs,
			agent_max_spawns_per_hour=excluded.agent_max_spawns_per_hour, agent_max_pending_approvals=excluded.agent_max_pending_approvals,
			consult_band=excluded.consult_band, review_band_offset=excluded.review_band_offset,
			allow_training_free_tiers=excluded.allow_training_free_tiers, start_band_target=excluded.start_band_target,
			explore_rate=excluded.explore_rate, explore_daily_cap=excluded.explore_daily_cap, dispatch_updated_at=excluded.dispatch_updated_at`,
		p.ID, ds.Mode, ds.PreferredAdapter, boolInt(ds.DispatchPaused), ds.MaxParallelRuns, ds.SoftParallelRuns,
		ds.MaxVerifyRetries, ds.MaxEscalations, ds.MaxFailovers, policy, ds.DailyBudgetUSD, ds.ApproveFromExpense,
		ds.AgentApproveFromExpense, ds.AgentMaxActiveRuns, ds.AgentMaxSpawnsPerHour, ds.AgentMaxPendingApprovals,
		ds.ConsultBand, ds.ReviewBandOffset, boolInt(ds.AllowTrainingFreeTiers), ds.StartBandTarget, ds.ExploreRate, ds.ExploreDailyCap, now)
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
