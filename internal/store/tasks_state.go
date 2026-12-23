package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ptm/internal/model"
)

// guardUserOwned refuses an agent action on a for:user task. verb completes
// "<key> is assigned to user and cannot be <verb> by an agent".
func guardUserOwned(t model.Task, actorRole model.OwnerRole, verb string) error {
	if t.OwnerRole != model.OwnerUser || actorRole == model.OwnerUser {
		return nil
	}
	return model.NewAppError(
		model.ErrCodeGuardrailUserTask,
		fmt.Sprintf("%s is assigned to user and cannot be %s by an agent", t.Key, verb),
		"Present this task to the user; record their answer with ptm_resolve (by_user: true) once they reply.",
	)
}

// BlockOptions configures an external block.
type BlockOptions struct {
	Reason string
	// ReviewAfter is an optional YYYY-MM-DD date after which the block is due for review.
	ReviewAfter string
	// WaitKind and WaitTarget configure an optional self-clearing wait (date, gh_pr, gh_run).
	WaitKind   model.WaitKind
	WaitTarget string
	// WaitThen is what clearing the wait does: "" unblocks the task, model.WaitThenDone
	// completes it (a task waiting on its own pull request, PTM-472). Needs WaitKind.
	WaitThen string
}

// NormalizeReviewDate validates a YYYY-MM-DD review date ("" means none).
func NormalizeReviewDate(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	d, err := time.Parse("2006-01-02", v)
	if err != nil {
		return "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid review date %q", raw), "Use YYYY-MM-DD, e.g. 2027-01-15.")
	}
	return d.Format("2006-01-02"), nil
}

// Today returns the UTC calendar date used to decide which blocks are due for review and
// which date waits have passed. UTC, like every stored timestamp, so the answer does not
// depend on the server's time zone: a date is reached at 00:00 UTC.
func Today() string { return dateUTC(time.Now()) }

func dateUTC(t time.Time) string { return t.UTC().Format("2006-01-02") }

// BlockTask marks a task externally blocked with a reason.
func (s *Store) BlockTask(ctx context.Context, projectKey, ref, reason string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	return s.BlockTaskWithOptions(ctx, projectKey, ref, BlockOptions{Reason: reason}, actorRole, actorName)
}

