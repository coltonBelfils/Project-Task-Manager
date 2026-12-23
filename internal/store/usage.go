package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"

	"ptm/internal/model"
)

// maxUsageEntries bounds one report: a handful of models and efforts is normal.
const maxUsageEntries = 64

func validateUsage(usage []model.UsageDelta) error {
	if len(usage) > maxUsageEntries {
		return validationErr("too many usage entries")
	}
	for _, u := range usage {
		for _, v := range []int64{u.InputTokens, u.OutputTokens, u.CachedTokens, u.CacheWriteTokens, u.Requests} {
			if v < 0 {
				return validationErr("usage counts cannot be negative")
			}
		}
		if c := u.CostUSD; c != nil && (*c < 0 || math.IsNaN(*c) || math.IsInf(*c, 0)) {
			return validationErr("usage cost cannot be negative")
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
	run, err := agentRunTx(ctx, tx, a.ID)
	if err != nil {
		return nil, err
	}
	var task, attempt any
	if claims == 1 {
		task = taskID
		if hasTokens(usage) {
			id, err := claimedAttemptTx(ctx, tx, a, taskID, now)
			if err != nil {
				return nil, err
			}
			attempt = id
		}
	}
	day := now[:len("2006-01-02")]
	sum := &model.TelemetryDelta{}
	for _, u := range usage {
		prov := cleanProvider(u.Provider)
		if prov == "" {
			prov = cleanProvider(a.Provider)
		}
		mod, effort := cleanModel(u.Model), cleanEffort(u.Effort)
		if err := addModelUsageTx(ctx, tx, projectID, task, attempt, run, a.Name, day, prov, mod, effort, u, now); err != nil {
			return nil, err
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

// addModelUsageTx adds u's measured counts to its model_usage slot, creating the slot if needed.
func addModelUsageTx(ctx context.Context, tx *Tx, projectID int64, task, attempt, run any, agentName, day, prov, mod, effort string,
	u model.UsageDelta, now string) error {
	res, err := tx.ExecContext(ctx, `UPDATE model_usage SET input_tokens = input_tokens + ?, output_tokens = output_tokens + ?,
		cached_tokens = cached_tokens + ?, cache_write_tokens = cache_write_tokens + ?, requests = requests + ?, charge_usd = charge_usd + ?, updated_at = ?
		WHERE project_id = ? AND task_id IS ? AND agent_name = ? AND day = ? AND provider = ? AND model = ? AND effort = ?
		AND attempt_id IS ? AND dispatch_run_id IS ? AND reported = 0 AND (charge_usd IS NULL) = ?`,
		u.InputTokens, u.OutputTokens, u.CachedTokens, u.CacheWriteTokens, u.Requests, u.CostUSD, now,
		projectID, task, agentName, day, prov, mod, effort, attempt, run, u.CostUSD == nil)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO model_usage(project_id, task_id, agent_name, day, provider, model, effort,
		input_tokens, output_tokens, cached_tokens, cache_write_tokens, requests, charge_usd, attempt_id, dispatch_run_id, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		projectID, task, agentName, day, prov, mod, effort,
		u.InputTokens, u.OutputTokens, u.CachedTokens, u.CacheWriteTokens, u.Requests, u.CostUSD, attempt, run, now)
	return err
}

// measuredUsageTx is what the records of an attempt's model calls add up to.
func measuredUsageTx(ctx context.Context, tx *Tx, attemptID int64) (u model.UsageDelta, err error) {
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
		COALESCE(SUM(cached_tokens), 0), COALESCE(SUM(cache_write_tokens), 0)
		FROM model_usage WHERE attempt_id = ? AND reported = 0`, attemptID).
		Scan(&u.InputTokens, &u.OutputTokens, &u.CachedTokens, &u.CacheWriteTokens)
	return u, err
}

// balanceReportedUsageTx makes model_usage add up to an attempt's token totals after someone
// stated them (PTM-864): what the measured usage does not cover becomes the attempt's one
// reported row, under the attempt's own model. A total below what was measured is raised to it.
func balanceReportedUsageTx(ctx context.Context, tx *Tx, attemptID int64, now string) error {
	m, err := measuredUsageTx(ctx, tx, attemptID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_attempts SET input_tokens = MAX(input_tokens, ?), output_tokens = MAX(output_tokens, ?),
		cached_tokens = MAX(cached_tokens, ?), cache_write_tokens = MAX(cache_write_tokens, ?) WHERE id = ?`,
		m.InputTokens, m.OutputTokens, m.CachedTokens, m.CacheWriteTokens, attemptID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO model_usage(project_id, task_id, agent_name, day, provider, model, effort,
			input_tokens, output_tokens, cached_tokens, cache_write_tokens, attempt_id, dispatch_run_id, reported, updated_at)
		SELECT project_id, task_id, agent_name, ?, provider, model, effort,
			input_tokens - ?, output_tokens - ?, cached_tokens - ?, cache_write_tokens - ?, id, dispatch_run_id, 1, ?
		FROM task_attempts WHERE id = ?
		ON CONFLICT(attempt_id) WHERE reported = 1 DO UPDATE SET provider = excluded.provider, model = excluded.model,
			effort = excluded.effort, input_tokens = excluded.input_tokens, output_tokens = excluded.output_tokens,
			cached_tokens = excluded.cached_tokens, cache_write_tokens = excluded.cache_write_tokens, updated_at = excluded.updated_at`,
		now[:len("2006-01-02")], m.InputTokens, m.OutputTokens, m.CachedTokens, m.CacheWriteTokens, now, attemptID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM model_usage WHERE attempt_id = ? AND reported = 1
		AND input_tokens + output_tokens + cached_tokens + cache_write_tokens = 0`, attemptID)
	return err
}

func hasTokens(usage []model.UsageDelta) bool {
	for _, u := range usage {
		if u.InputTokens+u.OutputTokens+u.CachedTokens+u.CacheWriteTokens > 0 {
			return true
		}
	}
	return false
}

// claimedAttemptTx returns the open attempt on the agent's claimed task, opening one if needed.
func claimedAttemptTx(ctx context.Context, tx *Tx, a model.Agent, taskID int64, now string) (int64, error) {
	var claimedAt string
	if err := tx.QueryRowContext(ctx, `SELECT claimed_at FROM task_claims WHERE agent_id = ? AND task_id = ?`, a.ID, taskID).Scan(&claimedAt); err != nil {
		return 0, err
	}
	t, err := scanTaskByQuery(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.id = ?`, taskID)
	if err != nil {
		return 0, err
	}
	return ensureOpenAttemptTx(ctx, tx, t, &a, claimedAt, now)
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
		SUM(u.cached_tokens), SUM(u.cache_write_tokens), SUM(u.requests), SUM(u.charge_usd)
		FROM model_usage u JOIN projects p ON p.id = u.project_id `+where+`
		GROUP BY u.provider, u.model, u.effort, u.charge_usd IS NULL
		ORDER BY u.provider, u.model, u.effort, u.charge_usd IS NULL`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.UsageDelta
	for rows.Next() {
		var u model.UsageDelta
		if err := rows.Scan(&u.Provider, &u.Model, &u.Effort, &u.InputTokens, &u.OutputTokens,
			&u.CachedTokens, &u.CacheWriteTokens, &u.Requests, &u.CostUSD); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	book, err := priceBookTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	for i := range out {
		book.costUsage(&out[i])
	}
	return out, nil
}

// RecordDispatchRunUsage records the token usage a hookless run's worker reported through
// runner.inspect (PTM-438): an OpenAI-compatible API worker has no agent hooks to report it.
// usage is the run's running total; only its growth since the last snapshot stored on the run
// is added, to the run's task attempt (with the run's provider, model, effort and band) and to
// model_usage, so inspecting the same run again never counts its tokens twice.
func (s *Store) RecordDispatchRunUsage(ctx context.Context, runID int64, usage model.UsageDelta) error {
	return s.withTx(ctx, func(tx *Tx) error {
		run, err := getDispatchRunTx(ctx, tx, runID)
		if err != nil {
			return err
		}
		var projectID int64
		var prevJSON string
		if err := tx.QueryRowContext(ctx, `SELECT project_id, usage_json FROM dispatch_runs WHERE id = ?`, runID).Scan(&projectID, &prevJSON); err != nil {
			return err
		}
		var prev model.UsageDelta
		if prevJSON != "" {
			_ = json.Unmarshal([]byte(prevJSON), &prev) // an unreadable snapshot counts as none
		}
		grow := func(cur, old int64) int64 { return max(cur-old, 0) }
		delta := model.UsageDelta{
			InputTokens:      grow(usage.InputTokens, prev.InputTokens),
			OutputTokens:     grow(usage.OutputTokens, prev.OutputTokens),
			CachedTokens:     grow(usage.CachedTokens, prev.CachedTokens),
			CacheWriteTokens: grow(usage.CacheWriteTokens, prev.CacheWriteTokens),
			Requests:         grow(usage.Requests, prev.Requests),
		}
		if usage.CostUSD != nil {
			var old float64
			if prev.CostUSD != nil {
				old = *prev.CostUSD
			}
			if c := *usage.CostUSD - old; c > 0 && !math.IsNaN(c) && !math.IsInf(c, 0) {
				delta.CostUSD = &c
			}
		}
		if delta.InputTokens+delta.OutputTokens+delta.CachedTokens+delta.CacheWriteTokens+delta.Requests == 0 && delta.CostUSD == nil {
			return nil
		}
		// The snapshot keeps the highest count seen, so a stale lower report adds nothing.
		snap := usage
		snap.InputTokens = max(usage.InputTokens, prev.InputTokens)
		snap.OutputTokens = max(usage.OutputTokens, prev.OutputTokens)
		snap.CachedTokens = max(usage.CachedTokens, prev.CachedTokens)
		snap.CacheWriteTokens = max(usage.CacheWriteTokens, prev.CacheWriteTokens)
		snap.Requests = max(usage.Requests, prev.Requests)
		if prev.CostUSD != nil && (snap.CostUSD == nil || *snap.CostUSD < *prev.CostUSD) {
			snap.CostUSD = prev.CostUSD
		}
		raw, err := json.Marshal(snap)
		if err != nil {
			return err
		}
		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `UPDATE dispatch_runs SET usage_json = ? WHERE id = ?`, string(raw), runID); err != nil {
			return err
		}

		prov := cleanProvider(nonEmptyOr(usage.Provider, run.Provider))
		mod := cleanModel(nonEmptyOr(usage.Model, run.Model))
		effort := cleanEffort(nonEmptyOr(usage.Effort, run.Effort))
		// The run's attempt is the one its claim opened.
		var attempt any
		var attemptID int64
		err = tx.QueryRowContext(ctx, `SELECT id FROM task_attempts WHERE dispatch_run_id = ? ORDER BY id DESC LIMIT 1`, runID).Scan(&attemptID)
		switch {
		case err == nil:
			attempt = attemptID
			if _, err := tx.ExecContext(ctx, `UPDATE task_attempts
				SET provider = CASE WHEN ? != '' THEN ? ELSE provider END,
				    model = CASE WHEN ? != '' THEN ? ELSE model END,
				    effort = CASE WHEN ? != '' THEN ? ELSE effort END,
				    input_tokens = input_tokens + ?, output_tokens = output_tokens + ?,
				    cached_tokens = cached_tokens + ?, cache_write_tokens = cache_write_tokens + ?,
				    updated_at = ?
				WHERE id = ?`,
				prov, prov, mod, mod, effort, effort,
				delta.InputTokens, delta.OutputTokens, delta.CachedTokens, delta.CacheWriteTokens, now, attemptID); err != nil {
				return err
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		return addModelUsageTx(ctx, tx, projectID, run.TaskID, attempt, runID, run.AgentName, now[:len("2006-01-02")], prov, mod, effort, delta, now)
	})
}

// UsageOn totals the user's model usage on day (YYYY-MM-DD, UTC) per provider and model,
// across all their projects, for quota headroom (PTM-469): a free tier's daily limits belong
// to the user's key, not to one project. Only the token and request counts are filled in.
func (s *Store) UsageOn(ctx context.Context, day string) ([]model.UsageDelta, error) {
	var out []model.UsageDelta
	err := s.withReadTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT u.provider, u.model, SUM(u.input_tokens), SUM(u.output_tokens),
			SUM(u.cached_tokens), SUM(u.cache_write_tokens), SUM(u.requests)
			FROM model_usage u JOIN projects p ON p.id = u.project_id WHERE `+ownedBy+` AND u.day = ?
			GROUP BY u.provider, u.model ORDER BY u.provider, u.model`, tx.userID, day)
		if err != nil {
			return err
		}
		for rows.Next() {
			var u model.UsageDelta
			if err := rows.Scan(&u.Provider, &u.Model, &u.InputTokens, &u.OutputTokens,
				&u.CachedTokens, &u.CacheWriteTokens, &u.Requests); err != nil {
				_ = rows.Close()
				return err
			}
			out = append(out, u)
		}
		return errors.Join(rows.Err(), rows.Close())
	})
	return out, err
}
