package store

import (
	"context"
	"strings"

	"ptm/internal/model"
)

// maxUsageEntries bounds one report: a handful of models and efforts is normal.
const maxUsageEntries = 64

func validateUsage(usage []model.UsageDelta) error {
	if len(usage) > maxUsageEntries {
		return model.NewAppError(model.ErrCodeValidation, "too many usage entries", "")
	}
	for _, u := range usage {
		for _, v := range []int64{u.InputTokens, u.OutputTokens, u.CachedTokens, u.CacheWriteTokens, u.Requests} {
			if v < 0 {
				return model.NewAppError(model.ErrCodeValidation, "usage counts cannot be negative", "")
			}
		}
	}
	return nil
}

// recordUsageTx adds an agent's token usage to model_usage, under its task when it holds
// exactly one. It returns the sum, for the task attempt, named after the first entry's
// model and effort (ptm-link lists the agent's own model before its helpers').
func recordUsageTx(ctx context.Context, tx *Tx, a model.Agent, usage []model.UsageDelta, now string) (*model.TelemetryDelta, error) {
	var projectID int64
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM agents WHERE id = ?`, a.ID).Scan(&projectID); err != nil {
		return nil, err
	}
	var claims int
	var taskID int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(task_id), 0) FROM task_claims WHERE agent_id = ?`, a.ID).Scan(&claims, &taskID); err != nil {
		return nil, err
	}
	var task any
	if claims == 1 {
		task = taskID
	}
	day := now[:len("2006-01-02")]
	sum := &model.TelemetryDelta{}
	for _, u := range usage {
		prov := cleanProvider(u.Provider)
		if prov == "" {
			prov = cleanProvider(a.Provider)
		}
		mod, effort := cleanModel(u.Model), cleanEffort(u.Effort)
		res, err := tx.ExecContext(ctx, `UPDATE model_usage SET input_tokens = input_tokens + ?, output_tokens = output_tokens + ?,
			cached_tokens = cached_tokens + ?, cache_write_tokens = cache_write_tokens + ?, requests = requests + ?, updated_at = ?
			WHERE project_id = ? AND task_id IS ? AND agent_name = ? AND day = ? AND provider = ? AND model = ? AND effort = ?`,
			u.InputTokens, u.OutputTokens, u.CachedTokens, u.CacheWriteTokens, u.Requests, now,
			projectID, task, a.Name, day, prov, mod, effort)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO model_usage(project_id, task_id, agent_name, day, provider, model, effort,
				input_tokens, output_tokens, cached_tokens, cache_write_tokens, requests, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				projectID, task, a.Name, day, prov, mod, effort,
				u.InputTokens, u.OutputTokens, u.CachedTokens, u.CacheWriteTokens, u.Requests, now); err != nil {
				return nil, err
			}
		}
		if sum.Model == "" {
			sum.Provider, sum.Model, sum.Effort = prov, mod, effort
		}
		sum.InputTokens += u.InputTokens
		sum.OutputTokens += u.OutputTokens
		sum.CachedTokens += u.CachedTokens
		sum.CacheWriteTokens += u.CacheWriteTokens
	}
	return sum, nil
}

// modelUsageTx totals model_usage per provider, model and effort for the user's project,
// or all their non-archived projects when projectID is 0.
func modelUsageTx(ctx context.Context, tx *Tx, projectID int64) ([]model.UsageDelta, error) {
	where, args := "WHERE "+ownedBy, []any{tx.userID}
	if projectID != 0 {
		where += " AND u.project_id = ?"
		args = append(args, projectID)
	} else {
		where += " AND p.archived = 0"
	}
	rows, err := tx.QueryContext(ctx, `SELECT u.provider, u.model, u.effort, SUM(u.input_tokens), SUM(u.output_tokens),
		SUM(u.cached_tokens), SUM(u.cache_write_tokens), SUM(u.requests)
		FROM model_usage u JOIN projects p ON p.id = u.project_id `+where+`
		GROUP BY u.provider, u.model, u.effort ORDER BY u.provider, u.model, u.effort`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.UsageDelta
	for rows.Next() {
		var u model.UsageDelta
		if err := rows.Scan(&u.Provider, &u.Model, &u.Effort, &u.InputTokens, &u.OutputTokens,
			&u.CachedTokens, &u.CacheWriteTokens, &u.Requests); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// cleanEffort normalizes a reasoning-effort label (low, medium, high, xhigh, ...).
func cleanEffort(s string) string {
	return clipRunes(strings.ToLower(cleanStatusNote(s)), 16)
}