// BlockTaskWithOptions marks a task externally blocked with a reason and optional review date / self-clearing wait.
func (s *Store) BlockTaskWithOptions(ctx context.Context, projectKey, ref string, opts BlockOptions, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	reason := strings.TrimSpace(opts.Reason)
	reviewAfter, err := NormalizeReviewDate(opts.ReviewAfter)
	if err != nil {
		return model.Task{}, err
	}
	waitKind, waitTarget, err := normalizeWait(opts.WaitKind, opts.WaitTarget)
	if err != nil {
		return model.Task{}, err
	}
	if waitKind != "" && reason == "" {
		reason = defaultWaitReason(waitKind, waitTarget)
	}
	if reason == "" {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, "block needs a reason", "Say what the task waits for, or pass wait_kind and wait_target for a self-clearing wait.")
	}
	waitThen := strings.TrimSpace(opts.WaitThen)
	if waitThen != "" && (waitThen != model.WaitThenDone || waitKind == "") {
		return model.Task{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid wait_then %q", opts.WaitThen), "wait_then done needs a wait_kind.")
	}
	if waitKind == model.WaitDate && reviewAfter == "" {
		reviewAfter = waitTarget
	}
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	err = s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, false); err != nil {
			return err
		}
		if err := guardUserOwned(t, actorRole, "blocked"); err != nil {
			return err
		}
		if err := guardHeldTx(ctx, tx, []int64{t.ID}, actorRole, "block"); err != nil {
			return err
		}
		if t.Status.IsTerminal() {
			return validationErr(fmt.Sprintf("cannot block %s because it is %s", t.Key, t.Status))
		}
		now := nowUTC()
		// Note who holds the task before the block drops the claim, so an unblock (manual or
		// a self-clearing wait) can give it back to them (PTM-501).
		var holderID sql.NullInt64
		if t.Status == model.StatusInProgress {
			if err := tx.QueryRowContext(ctx, `SELECT agent_id FROM task_claims WHERE task_id = ?`, t.ID).Scan(&holderID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'blocked', blocked_reason = ?, review_after = ?, wait_kind = ?, wait_target = ?, wait_then = ?, version = version + 1, updated_at = ? WHERE id = ?
		`, reason, reviewAfter, string(waitKind), waitTarget, waitThen, now, t.ID); err != nil {
			return err
		}
		if t.Status == model.StatusInProgress {
			if _, err := closeOpenAttemptsTx(ctx, tx, t.ID, model.AttemptBlocked, now); err != nil {
				return err
			}
		}
		if t.ParentID != nil {
			// Blocking the only in-progress child should drop the parent back to todo.
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}
		// Remember what the task was doing so unblock can restore it (PTM-61). Re-blocking a
		// blocked task keeps the status from the original block.
		prevStatus := t.Status
		var prevHolder int64
		if holderID.Valid {
			prevHolder = holderID.Int64
		}
		if prevStatus == model.StatusBlocked {
			if prevStatus, prevHolder, err = preBlockStateTx(ctx, tx, t.ID); err != nil {
				return err
			}
		}
		payload := map[string]any{
			"key":             t.Key,
			"reason":          reason,
			"previous_status": prevStatus,
		}
		if prevHolder != 0 {
			payload["previous_holder_id"] = prevHolder
		}
		if reviewAfter != "" {
			payload["review_after"] = reviewAfter
		}
		if waitKind != "" {
			payload["wait_kind"] = waitKind
			payload["wait_target"] = waitTarget
		}
		if waitThen != "" {
			payload["wait_then"] = waitThen
		}
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_blocked", payload); err != nil {
			return err
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, key)
	return detail.Task, err
}

// preBlockStateTx returns the status a task had before its most recent block, as recorded in
// the task_blocked activity payload, and the agent that held it then. Blocks recorded before
// PTM-61 have no status (todo); before PTM-501, no holder (0).
func preBlockStateTx(ctx context.Context, tx *Tx, taskID int64) (model.Status, int64, error) {
	var payload string
	err := tx.QueryRowContext(ctx, `
		SELECT payload_json FROM activity_log
		WHERE task_id = ? AND action = 'task_blocked'
		ORDER BY id DESC LIMIT 1
	`, taskID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return model.StatusTodo, 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	var p struct {
		PreviousStatus   model.Status `json:"previous_status"`
		PreviousHolderID int64        `json:"previous_holder_id"`
	}
	if json.Unmarshal([]byte(payload), &p) != nil || p.PreviousStatus == "" || p.PreviousStatus == model.StatusBlocked {
		return model.StatusTodo, 0, nil
	}
	return p.PreviousStatus, p.PreviousHolderID, nil
}

// restoreAfterUnblockTx runs after a block is cleared (status already set to todo): a leaf
// that was in_progress when blocked goes back to in_progress, and ancestors are re-synced so
// the parent picks its in_progress state back up.
func restoreAfterUnblockTx(ctx context.Context, tx *Tx, taskID int64, actorRole, actorName string) error {
	prev, prevHolder, err := preBlockStateTx(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if prev == model.StatusInProgress {
		res, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'in_progress'
			WHERE id = ? AND status = 'todo'
			  AND NOT EXISTS (SELECT 1 FROM tasks c WHERE c.parent_id = tasks.id AND c.status != 'cancelled')
		`, taskID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			now := nowUTC()
			// The task goes back to the agent that held it when it was blocked, if that agent
			// is still on the team; otherwise to the agent unblocking it, if named (PTM-501).
			ag, err := liveAgentByIDTx(ctx, tx, prevHolder)
			if err != nil {
				return err
			}
			if ag == nil {
				if ag, err = liveAgentFromCtxTx(ctx, tx); err != nil {
					return err
				}
			}
			var agentID any
			holder := "unnamed"
			if ag != nil {
				agentID, holder = ag.ID, ag.Name
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO task_claims(task_id, agent_id, holder, claimed_at)
				VALUES (?, ?, ?, ?)
			`, taskID, agentID, holder, now); err != nil {
				return err
			}
			t, err := scanTaskByQuery(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.id = ?`, taskID)
			if err != nil {
				return err
			}
			if err := openAttemptTx(ctx, tx, t, ag, now); err != nil {
				return err
			}
		}
	}
	var parentID sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT parent_id FROM tasks WHERE id = ?`, taskID).Scan(&parentID); err != nil {
		return err
	}
	if parentID.Valid {
		pid := parentID.Int64
		if _, _, err := syncAncestorsTx(ctx, tx, &pid, actorRole, actorName); err != nil {
			return err
		}
	}
	return nil
}

// UnblockTask clears an external block and restores the status the task had before it was
// blocked (in_progress for a started leaf, otherwise todo).
func (s *Store) UnblockTask(ctx context.Context, projectKey, ref string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, false); err != nil {
			return err
		}
		if err := guardUserOwned(t, actorRole, "unblocked"); err != nil {
			return err
		}
		if t.Status != model.StatusBlocked {
			return validationErr(fmt.Sprintf("%s is not externally blocked (status: %s)", t.Key, t.Status))
		}
		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'todo', blocked_reason = '', review_after = '', wait_kind = '', wait_target = '', wait_then = '', version = version + 1, updated_at = ? WHERE id = ?
		`, now, t.ID); err != nil {
			return err
		}
		if _, _, err := maybeAutoCompleteTaskTx(ctx, tx, t.ID, roleStr, nameStr); err != nil {
			return err
		}
		if err := restoreAfterUnblockTx(ctx, tx, t.ID, roleStr, nameStr); err != nil {
			return err
		}
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_unblocked", map[string]any{
			"key": t.Key,
		}); err != nil {
			return err
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, key)
	return detail.Task, err
}

