package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"ptm/internal/model"
)

const taskAttemptSelectCols = `
	ta.id, ta.task_id, COALESCE(t.key, ''), ta.project_id, ta.attempt_num,
	ta.agent_name, ta.provider, ta.model, ta.task_difficulty, ta.outcome,
	ta.started_at, COALESCE(ta.ended_at, ''), ta.duration_ms,
	ta.input_tokens, ta.output_tokens, ta.cached_tokens, ta.cache_write_tokens, ta.effort,
	ta.band, ta.dispatch_run_id,
	ta.verify_attempts, ta.verify_passed, ta.escalated, ta.escalation_reason,
	ta.created_at, ta.updated_at
`

func clipRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes])
	}
	return s
}

func cleanProvider(s string) string {
	return clipRunes(strings.ToLower(cleanStatusNote(s)), 64)
}

func cleanModel(s string) string {
	return clipRunes(cleanStatusNote(s), 128)
}

func cleanEscalationReason(s string) string {
	return cleanStatusNote(s)
}

func validateNonNegativeInt64(name string, v int64) error {
	if v < 0 {
		return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s cannot be negative", name), "")
	}
	return nil
}

func validateTelemetryInput(in *model.TelemetryInput) error {
	if in == nil {
		return nil
	}
	for _, c := range []struct {
		name string
		ptr  *int64
	}{
		{"duration_ms", in.DurationMs},
		{"input_tokens", in.InputTokens},
		{"output_tokens", in.OutputTokens},
		{"cached_tokens", in.CachedTokens},
		{"cache_write_tokens", in.CacheWriteTokens},
	} {
		if c.ptr != nil {
			if err := validateNonNegativeInt64(c.name, *c.ptr); err != nil {
				return err
			}
		}
	}
	if in.VerifyAttempts != nil && *in.VerifyAttempts < 0 {
		return model.NewAppError(model.ErrCodeValidation, "verify_attempts cannot be negative", "")
	}
	return nil
}

