package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ptm/internal/model"
	"ptm/internal/redact"
	"ptm/internal/risk"
)

// Active dispatch persistence (PTM-292, spec §5.3). Every query filters by tx.userID.

const dispatchRunCols = `r.id, p.key, t.key, r.task_id, r.parent_run_id, r.failover_from_run_id, r.attempt_num, r.execution_mode,
	r.machine, r.adapter, r.provider, r.model, r.band, r.effort, r.options_json, r.parent_branch, r.task_branch, r.worktree_path,
	r.thread_id, r.thread_url, r.agent_name, r.requested_by_agent, r.role, r.move, r.state, r.risk_level, COALESCE(a.key, ''), r.verify_attempts, r.status_note,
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
		&r.ThreadID, &r.ThreadURL, &r.AgentName, &r.RequestedByAgent, &r.Role, &r.Move, &r.State, &r.RiskLevel, &r.ApprovalTaskKey, &r.VerifyAttempts, &r.StatusNote,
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
		approveLine := ds.ApproveFromExpense
		requestedBy := cleanName(in.RequestedByAgent, 64)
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
			if requestedBy != "" && risk.AgentNeedsApproval(ds, tier) {
				expensive = true
				approveLine = risk.EffectiveAgentApproveFromExpense(ds)
			}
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
				fmt.Sprintf("%s needs the user's approval (tiers %d and above, and unknown models)", what, approveLine),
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
			agent_name, requested_by_agent, role, move, purpose, state, risk_level, explore_from_band, meta_json, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			tx.userID, t.ProjectID, t.ID, parent, failover, attempt, in.ExecutionMode, cleanName(in.Machine, 128),
			cleanName(in.Adapter, 32), cleanProvider(in.Provider), cleanModel(in.Model), band, effort, opts,
			cleanName(in.ParentBranch, 255), cleanName(in.TaskBranch, 255), cleanName(in.AgentName, 64), requestedBy, in.Role, in.Move, in.Purpose, in.State, in.RiskLevel, in.ExploreFromBand, string(meta), now, now)
		if err != nil && in.Role == model.RoleWorker && isActiveWorkerConflict(err) {
			return activeWorkerConflictTx(ctx, tx, t)
		}
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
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
	ProjectKey       string // "" = all the user's projects
	TaskKey          string
	Machine          string
	AgentName        string // runs whose pre-claimed agent has this name (case-insensitive)
	RequestedByAgent string // runs spawned by this agent (case-insensitive)
	ActiveOnly       bool
	Limit            int // default 100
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
		if f.RequestedByAgent != "" {
			q += ` AND LOWER(r.requested_by_agent) = LOWER(?)`
			args = append(args, strings.TrimSpace(f.RequestedByAgent))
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
			set("summary", clipRunes(redact.Tokens(*patch.Summary), 4000)) // it can end in a JSON verdict or advice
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

// AgentIsDispatchedWorker reports whether agentName belongs to any dispatch run (active or
// historical), matched by agent_name or agents.id. Dispatched workers may never spawn new runs.
func (s *Store) AgentIsDispatchedWorker(ctx context.Context, agentName string) (bool, error) {
	name := strings.TrimSpace(agentName)
	if name == "" {
		return false, nil
	}
	var found bool
	err := s.withReadTx(ctx, func(tx *Tx) error {
		return tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM dispatch_runs r
			LEFT JOIN agents a ON a.id = r.agent_id
			WHERE r.owner_id = ? AND (LOWER(r.agent_name) = LOWER(?) OR (a.id IS NOT NULL AND LOWER(a.name) = LOWER(?)))
		)`, tx.userID, name, name).Scan(&found)
	})
	return found, err
}

// CountAgentSpawnsSince counts top-level agent-initiated worker runs created in projectKey at
// or after sinceISO (RFC3339Nano), returning the count and the oldest matching created_at.
func (s *Store) CountAgentSpawnsSince(ctx context.Context, projectKey, sinceISO string) (count int, oldestAt string, err error) {
	err = s.withReadTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, projectKey)
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(created_at), '')
			FROM dispatch_runs
			WHERE owner_id = ? AND project_id = ? AND requested_by_agent != '' AND role = 'worker'
			  AND parent_run_id IS NULL AND failover_from_run_id IS NULL AND created_at >= ?`,
			tx.userID, p.ID, sinceISO).Scan(&count, &oldestAt)
	})
	return count, oldestAt, err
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