// CancelTask cancels a task (and its open descendants), returning downstream dependents that may be affected.
func (s *Store) CancelTask(ctx context.Context, projectKey, ref, reason string, flagDependents bool, actorRole model.OwnerRole, actorName string) (model.Task, []model.TaskRef, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	var impacted []model.TaskRef

	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardInReview(t, "cancelled"); err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, true); err != nil {
			return err
		}
		if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is assigned to user and cannot be cancelled autonomously by an agent", t.Key),
				"Present this task to the user; only they can change it.",
			)
		}
		if t.Status.IsTerminal() {
			// Re-cancelling would overwrite the recorded resolution (e.g. a user's decision).
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is already %s", t.Key, t.Status), "Reopen it first if you need to change its outcome.")
		}
		now := nowUTC()
		resText := t.Resolution
		if strings.TrimSpace(reason) != "" {
			resText = strings.TrimSpace(reason)
		}

		// Cancel self and open descendants.
		descIDs, err := getDescendantIDsTx(ctx, tx, t.ID, false)
		if err != nil {
			return err
		}
		if actorRole != model.OwnerUser {
			if err := ensureNoUserOwnedInIDsTx(ctx, tx, descIDs, t.Key, "cancel"); err != nil {
				return err
			}
		}
		allIDs := append([]int64{t.ID}, descIDs...)
		if err := guardHeldTx(ctx, tx, allIDs, actorRole, "cancel"); err != nil {
			return err
		}
		for _, id := range allIDs {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET status = 'cancelled', completed_at = ?, resolution = CASE WHEN id = ? THEN ? ELSE resolution END, blocked_reason = '', review_after = '', wait_kind = '', wait_target = '', wait_then = '',
				    needs_update = 0, needs_update_source = NULL, needs_update_origin_id = NULL,
				    needs_update_reason = '', needs_update_at = NULL,
				    version = version + 1, updated_at = ?
				WHERE id = ? AND status != 'done'
			`, now, t.ID, resText, now, id); err != nil {
				return err
			}
			if _, err := closeOpenAttemptsTx(ctx, tx, id, model.AttemptCancelled, now); err != nil {
				return err
			}
		}

		impacted, err = findImpactedDependentsForSetTx(ctx, tx, allIDs)
		if err != nil {
			return err
		}
		if flagDependents && len(impacted) > 0 {
			flagReason := fmt.Sprintf("Dependency %s was cancelled", t.Key)
			if strings.TrimSpace(reason) != "" {
				flagReason += ": " + strings.TrimSpace(reason)
			}
			for _, dep := range impacted {
				if _, err := flagSubtreeTx(ctx, tx, dep.ID, dep.ID, flagReason, false, roleStr, nameStr); err != nil {
					return err
				}
			}
		}

		if t.ParentID != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}

		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_cancelled", map[string]any{
			"key":    t.Key,
			"reason": resText,
		}); err != nil {
			return err
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, nil, err
	}
	detail, err := s.GetTask(ctx, projectKey, key)
	return detail.Task, impacted, err
}

// ReopenOptions says what else reopening a task does.
type ReopenOptions struct {
	FlagDependents bool // flag the tasks built on it needs_update, done ones too, and their open subtasks
	KeepResolution bool // the work stands, as when ptm reopens a parent to wait for its pull request
}

// ReopenTask is ReopenTaskWithOptions without options, for callers that need only the task.
func (s *Store) ReopenTask(ctx context.Context, projectKey, ref string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	t, _, err := s.ReopenTaskWithOptions(ctx, projectKey, ref, ReopenOptions{}, actorRole, actorName)
	return t, err
}

// ReopenTaskWithOptions moves a done or cancelled task back to todo and syncs its ancestors. Its
// resolution moves to a comment. When the task was done it returns the tasks, done ones too,
// that depend on it or on an ancestor this reopened: they were planned or built on its outcome.
func (s *Store) ReopenTaskWithOptions(ctx context.Context, projectKey, ref string, opts ReopenOptions, actorRole model.OwnerRole, actorName string) (model.Task, []model.TaskRef, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	var dependents []model.TaskRef
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardInReview(t, "reopened"); err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, false); err != nil {
			return err
		}
		if err := guardUserOwned(t, actorRole, "reopened"); err != nil {
			return err
		}
		if t.Status != model.StatusDone && t.Status != model.StatusCancelled {
			return validationErr(fmt.Sprintf("%s is already open (status: %s)", t.Key, t.Status))
		}
		if anc, err := cancelledAncestorTx(ctx, tx, t.ParentID); err != nil {
			return err
		} else if anc != "" {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("cannot reopen %s while its ancestor %s is cancelled", t.Key, anc), "Reopen "+anc+" first.")
		}
		if t.ParentID != nil {
			if err := guardHeldTx(ctx, tx, []int64{*t.ParentID}, actorRole, "reopen a subtask of"); err != nil {
				return err
			}
		}
		ancestors, err := ancestorIDsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		doneBefore, err := doneAmongTx(ctx, tx, ancestors)
		if err != nil {
			return err
		}
		now := nowUTC()
		resolution := t.Resolution
		if !opts.KeepResolution {
			resolution = ""
			if err := keepOldResolutionTx(ctx, tx, t, roleStr, nameStr, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'todo', completed_at = NULL, resolution = ?, blocked_reason = '', review_after = '',
			       wait_kind = '', wait_target = '', wait_then = '', rolled_up_into_id = NULL,
			       version = version + 1, updated_at = ?
			WHERE id = ?
		`, resolution, now, t.ID); err != nil {
			return err
		}
		// A cancelled task is ignored by cycle checks, so reopening it can resurrect a cycle.
		if err := validateReopenTx(ctx, tx, t.ID); err != nil {
			return err
		}
		if t.ParentID != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}
		if t.Status == model.StatusDone {
			stillDone, err := doneAmongTx(ctx, tx, doneBefore)
			if err != nil {
				return err
			}
			reopened := append([]int64{t.ID}, slices.DeleteFunc(doneBefore, func(id int64) bool { return slices.Contains(stillDone, id) })...)
			if dependents, err = dependentsOfSetTx(ctx, tx, reopened, true); err != nil {
				return err
			}
			if opts.FlagDependents {
				for _, dep := range dependents {
					if _, err := flagSubtreeTx(ctx, tx, dep.ID, dep.ID, fmt.Sprintf("%s was reopened", t.Key), false, roleStr, nameStr); err != nil {
						return err
					}
				}
			}
		}
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_reopened", map[string]any{
			"key":                 t.Key,
			"previous_status":     t.Status,
			"previous_resolution": t.Resolution,
		}); err != nil {
			return err
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, nil, err
	}
	detail, err := s.GetTask(ctx, projectKey, key)
	return detail.Task, dependents, err
}

