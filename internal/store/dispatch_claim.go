package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// StartDispatchRun creates a run and claims its task for it in one transaction: a run that is not
// created claims nothing, and a task that cannot be claimed leaves no run.
func (s *Store) StartDispatchRun(ctx context.Context, in model.NewDispatchRun) (model.DispatchRun, error) {
	var out model.DispatchRun
	err := s.RunInTx(ctx, func(ctx context.Context) error {
		run, err := s.CreateDispatchRun(ctx, in)
		if err != nil {
			return err
		}
		out, err = s.ClaimDispatchRun(ctx, run.ID)
		return err
	})
	if err != nil {
		return model.DispatchRun{}, err
	}
	return out, nil
}

// ClaimDispatchRun joins a run's agent to the team, without a session (the launched session binds
// to it later), links the run to it and starts the run's task as it, all in one transaction. The
// task attempt it opens carries the run's id, band and effort. A consult's agent only joins. An
// agent that holds the task already keeps it.
func (s *Store) ClaimDispatchRun(ctx context.Context, runID int64) (model.DispatchRun, error) {
	var out model.DispatchRun
	err := s.RunInTx(ctx, func(ctx context.Context) error {
		run, err := s.GetDispatchRun(ctx, runID)
		if err != nil {
			return err
		}
		if run.AgentName == "" {
			return validationErr(fmt.Sprintf("dispatch run %d names no agent", run.ID))
		}
		a, err := s.JoinTeam(ctx, model.JoinRequest{Project: run.ProjectKey, Name: run.AgentName, Machine: run.Machine})
		if err != nil {
			return fmt.Errorf("join %s: %w", run.AgentName, err)
		}
		if err := s.withTx(ctx, func(tx *Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE dispatch_runs SET agent_id = ? WHERE id = ?`, a.ID, run.ID)
			return err
		}); err != nil {
			return err
		}
		if run.Role == model.RoleWorker {
			if _, err := s.StartTask(WithAgent(ctx, a.Name), run.ProjectKey, run.TaskKey, true, model.OwnerAgent, a.Name); err != nil {
				return fmt.Errorf("start %s as %s: %w", run.TaskKey, a.Name, err)
			}
			if err := s.withTx(ctx, func(tx *Tx) error { return stampRunOnAttemptsTx(ctx, tx, run.TaskID, a.ID) }); err != nil {
				return err
			}
		}
		out, err = s.GetDispatchRun(ctx, run.ID)
		return err
	})
	if err != nil {
		return model.DispatchRun{}, err
	}
	return out, nil
}

// ReleaseRunAgent undoes a run's claim in one transaction: task, if agent still holds it, goes
// back to todo, and agent leaves the team. An empty task only takes agent off the team; an agent
// that left already is fine.
func (s *Store) ReleaseRunAgent(ctx context.Context, project, task, agent, reason string) error {
	if agent == "" {
		return nil
	}
	ctx = AsOrchestrator(ctx)
	return s.RunInTx(ctx, func(ctx context.Context) error {
		if task != "" {
			d, err := s.GetTask(ctx, project, task)
			if err == nil && d.Status == model.StatusInProgress && strings.EqualFold(d.ClaimedBy, agent) {
				if _, err := s.ReleaseTask(WithAgent(ctx, agent), project, task, reason, model.OwnerAgent, agent); err != nil {
					return err
				}
			}
		}
		var ae *model.AppError
		if err := s.LeaveTeam(ctx, agent); err != nil && !(errors.As(err, &ae) && ae.Code == model.ErrCodeNotFound) {
			return err
		}
		return nil
	})
}

// stampRunOnAttemptsTx records the id, band and effort of the active worker run that agentID
// works for on that agent's open, unstamped attempts on the task (PTM-329). An agent that no run
// is linked to, such as a hand-run session, is left alone, whatever its name.
func stampRunOnAttemptsTx(ctx context.Context, tx *Tx, taskID, agentID int64) error {
	var runID int64
	var band int
	var effort string
	err := tx.QueryRowContext(ctx, `SELECT id, band, effort FROM dispatch_runs
		WHERE task_id = ? AND role = 'worker' AND agent_id = ? AND state NOT IN ('succeeded', 'failed', 'cancelled')
		ORDER BY id DESC LIMIT 1`, taskID, agentID).Scan(&runID, &band, &effort)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE task_attempts
		SET band = ?, dispatch_run_id = ?, effort = CASE WHEN effort = '' THEN ? ELSE effort END, updated_at = ?
		WHERE task_id = ? AND ended_at IS NULL AND dispatch_run_id IS NULL AND agent_id = ?`,
		band, runID, effort, nowUTC(), taskID, agentID)
	return err
}

// agentRunTx is the id of the active run agentID works for, as worker or consult, or nil.
func agentRunTx(ctx context.Context, tx *Tx, agentID int64) (any, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM dispatch_runs WHERE agent_id = ?
		AND state NOT IN ('succeeded', 'failed', 'cancelled') ORDER BY id DESC LIMIT 1`, agentID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return id, nil
}
