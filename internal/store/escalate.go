package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ptm/internal/model"
)

// Bounds on the failure evidence an escalation keeps.
const (
	escalationOutputBytes  = 4096
	escalationCommandBytes = 512
	escalationReasonBytes  = 500
	escalationMaxFiles     = 50
)

// EscalationInput is what a worker reports when it cannot finish a task (PTM-256).
type EscalationInput struct {
	Reason     string
	Command    string           // the failing command
	Output     string           // its output
	Files      []string         // out-of-scope files the work turned out to need
	Difficulty model.Difficulty // raise the task to this difficulty; "" keeps it
}

func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// EscalateTask records why a started task needs a stronger model, optionally raises its
// difficulty, tells the team, and hands the task back to todo. A task with an active dispatch
// run keeps its claim: the orchestrator decides the next move. The caller must be allowed to
// release the task.
func (s *Store) EscalateTask(ctx context.Context, project, ref string, in EscalationInput, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	// Redact before clipping, so a cut cannot leave half a credential unmatched.
	reason := clipBytes(strings.TrimSpace(Redact(in.Reason)), escalationReasonBytes)
	if reason == "" {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, "escalate needs a reason", "Say why you cannot finish the task.")
	}
	command := clipBytes(strings.TrimSpace(Redact(in.Command)), escalationCommandBytes)
	output := clipBytes(strings.TrimSpace(Redact(in.Output)), escalationOutputBytes)
	files := in.Files
	if len(files) > escalationMaxFiles {
		files = files[:escalationMaxFiles]
	}
	if in.Difficulty != "" && !in.Difficulty.Valid() {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid difficulty %q", in.Difficulty), "")
	}
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, project, ref)
		if err != nil {
			return err
		}
		holder, err := releasableClaimTx(ctx, tx, t, actorRole)
		if err != nil {
			return err
		}
		levels := []model.Difficulty{model.DifficultyTrivial, model.DifficultyEasy, model.DifficultyMedium, model.DifficultyHard, model.DifficultyExpert}
		raised := in.Difficulty != "" && in.Difficulty != t.Difficulty
		if raised && slices.Index(levels, in.Difficulty) < slices.Index(levels, t.Difficulty) {
			return model.NewAppError(model.ErrCodeValidation,
				fmt.Sprintf("escalate cannot lower %s from %s to %s", t.Key, t.Difficulty, in.Difficulty), "Pass a harder difficulty or none.")
		}
		var runs int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM dispatch_runs WHERE task_id = ? AND state NOT IN ('succeeded', 'failed', 'cancelled')`, t.ID).Scan(&runs); err != nil {
			return err
		}
		dispatched := runs > 0

		now := nowUTC()
		var attemptID int64
		err = tx.QueryRowContext(ctx, `SELECT id FROM task_attempts WHERE task_id = ? ORDER BY (ended_at IS NULL) DESC, attempt_num DESC LIMIT 1`, t.ID).Scan(&attemptID)
		if errors.Is(err, sql.ErrNoRows) {
			var agent *model.Agent
			if holder.agentID.Valid {
				a, err := agentByIDTx(ctx, tx, holder.agentID.Int64)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				} else if err == nil {
					agent = &a
				}
			}
			started := nonEmptyOr(holder.claimedAt, t.UpdatedAt)
			attemptID, err = insertClosedAttemptTx(ctx, tx, t, agent, model.AttemptEscalated, started, now, now)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_attempts SET escalated = 1, escalation_reason = ?, updated_at = ? WHERE id = ?`,
			cleanEscalationReason(reason), now, attemptID); err != nil {
			return err
		}
		if !dispatched {
			if _, err := closeOpenAttemptsTx(ctx, tx, t.ID, model.AttemptEscalated, now); err != nil {
				return err
			}
		}

		difficulty := t.Difficulty
		if raised {
			difficulty = in.Difficulty
		}
		status := t.Status
		if !dispatched {
			status = model.StatusTodo // the task_claims_release trigger drops the claim
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = ?, difficulty = ?, version = version + 1, updated_at = ? WHERE id = ?`,
			status, string(difficulty), now, t.ID); err != nil {
			return err
		}
		if !dispatched && t.ParentID != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}

		comment := "[escalated] " + reason
		if raised {
			comment += fmt.Sprintf("\nDifficulty: %s -> %s", nonEmptyOr(string(t.Difficulty), "unset"), difficulty)
		}
		if command != "" {
			comment += "\nFailing command: " + command
		}
		if len(files) > 0 {
			comment += "\nOut-of-scope files: " + strings.Join(files, ", ")
		}
		if output != "" {
			comment += "\n\n" + output
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_comments(task_id, author_user_id, author_role, author_name, body, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`, t.ID, tx.userID, roleStr, nameStr, comment, now); err != nil {
			return err
		}
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_escalated", map[string]any{
			"key": t.Key, "holder": holder.name, "reason": reason, "command": command, "output": output, "files": files,
			"from_difficulty": t.Difficulty, "to_difficulty": difficulty, "dispatched": dispatched,
		}); err != nil {
			return err
		}
		// A broadcast event: every agent sees it with its next reply, and none is woken.
		var from model.Agent
		if name := AgentFrom(ctx); name != "" {
			if from, err = agentByNameTx(ctx, tx, name); err != nil {
				return err
			}
		}
		body := fmt.Sprintf("%s escalated (difficulty %s): %s. It needs a stronger model; ", t.Key, nonEmptyOr(string(difficulty), "unset"), reason)
		if dispatched {
			body += "its dispatch run keeps the claim."
		} else {
			body += "it is back in todo."
		}
		if _, err := addMessageTx(ctx, tx, message{projectID: t.ProjectID, kind: "event", role: "ptm", fromID: from.ID, from: from.Name, task: t.Key, body: body}); err != nil {
			return err
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, project, key)
	return detail.Task, err
}

// MarkRunEscalated records that a dispatch run failed for its model's capability (failed
// verification, a worker escalation, a rejected scope or review): its attempt gets escalated = 1
// and reason, and closes as escalated rather than released when the orchestrator hands the task
// on (PTM-440). A run with no attempt is left alone; another user's run is NOT_FOUND.
func (s *Store) MarkRunEscalated(ctx context.Context, runID int64, reason string) error {
	reason = cleanEscalationReason(clipBytes(strings.TrimSpace(Redact(reason)), escalationReasonBytes))
	return s.withTx(ctx, func(tx *Tx) error {
		if _, err := getDispatchRunTx(ctx, tx, runID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE task_attempts
			SET escalated = 1,
			    escalation_reason = CASE WHEN ? <> '' THEN ? ELSE escalation_reason END,
			    outcome = CASE WHEN outcome = 'released' THEN 'escalated' ELSE outcome END,
			    updated_at = ?
			WHERE id = (SELECT id FROM task_attempts WHERE dispatch_run_id = ? ORDER BY id DESC LIMIT 1)
		`, reason, reason, nowUTC(), runID)
		return err
	})
}