// ReopenWarning says which tasks were built on, or planned with, the outcome of a task that was
// reopened; "" when there are none.
func ReopenWarning(key string, dependents []model.TaskRef) string {
	var done, open []string
	for _, d := range dependents {
		if d.Status == model.StatusDone {
			done = append(done, d.Key)
		} else {
			open = append(open, d.Key)
		}
	}
	var parts []string
	if len(done) > 0 {
		parts = append(parts, "finished on its old outcome: "+strings.Join(done, ", "))
	}
	if len(open) > 0 {
		parts = append(parts, "waiting for it again: "+strings.Join(open, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("Other tasks depend on reopened %s; %s.", key, strings.Join(parts, "; "))
}

// findImpactedDependentsForSetTx returns the open tasks outside rootSet that depend on a task in it.
func findImpactedDependentsForSetTx(ctx context.Context, tx *Tx, rootSet []int64) ([]model.TaskRef, error) {
	return dependentsOfSetTx(ctx, tx, rootSet, false)
}

// dependentsOfSetTx returns the tasks outside rootSet that depend on a task in it: the open
// ones, and with done the finished ones too. Cancelled tasks are left out.
func dependentsOfSetTx(ctx context.Context, tx *Tx, rootSet []int64, done bool) ([]model.TaskRef, error) {
	if len(rootSet) == 0 {
		return nil, nil
	}
	inSet := make(map[int64]bool, len(rootSet))
	for _, id := range rootSet {
		inSet[id] = true
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT d.id, d.key, d.title, d.status, d.owner_role, d.kind, d.priority, d.difficulty
		FROM task_dependencies td
		JOIN tasks d ON d.id = td.task_id
		WHERE td.depends_on_id IN (SELECT value FROM json_each(?)) AND d.status != 'cancelled' AND (? OR d.status != 'done')
		ORDER BY d.priority ASC, d.task_num ASC
	`, idList(rootSet), done)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.TaskRef
	for rows.Next() {
		var r model.TaskRef
		var st, own, knd, diff string
		var prio int
		if err := rows.Scan(&r.ID, &r.Key, &r.Title, &st, &own, &knd, &prio, &diff); err != nil {
			return nil, err
		}
		if inSet[r.ID] {
			continue
		}
		r.Status = model.Status(st)
		r.OwnerRole = model.OwnerRole(own)
		r.Kind = model.Kind(knd)
		r.Priority = model.Priority(prio)
		r.Difficulty = model.Difficulty(diff)
		out = append(out, r)
	}
	return out, rows.Err()
}

func hasBlockedAncestorOrSelfTx(ctx context.Context, tx *Tx, taskID int64) (bool, error) {
	cur := sql.NullInt64{Int64: taskID, Valid: true}
	for cur.Valid {
		var status string
		var parentID sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT status, parent_id FROM tasks WHERE id = ?`, cur.Int64).Scan(&status, &parentID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if status == string(model.StatusBlocked) {
			return true, nil
		}
		cur = parentID
	}
	return false, nil
}

// ensureNotInCancelledTx refuses new open work in a cancelled task or anywhere below one, where
// it would be hidden. Action reads like "cannot add subtask under".
func ensureNotInCancelledTx(ctx context.Context, tx *Tx, t model.Task, action string) error {
	anc, err := cancelledAncestorTx(ctx, tx, &t.ID)
	if err != nil || anc == "" {
		return err
	}
	if anc == t.Key {
		return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s cancelled task %s", action, anc), "Reopen it first or choose another parent.")
	}
	return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s %s while its ancestor %s is cancelled", action, t.Key, anc), "Reopen "+anc+" first or choose another parent.")
}

// cancelledAncestorTx returns the key of the nearest cancelled ancestor, or "".
func cancelledAncestorTx(ctx context.Context, tx *Tx, parentID *int64) (string, error) {
	cur := parentID
	for cur != nil {
		var key, st string
		var next sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT key, status, parent_id FROM tasks WHERE id = ?`, *cur).Scan(&key, &st, &next)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if model.Status(st) == model.StatusCancelled {
			return key, nil
		}
		if !next.Valid {
			return "", nil
		}
		v := next.Int64
		cur = &v
	}
	return "", nil
}