func validateTelemetryDelta(in *model.TelemetryDelta) error {
	if in == nil {
		return nil
	}
	for _, c := range []struct {
		name string
		val  int64
	}{
		{"duration_ms", in.DurationMs},
		{"input_tokens", in.InputTokens},
		{"output_tokens", in.OutputTokens},
		{"cached_tokens", in.CachedTokens},
		{"cache_write_tokens", in.CacheWriteTokens},
	} {
		if err := validateNonNegativeInt64(c.name, c.val); err != nil {
			return err
		}
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func elapsedMs(startedAt, endedAt string) int64 {
	if startedAt == "" || endedAt == "" || startedAt == endedAt {
		return 0
	}
	st, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		return 0
	}
	et, err := time.Parse(time.RFC3339Nano, endedAt)
	if err != nil {
		return 0
	}
	ms := et.Sub(st).Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

func scanTaskAttempt(sc rowScanner) (model.TaskAttempt, error) {
	var a model.TaskAttempt
	var diffStr string
	var verifyPassed sql.NullInt64
	var escalated int
	var band, runID sql.NullInt64
	err := sc.Scan(
		&a.ID, &a.TaskID, &a.TaskKey, &a.ProjectID, &a.AttemptNum,
		&a.AgentName, &a.Provider, &a.Model, &diffStr, &a.Outcome,
		&a.StartedAt, &a.EndedAt, &a.DurationMs,
		&a.InputTokens, &a.OutputTokens, &a.CachedTokens, &a.CacheWriteTokens, &a.Effort,
		&band, &runID,
		&a.VerifyAttempts, &verifyPassed, &escalated, &a.EscalationReason,
		&a.CreatedAt, &a.UpdatedAt,
	)
	if err != nil {
		return model.TaskAttempt{}, err
	}
	a.TaskDifficulty = model.Difficulty(diffStr)
	if verifyPassed.Valid {
		v := verifyPassed.Int64 != 0
		a.VerifyPassed = &v
	}
	a.Escalated = escalated != 0
	if band.Valid {
		b := int(band.Int64)
		a.Band = &b
	}
	if runID.Valid {
		id := runID.Int64
		a.DispatchRunID = &id
	}
	return a, nil
}

func queryTaskAttemptsTx(ctx context.Context, tx *Tx, query string, args ...any) ([]model.TaskAttempt, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.TaskAttempt{}
	for rows.Next() {
		a, err := scanTaskAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func agentByIDTx(ctx context.Context, tx *Tx, id int64) (model.Agent, error) {
	return scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents a JOIN projects p ON p.id = a.project_id
		WHERE a.owner_id = ? AND a.id = ?`, tx.userID, id))
}

func liveAgentFromCtxTx(ctx context.Context, tx *Tx) (*model.Agent, error) {
	name := AgentFrom(ctx)
	if name == "" {
		return nil, nil
	}
	a, err := agentByNameTx(ctx, tx, name)
	if err != nil {
		var appErr *model.AppError
		if errors.As(err, &appErr) && appErr.Code == model.ErrCodeNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &a, nil
}

// liveAgentByIDTx returns the agent with this id if it is still on the team (nil if id is 0,
// unknown, or the agent left).
func liveAgentByIDTx(ctx context.Context, tx *Tx, id int64) (*model.Agent, error) {
	if id == 0 {
		return nil, nil
	}
	a, err := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents a JOIN projects p ON p.id = a.project_id
		WHERE a.id = ? AND a.left_at IS NULL`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func agentMeta(agent *model.Agent) (agentID any, agentName, provider, mod string) {
	if agent == nil {
		return nil, "", "", ""
	}
	return nullID(agent.ID), agent.Name, cleanProvider(agent.Provider), cleanModel(agent.Model)
}

func nextAttemptNumTx(ctx context.Context, tx *Tx, taskID int64) (int, error) {
	var next int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(attempt_num), 0) + 1 FROM task_attempts WHERE task_id = ?`, taskID).Scan(&next); err != nil {
		return 0, err
	}
	return next, nil
}

func openAttemptWithStartTx(ctx context.Context, tx *Tx, t model.Task, agent *model.Agent, startedAt, now string) (int64, error) {
	num, err := nextAttemptNumTx(ctx, tx, t.ID)
	if err != nil {
		return 0, err
	}
	agentID, agentName, provider, mod := agentMeta(agent)
	res, err := tx.ExecContext(ctx, `
		INSERT INTO task_attempts(
			task_id, project_id, attempt_num, agent_id, agent_name, provider, model,
			task_difficulty, outcome, started_at, ended_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)
	`, t.ID, t.ProjectID, num, agentID, agentName, provider, mod,
		string(t.Difficulty), model.AttemptInProgress, nonEmptyOr(startedAt, now), now, now)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	if err := stampDispatchRunOnAttemptsTx(ctx, tx, t.ID, agentName); err != nil {
		return 0, err
	}
	return id, nil
}

// stampDispatchRunOnAttemptsTx records the band, effort and id of the dispatch run that
// agentName works for on that agent's open, unstamped attempts on the task (PTM-329). The
// orchestrator pre-claims a task before it creates the run, and an approved run claims it
// after, so this runs both when an attempt opens and when a run is created. Agents that no
// active worker run names, such as hand-run sessions, are left alone.
func stampDispatchRunOnAttemptsTx(ctx context.Context, tx *Tx, taskID int64, agentName string) error {
	if strings.TrimSpace(agentName) == "" {
		return nil
	}
	var runID int64
	var band int
	var effort string
	err := tx.QueryRowContext(ctx, `
		SELECT id, band, effort FROM dispatch_runs
		WHERE task_id = ? AND role = 'worker' AND agent_name = ? COLLATE NOCASE
		  AND state NOT IN ('succeeded', 'failed', 'cancelled')
		ORDER BY id DESC LIMIT 1
	`, taskID, agentName).Scan(&runID, &band, &effort)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE task_attempts
		SET band = ?, dispatch_run_id = ?,
		    effort = CASE WHEN effort = '' THEN ? ELSE effort END,
		    updated_at = ?
		WHERE task_id = ? AND ended_at IS NULL AND dispatch_run_id IS NULL
		  AND agent_name = ? COLLATE NOCASE
	`, band, runID, effort, nowUTC(), taskID, agentName)
	return err
}

func openAttemptTx(ctx context.Context, tx *Tx, t model.Task, agent *model.Agent, now string) error {
	_, err := openAttemptWithStartTx(ctx, tx, t, agent, now, now)
	return err
}

func ensureOpenAttemptTx(ctx context.Context, tx *Tx, t model.Task, agent *model.Agent, startedAtFallback, now string) (int64, error) {
	var id int64
	var curAgentID sql.NullInt64
	var curAgentName, curProvider, curModel string
	err := tx.QueryRowContext(ctx, `
		SELECT id, agent_id, agent_name, provider, model
		FROM task_attempts
		WHERE task_id = ? AND ended_at IS NULL
		ORDER BY attempt_num DESC LIMIT 1
	`, t.ID).Scan(&id, &curAgentID, &curAgentName, &curProvider, &curModel)
	if errors.Is(err, sql.ErrNoRows) {
		return openAttemptWithStartTx(ctx, tx, t, agent, nonEmptyOr(startedAtFallback, now), now)
	}
	if err != nil {
		return 0, err
	}
	if agent != nil {
		agentID, agentName, provider, mod := agentMeta(agent)
		needAgentID := !curAgentID.Valid && agentID != nil
		needName := curAgentName == "" && agentName != ""
		needProv := curProvider == "" && provider != ""
		needMod := curModel == "" && mod != ""
		if needAgentID || needName || needProv || needMod {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_attempts
				SET agent_id = COALESCE(agent_id, ?),
				    agent_name = COALESCE(NULLIF(agent_name, ''), ?),
				    provider = COALESCE(NULLIF(provider, ''), ?),
				    model = COALESCE(NULLIF(model, ''), ?),
				    updated_at = ?
				WHERE id = ?
			`, agentID, agentName, provider, mod, now, id); err != nil {
				return 0, err
			}
		}
	}
	return id, nil
}

// closeOpenAttemptsTx ends the task's open attempts with outcome. Releasing an attempt already
// marked escalated (a worker's or the orchestrator's escalation, PTM-440) closes it as escalated,
// so the hand-off to the next run does not hide the failure from band calibration.
func closeOpenAttemptsTx(ctx context.Context, tx *Tx, taskID int64, outcome, now string) (int, error) {
	type openRow struct {
		id         int64
		startedAt  string
		durationMs int64
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, started_at, duration_ms
		FROM task_attempts
		WHERE task_id = ? AND ended_at IS NULL
		ORDER BY attempt_num ASC
	`, taskID)
	if err != nil {
		return 0, err
	}
	var open []openRow
	for rows.Next() {
		var r openRow
		if err := rows.Scan(&r.id, &r.startedAt, &r.durationMs); err != nil {
			_ = rows.Close()
			return 0, err
		}
		open = append(open, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	for _, r := range open {
		dur := r.durationMs
		if dur == 0 {
			dur = elapsedMs(r.startedAt, now)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_attempts
			SET outcome = CASE WHEN ? = 'released' AND escalated = 1 THEN 'escalated' ELSE ? END,
			    ended_at = ?,
			    duration_ms = ?,
			    escalated = CASE WHEN ? = 'escalated' THEN 1 ELSE escalated END,
			    updated_at = ?
			WHERE id = ?
		`, outcome, outcome, now, dur, outcome, now, r.id); err != nil {
			return 0, err
		}
	}
	return len(open), nil
}

func insertClosedAttemptTx(ctx context.Context, tx *Tx, t model.Task, agent *model.Agent, outcome, startedAt, endedAt, now string) (int64, error) {
	num, err := nextAttemptNumTx(ctx, tx, t.ID)
	if err != nil {
		return 0, err
	}
	started := nonEmptyOr(startedAt, now)
	ended := nonEmptyOr(endedAt, now)
	dur := elapsedMs(started, ended)
	escalated := boolToInt(outcome == model.AttemptEscalated)
	agentID, agentName, provider, mod := agentMeta(agent)
	res, err := tx.ExecContext(ctx, `
		INSERT INTO task_attempts(
			task_id, project_id, attempt_num, agent_id, agent_name, provider, model,
			task_difficulty, outcome, started_at, ended_at, duration_ms, escalated,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, t.ID, t.ProjectID, num, agentID, agentName, provider, mod,
		string(t.Difficulty), outcome, started, ended, dur, escalated, now, now)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	return id, nil
}

func applyAgentTelemetryDeltaTx(ctx context.Context, tx *Tx, a model.Agent, modelIn string, delta *model.TelemetryDelta, now string) error {
	cleanMod := cleanModel(modelIn)
	prov := cleanProvider(a.Provider)
	if delta != nil {
		if p := cleanProvider(delta.Provider); p != "" {
			prov = p
		}
		if cleanMod == "" {
			cleanMod = cleanModel(delta.Model)
		}
	}
	if cleanMod != "" || prov != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_attempts
			SET model = CASE WHEN ? != '' THEN ? ELSE model END,
			    provider = CASE WHEN provider = '' AND ? != '' THEN ? ELSE provider END,
			    updated_at = ?
			WHERE agent_id = ? AND ended_at IS NULL
		`, cleanMod, cleanMod, prov, prov, now, a.ID); err != nil {
			return err
		}
	}
	if delta == nil || (delta.DurationMs == 0 && delta.InputTokens == 0 && delta.OutputTokens == 0 && delta.CachedTokens == 0 && delta.CacheWriteTokens == 0) {
		return nil
	}

	type claimRow struct {
		taskID    int64
		claimedAt string
	}
	rows, err := tx.QueryContext(ctx, `SELECT task_id, claimed_at FROM task_claims WHERE agent_id = ? ORDER BY claimed_at ASC, task_id ASC`, a.ID)
	if err != nil {
		return err
	}
	var claims []claimRow
	for rows.Next() {
		var c claimRow
		if err := rows.Scan(&c.taskID, &c.claimedAt); err != nil {
			_ = rows.Close()
			return err
		}
		claims = append(claims, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	// Only attribute hook token/duration deltas when the agent holds a single task claim,
	// avoiding double-counting across concurrent claims.
	if len(claims) != 1 {
		return nil
	}

	t, err := scanTaskByQuery(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.id = ?`, claims[0].taskID)
	if err != nil {
		return err
	}
	attemptID, err := ensureOpenAttemptTx(ctx, tx, t, &a, claims[0].claimedAt, now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE task_attempts
		SET provider = CASE WHEN ? != '' THEN ? ELSE provider END,
		    model = CASE WHEN ? != '' THEN ? ELSE model END,
		    duration_ms = duration_ms + ?,
		    input_tokens = input_tokens + ?,
		    output_tokens = output_tokens + ?,
		    cached_tokens = cached_tokens + ?,
		    cache_write_tokens = cache_write_tokens + ?,
		    effort = CASE WHEN ? != '' THEN ? ELSE effort END,
		    updated_at = ?
		WHERE id = ?
	`, prov, prov, cleanMod, cleanMod, delta.DurationMs, delta.InputTokens, delta.OutputTokens, delta.CachedTokens,
		delta.CacheWriteTokens, delta.Effort, delta.Effort, now, attemptID)
	return err
}

func loadTaskTelemetrySummaryTx(ctx context.Context, tx *Tx, taskID int64) (*model.TaskTelemetrySummary, error) {
	attempts, err := queryTaskAttemptsTx(ctx, tx, `
		SELECT `+taskAttemptSelectCols+`
		FROM task_attempts ta
		LEFT JOIN tasks t ON t.id = ta.task_id
		WHERE ta.task_id = ?
		ORDER BY ta.attempt_num ASC
	`, taskID)
	if err != nil {
		return nil, err
	}
	if len(attempts) == 0 {
		return nil, nil
	}
	sum := &model.TaskTelemetrySummary{
		AttemptCount: len(attempts),
		RetryCount:   len(attempts) - 1,
	}
	for _, a := range attempts {
		if a.Outcome == model.AttemptReleased {
			sum.ReleaseCount++
		}
		if a.Escalated || a.Outcome == model.AttemptEscalated {
			sum.EscalationCount++
		}
		sum.TotalDurationMs += a.DurationMs
		sum.TotalInputTokens += a.InputTokens
		sum.TotalOutputTokens += a.OutputTokens
		sum.TotalCachedTokens += a.CachedTokens
		sum.TotalCacheWrite += a.CacheWriteTokens
		sum.TotalVerifyAttempts += a.VerifyAttempts
		if a.VerifyPassed != nil {
			v := *a.VerifyPassed
			sum.VerifyPassed = &v
		}
	}
	last := attempts[len(attempts)-1]
	sum.LatestProvider = last.Provider
	sum.LatestModel = last.Model
	sum.LatestOutcome = last.Outcome
	return sum, nil
}

// updateAttemptTelemetryTx merges in into the existing attempt cur: fields in sets replace
// cur's, and an attempt with no agent yet takes the calling agent.
func updateAttemptTelemetryTx(ctx context.Context, tx *Tx, cur model.TaskAttempt, ag *model.Agent, in model.TelemetryInput, now string) error {
	inProv := cleanProvider(in.Provider)
	inMod := cleanModel(in.Model)
	inReason := cleanEscalationReason(in.EscalationReason)
	inEffort := cleanEffort(in.Effort)
	prov := cur.Provider
	if inProv != "" {
		prov = inProv
	} else if prov == "" && ag != nil {
		prov = cleanProvider(ag.Provider)
	}
	mod := cur.Model
	if inMod != "" {
		mod = inMod
	} else if mod == "" && ag != nil {
		mod = cleanModel(ag.Model)
	}
	dur := cur.DurationMs
	if in.DurationMs != nil {
		dur = *in.DurationMs
	}
	inTok := cur.InputTokens
	if in.InputTokens != nil {
		inTok = *in.InputTokens
	}
	outTok := cur.OutputTokens
	if in.OutputTokens != nil {
		outTok = *in.OutputTokens
	}
	cachedTok := cur.CachedTokens
	if in.CachedTokens != nil {
		cachedTok = *in.CachedTokens
	}
	cacheWrite := cur.CacheWriteTokens
	if in.CacheWriteTokens != nil {
		cacheWrite = *in.CacheWriteTokens
	}
	effort := nonEmptyOr(inEffort, cur.Effort)
	verifyAtt := cur.VerifyAttempts
	if in.VerifyAttempts != nil {
		verifyAtt = *in.VerifyAttempts
	} else if in.VerifyPassed != nil && verifyAtt == 0 {
		verifyAtt = 1
	}
	var verifyPassedVal any
	if in.VerifyPassed != nil {
		verifyPassedVal = boolToInt(*in.VerifyPassed)
	} else if cur.VerifyPassed != nil {
		verifyPassedVal = boolToInt(*cur.VerifyPassed)
	}
	escalated := cur.Escalated
	if in.Escalated != nil {
		escalated = *in.Escalated
	}
	outcome := cur.Outcome
	if escalated && outcome == model.AttemptReleased {
		outcome = model.AttemptEscalated
	}
	reason := cur.EscalationReason
	if inReason != "" {
		reason = inReason
	}
	var agID any
	agName := cur.AgentName
	if ag != nil && agName == "" {
		agID = nullID(ag.ID)
		agName = ag.Name
	}
	if _, err := tx.ExecContext(ctx, `
			UPDATE task_attempts
			SET agent_id = COALESCE(agent_id, ?),
			    agent_name = COALESCE(NULLIF(agent_name, ''), ?),
			    provider = ?,
			    model = ?,
			    outcome = ?,
			    duration_ms = ?,
			    input_tokens = ?,
			    output_tokens = ?,
			    cached_tokens = ?,
			    cache_write_tokens = ?,
			    effort = ?,
			    verify_attempts = ?,
			    verify_passed = ?,
			    escalated = ?,
			    escalation_reason = ?,
			    updated_at = ?
			WHERE id = ?
		`, agID, agName, prov, mod, outcome, dur, inTok, outTok, cachedTok, cacheWrite, effort, verifyAtt, verifyPassedVal, boolToInt(escalated), reason, now, cur.ID); err != nil {
		return err
	}
	return nil
}

// insertAttemptTelemetryTx records in as the task's first attempt, its outcome taken from the
// task's status, and returns the attempt id.
func insertAttemptTelemetryTx(ctx context.Context, tx *Tx, t model.Task, ag *model.Agent, in model.TelemetryInput, now string) (int64, error) {
	inProv := cleanProvider(in.Provider)
	inMod := cleanModel(in.Model)
	inReason := cleanEscalationReason(in.EscalationReason)
	inEffort := cleanEffort(in.Effort)
	outcome := model.AttemptRecorded
	var endedAt any = now
	switch t.Status {
	case model.StatusInProgress:
		outcome = model.AttemptInProgress
		endedAt = nil
	case model.StatusDone:
		outcome = model.AttemptDone
	case model.StatusBlocked:
		outcome = model.AttemptBlocked
	case model.StatusCancelled:
		outcome = model.AttemptCancelled
	default:
		if in.Escalated != nil && *in.Escalated {
			outcome = model.AttemptEscalated
		}
	}
	agID, agName, agProv, agMod := agentMeta(ag)
	prov := nonEmptyOr(inProv, agProv)
	mod := nonEmptyOr(inMod, agMod)
	var dur, inTok, outTok, cachedTok, cacheWrite int64
	if in.CacheWriteTokens != nil {
		cacheWrite = *in.CacheWriteTokens
	}
	if in.DurationMs != nil {
		dur = *in.DurationMs
	}
	if in.InputTokens != nil {
		inTok = *in.InputTokens
	}
	if in.OutputTokens != nil {
		outTok = *in.OutputTokens
	}
	if in.CachedTokens != nil {
		cachedTok = *in.CachedTokens
	}
	verifyAtt := 0
	if in.VerifyAttempts != nil {
		verifyAtt = *in.VerifyAttempts
	} else if in.VerifyPassed != nil {
		verifyAtt = 1
	}
	var verifyPassedVal any
	if in.VerifyPassed != nil {
		verifyPassedVal = boolToInt(*in.VerifyPassed)
	}
	escalated := outcome == model.AttemptEscalated
	if in.Escalated != nil {
		escalated = *in.Escalated
	}
	res, err := tx.ExecContext(ctx, `
			INSERT INTO task_attempts(
				task_id, project_id, attempt_num, agent_id, agent_name, provider, model,
				task_difficulty, outcome, started_at, ended_at, duration_ms,
				input_tokens, output_tokens, cached_tokens, cache_write_tokens, effort,
				verify_attempts, verify_passed, escalated, escalation_reason,
				created_at, updated_at
			) VALUES (?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, t.ID, t.ProjectID, agID, agName, prov, mod,
		string(t.Difficulty), outcome, now, endedAt, dur,
		inTok, outTok, cachedTok, cacheWrite, inEffort, verifyAtt, verifyPassedVal, boolToInt(escalated), inReason,
		now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// RecordTaskTelemetry records or updates execution telemetry on a task's active or latest attempt.
func (s *Store) RecordTaskTelemetry(ctx context.Context, projectKey, ref string, in model.TelemetryInput) (model.TaskAttempt, error) {
	if in.Empty() {
		return model.TaskAttempt{}, model.NewAppError(model.ErrCodeValidation, "telemetry input cannot be empty", "Provide at least one telemetry field.")
	}
	if err := validateTelemetryInput(&in); err != nil {
		return model.TaskAttempt{}, err
	}

	var outID int64
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		ag, err := liveAgentFromCtxTx(ctx, tx)
		if err != nil {
			return err
		}

		now := nowUTC()
		inMod := cleanModel(in.Model)

		cur, err := scanTaskAttempt(tx.QueryRowContext(ctx, `
			SELECT `+taskAttemptSelectCols+`
			FROM task_attempts ta
			LEFT JOIN tasks t ON t.id = ta.task_id
			WHERE ta.task_id = ?
			ORDER BY (ta.ended_at IS NULL) DESC, ta.attempt_num DESC
			LIMIT 1
		`, t.ID))
		switch {
		case err == nil:
			if err := updateAttemptTelemetryTx(ctx, tx, cur, ag, in, now); err != nil {
				return err
			}
			outID = cur.ID

		case errors.Is(err, sql.ErrNoRows):
			if outID, err = insertAttemptTelemetryTx(ctx, tx, t, ag, in, now); err != nil {
				return err
			}

		default:
			return err
		}

		if ag != nil && inMod != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE agents SET model = ? WHERE id = ?`, inMod, ag.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return model.TaskAttempt{}, err
	}

	var attempt model.TaskAttempt
	err = s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		attempt, err = scanTaskAttempt(tx.QueryRowContext(ctx, `
			SELECT `+taskAttemptSelectCols+`
			FROM task_attempts ta
			LEFT JOIN tasks t ON t.id = ta.task_id
			WHERE ta.id = ?
		`, outID))
		if err != nil {
			return err
		}
		priced := []model.TaskAttempt{attempt}
		err = priceAttemptsTx(ctx, tx, priced)
		attempt = priced[0]
		return err
	})
	return attempt, err
}

// ListTaskAttempts returns all execution attempts for a task in chronological order.
func (s *Store) ListTaskAttempts(ctx context.Context, projectKey, ref string) ([]model.TaskAttempt, error) {
	var out []model.TaskAttempt
	err := s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		out, err = queryTaskAttemptsTx(ctx, tx, `
			SELECT `+taskAttemptSelectCols+`
			FROM task_attempts ta
			LEFT JOIN tasks t ON t.id = ta.task_id
			WHERE ta.task_id = ?
			ORDER BY ta.attempt_num ASC
		`, t.ID)
		if err != nil {
			return err
		}
		return priceAttemptsTx(ctx, tx, out)
	})
	return out, err
}

// GetTaskTelemetrySummary returns the aggregated attempt summary for a task, or nil when none exist.
func (s *Store) GetTaskTelemetrySummary(ctx context.Context, projectKey, ref string) (*model.TaskTelemetrySummary, error) {
	var out *model.TaskTelemetrySummary
	err := s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		out, err = loadTaskTelemetrySummaryTx(ctx, tx, t.ID)
		return err
	})
	return out, err
}

// ListProjectAttempts returns recent execution attempts for a project (or across all non-archived projects).
func (s *Store) ListProjectAttempts(ctx context.Context, projectKey string, allProjects bool, limit int) ([]model.TaskAttempt, error) {
	var out []model.TaskAttempt
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where := "WHERE " + ownedBy
		args := []any{tx.userID}
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			where += " AND ta.project_id = ?"
			args = append(args, p.ID)
		} else {
			where += " AND p.archived = 0"
		}
		q := `
			SELECT ` + taskAttemptSelectCols + `
			FROM task_attempts ta
			JOIN projects p ON p.id = ta.project_id
			LEFT JOIN tasks t ON t.id = ta.task_id
			` + where + `
			ORDER BY ta.started_at DESC, ta.id DESC
		`
		if limit > 0 {
			q += " LIMIT ?"
			args = append(args, limit)
		}
		var err error
		out, err = queryTaskAttemptsTx(ctx, tx, q, args...)
		if err != nil {
			return err
		}
		return priceAttemptsTx(ctx, tx, out)
	})
	return out, err
}

// RecordVerifyRun counts one harness verification run (ptm-link verify) on the task's current
// attempt: the open one, else the latest. It adds 1 to verify_attempts and sets verify_passed.
// With no attempt yet it records one, as RecordTaskTelemetry does.
func (s *Store) RecordVerifyRun(ctx context.Context, projectKey, ref string, passed bool) (*model.TaskTelemetrySummary, error) {
	return s.recordVerify(ctx, projectKey, ref, passed, false)
}

// RecordVerifyRecheck records a re-verification of work already verified, such as ptm-link's
// merge-time verify after the orchestrator's verify.run. When it passes and the current attempt's
// last verify run also passed, it changes nothing, so a run that passed first time keeps
// verify_attempts = 1 and calibration counts it as first-pass (PTM-439). Otherwise (it fails,
// the last run failed, or there was none) it counts as RecordVerifyRun does.
func (s *Store) RecordVerifyRecheck(ctx context.Context, projectKey, ref string, passed bool) (*model.TaskTelemetrySummary, error) {
	return s.recordVerify(ctx, projectKey, ref, passed, true)
}

func (s *Store) recordVerify(ctx context.Context, projectKey, ref string, passed, recheck bool) (*model.TaskTelemetrySummary, error) {
	inc := "verify_attempts + 1"
	if recheck && passed {
		inc = "CASE WHEN verify_attempts > 0 AND verify_passed = 1 THEN verify_attempts ELSE verify_attempts + 1 END"
	}
	updated := false
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE task_attempts
			SET verify_attempts = `+inc+`, verify_passed = ?, updated_at = ?
			WHERE id = (
				SELECT id FROM task_attempts WHERE task_id = ?
				ORDER BY (ended_at IS NULL) DESC, attempt_num DESC LIMIT 1
			)
		`, boolToInt(passed), nowUTC(), t.ID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		updated = n > 0
		return err
	})
	if err != nil {
		return nil, err
	}
	if !updated {
		one := 1
		if _, err := s.RecordTaskTelemetry(ctx, projectKey, ref, model.TelemetryInput{VerifyAttempts: &one, VerifyPassed: &passed}); err != nil {
			return nil, err
		}
	}
	return s.GetTaskTelemetrySummary(ctx, projectKey, ref)
}

// effAcc accumulates one EfficiencyStats group.
type effAcc struct {
	s      model.EfficiencyStats
	tasks  map[int64]bool
	closed int
}

func (a *effAcc) add(taskID int64, outcome string, open bool, a2 attemptMeasures) {
	if a.tasks == nil {
		a.tasks = map[int64]bool{}
	}
	s := &a.s
	s.Attempts++
	a.tasks[taskID] = true
	switch outcome {
	case model.AttemptDone:
		s.Done++
	case model.AttemptReleased:
		s.Releases++
	}
	if !open {
		a.closed++
	}
	if a2.escalated {
		s.Escalated++
	}
	if a2.verifyAttempts > 0 {
		s.Verified++
		if a2.verifyAttempts == 1 && a2.verifyPassed {
			s.FirstPass++
		}
	}
	s.DurationMs += a2.duration
	s.InputTokens += a2.in
	s.OutputTokens += a2.out
	s.CachedTokens += a2.cached
}

func (a *effAcc) stats() model.EfficiencyStats {
	s := a.s
	s.Tasks = len(a.tasks)
	s.Retries = s.Attempts - s.Tasks
	rate := func(n, d int) *float64 {
		if d == 0 {
			return nil
		}
		r := float64(int(float64(n)/float64(d)*1000+0.5)) / 1000
		return &r
	}
	s.FirstPassRate = rate(s.FirstPass, s.Verified)
	s.DoneRate = rate(s.Done, a.closed)
	if s.Done > 0 {
		s.TokensPerDone = (s.InputTokens + s.OutputTokens) / int64(s.Done)
	}
	return s
}

type attemptMeasures struct {
	duration, in, out, cached int64
	verifyAttempts            int
	verifyPassed, escalated   bool
}

// EfficiencyReport aggregates task attempt telemetry for a project (or all non-archived
// projects) by task difficulty and provider/model: first-pass verification rate, retries,
// releases, escalations, and token and duration totals.
func (s *Store) EfficiencyReport(ctx context.Context, projectKey string, allProjects bool) (model.EfficiencyReport, error) {
	type key struct {
		diff                    model.Difficulty
		provider, model, effort string
		band                    int // -1 = not dispatched
	}
	total := &effAcc{}
	var usage []model.UsageDelta
	groups := map[key]*effAcc{}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where := "WHERE " + ownedBy
		args := []any{tx.userID}
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			where += " AND ta.project_id = ?"
			args = append(args, p.ID)
		} else {
			where += " AND p.archived = 0"
		}
		var projectID int64
		if !allProjects {
			projectID = args[len(args)-1].(int64)
		}
		var err error
		if usage, err = modelUsageTx(ctx, tx, projectID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT ta.task_id, ta.task_difficulty, ta.provider, ta.model, ta.effort, COALESCE(ta.band, -1), ta.outcome, ta.ended_at IS NULL,
			       ta.duration_ms, ta.input_tokens, ta.output_tokens, ta.cached_tokens,
			       ta.verify_attempts, COALESCE(ta.verify_passed, 0), ta.escalated
			FROM task_attempts ta
			JOIN projects p ON p.id = ta.project_id
			`+where, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				taskID                 int64
				diff, prov, mod, outc  string
				effort                 string
				band                   int
				open, passed, escalate int
				m                      attemptMeasures
			)
			if err := rows.Scan(&taskID, &diff, &prov, &mod, &effort, &band, &outc, &open, &m.duration, &m.in, &m.out, &m.cached,
				&m.verifyAttempts, &passed, &escalate); err != nil {
				return err
			}
			m.verifyPassed, m.escalated = passed != 0, escalate != 0
			k := key{model.Difficulty(diff), prov, mod, effort, band}
			g := groups[k]
			if g == nil {
				g = &effAcc{}
				groups[k] = g
			}
			g.add(taskID, outc, open != 0, m)
			total.add(taskID, outc, open != 0, m)
		}
		return rows.Err()
	})
	if err != nil {
		return model.EfficiencyReport{}, err
	}
	rep := model.EfficiencyReport{EfficiencyStats: total.stats(), Rows: []model.EfficiencyRow{}, Usage: usage}
	for k, g := range groups {
		row := model.EfficiencyRow{Difficulty: k.diff, Provider: k.provider, Model: k.model, Effort: k.effort, EfficiencyStats: g.stats()}
		if k.band >= 0 {
			b := k.band
			row.Band = &b
		}
		rep.Rows = append(rep.Rows, row)
	}
	rank := func(d model.Difficulty) int {
		for i, v := range model.ValidDifficulties {
			if v == d {
				return i
			}
		}
		return len(model.ValidDifficulties)
	}
	sort.Slice(rep.Rows, func(i, j int) bool {
		a, b := rep.Rows[i], rep.Rows[j]
		if rank(a.Difficulty) != rank(b.Difficulty) {
			return rank(a.Difficulty) < rank(b.Difficulty)
		}
		if a.Attempts != b.Attempts {
			return a.Attempts > b.Attempts
		}
		return a.Provider+"/"+a.Model+"/"+a.Effort+"/"+bandLabel(a.Band) < b.Provider+"/"+b.Model+"/"+b.Effort+"/"+bandLabel(b.Band)
	})
	return rep, nil
}

func bandLabel(b *int) string {
	if b == nil {
		return "-"
	}
	return fmt.Sprint(*b)
}
