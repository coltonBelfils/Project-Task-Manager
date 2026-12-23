package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// Parts of hints: each takes a task key.
const (
	resolveHint = "ptm_resolve {task: %q, resolution, by_user: true}"
	reopenHint  = "ptm_update {task: %q, action: \"reopen\"}"
)

// StartTask moves a ready leaf task to in_progress, enforcing agent/user and staleness guardrails.
func (s *Store) StartTask(ctx context.Context, projectKey, ref string, ackStale bool, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardInReview(t, "started"); err != nil {
			return err
		}
		tasks := []model.Task{t}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}
		t = tasks[0]

		if !t.IsLeaf {
			return model.NewAppError(
				model.ErrCodeGuardrailComposite,
				fmt.Sprintf("%s is a composite parent with %d open child task(s)", t.Key, t.ChildrenOpen),
				fmt.Sprintf("Pick an actionable leaf subtask: ptm_find {ready: true, parent: %q}.", t.Key),
			)
		}
		if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is assigned to user (%s)", t.Key, t.Kind),
				fmt.Sprintf("Present this task/question to the user. Once answered, record it with "+resolveHint+".", t.Key),
			)
		}
		if t.NeedsUpdate && !ackStale {
			return model.NewAppError(
				model.ErrCodeGuardrailStaleTask,
				fmt.Sprintf("%s is marked needs_update (%s)", t.Key, t.NeedsUpdateReason),
				fmt.Sprintf("Review and update the task spec first (ptm_update {task: %q, clear_stale: true}), or pass ack_stale: true.", t.Key),
			)
		}
		if t.Status == model.StatusDone || t.Status == model.StatusCancelled {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is already %s", t.Key, t.Status), fmt.Sprintf("Reopen it first with "+reopenHint+".", t.Key))
		}
		if t.EffectiveState == model.EffectiveBlockedExternal {
			return model.NewAppError(model.ErrCodeGuardrailBlocked, fmt.Sprintf("%s is blocked externally", t.Key), fmt.Sprintf("Unblock it first with ptm_update {task: %q, action: \"unblock\"}.", t.Key))
		}
		if len(t.BlockingDeps) > 0 {
			var keys []string
			for _, b := range t.BlockingDeps {
				keys = append(keys, b.Key)
			}
			return model.NewAppError(
				model.ErrCodeGuardrailBlocked,
				fmt.Sprintf("%s is blocked by unfinished dependencies: %s", t.Key, strings.Join(keys, ", ")),
				fmt.Sprintf("Complete blocking tasks first (or inspect them with ptm_show {task: %q, detail: \"full\"}).", t.Key),
			)
		}

		if err := claimTaskTx(ctx, tx, t, actorRole); err != nil {
			return err
		}

		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = 'in_progress', version = version + 1, updated_at = ? WHERE id = ?
		`, now, t.ID); err != nil {
			return err
		}

		if t.ParentID != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}

		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_started", map[string]any{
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

// checkCompletableTx refuses to complete t when an agent holds a for:user task, the task is
// stale without ackStale, blocked externally, has open children without completeChildren,
// or waits on unfinished dependencies.
func checkCompletableTx(ctx context.Context, tx *Tx, t model.Task, actorRole model.OwnerRole, completeChildren, ackStale bool) error {
	if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
		return model.NewAppError(
			model.ErrCodeGuardrailUserTask,
			fmt.Sprintf("%s is assigned to user and cannot be completed autonomously by an agent", t.Key),
			fmt.Sprintf("Present this task/question to the user and record their answer with "+resolveHint+".", t.Key),
		)
	}

	if t.NeedsUpdate && !ackStale {
		return model.NewAppError(
			model.ErrCodeGuardrailStaleTask,
			fmt.Sprintf("%s is marked needs_update (%s)", t.Key, t.NeedsUpdateReason),
			fmt.Sprintf("Review and update the task spec first (ptm_update {task: %q, clear_stale: true}), or pass ack_stale: true.", t.Key),
		)
	}

	extBlocked, err := hasBlockedAncestorOrSelfTx(ctx, tx, t.ID)
	if err != nil {
		return err
	}
	// The user can answer a question whatever became of the work around it (PTM-950).
	answer := t.OwnerRole == model.OwnerUser && t.Status != model.StatusBlocked
	if (extBlocked || t.EffectiveState == model.EffectiveBlockedExternal) && !answer {
		return model.NewAppError(
			model.ErrCodeGuardrailBlocked,
			fmt.Sprintf("%s is blocked externally and cannot be completed", t.Key),
			fmt.Sprintf("Unblock it first with ptm_update {task: %q, action: \"unblock\"}.", t.Key),
		)
	}

	if !t.IsLeaf && t.ChildrenOpen > 0 && !completeChildren {
		return model.NewAppError(
			model.ErrCodeGuardrailComposite,
			fmt.Sprintf("%s still has %d open child task(s)", t.Key, t.ChildrenOpen),
			"Complete all child subtasks first, or pass complete_children: true to mark the whole subtree done.",
		)
	}

	if len(t.BlockingDeps) > 0 {
		var keys []string
		for _, b := range t.BlockingDeps {
			keys = append(keys, b.Key)
		}
		return model.NewAppError(
			model.ErrCodeGuardrailBlocked,
			fmt.Sprintf("%s cannot be completed while dependencies are unfinished: %s", t.Key, strings.Join(keys, ", ")),
			"Complete the blocking dependencies first.",
		)
	}
	return nil
}

// guardHeldForCompletionTx is guardHeldTx for completing t, and with children its subtree. An
// agent passing by_user finishes what the user owns or started, but not another agent's task.
func guardHeldForCompletionTx(ctx context.Context, tx *Tx, t model.Task, byUser, completeChildren bool, callerRole model.OwnerRole) error {
	ids := []int64{t.ID}
	if completeChildren {
		descIDs, err := getDescendantIDsTx(ctx, tx, t.ID, false)
		if err != nil {
			return err
		}
		ids = append(ids, descIDs...)
	}
	if byUser {
		ctx = context.WithValue(ctx, byUserCtxKey{}, true)
	}
	return guardHeldTx(ctx, tx, ids, callerRole, "complete")
}

// completeDescendantsTx marks every open descendant of taskID done (complete_children) and
// returns the descendant ids.
func completeDescendantsTx(ctx context.Context, tx *Tx, taskID int64, actorRole model.OwnerRole, ackStale bool, now string) ([]int64, error) {
	descIDs, err := getDescendantIDsTx(ctx, tx, taskID, false)
	if err != nil || len(descIDs) == 0 {
		return nil, err
	}
	if err := validateSubtreeForCompletionTx(ctx, tx, taskID, descIDs, actorRole, ackStale); err != nil {
		return nil, err
	}
	for _, cid := range descIDs {
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET status = 'done', blocked_reason = '', review_after = '', wait_kind = '', wait_target = '', wait_then = '',
			    completed_at = COALESCE(NULLIF(completed_at,''), ?),
			    needs_update = 0, needs_update_source = NULL, needs_update_origin_id = NULL,
			    needs_update_reason = '', needs_update_at = NULL,
			    version = version + 1, updated_at = ?
			WHERE id = ? AND status NOT IN ('done', 'cancelled')
		`, now, now, cid); err != nil {
			return nil, err
		}
	}
	return descIDs, nil
}

// closeCompletionAttemptsTx closes the open attempts of t and its completed descendants. An
// agent leaf done with no open attempt gets a closed one, so its work is still counted.
func closeCompletionAttemptsTx(ctx context.Context, tx *Tx, t model.Task, descIDs []int64, now string) error {
	for _, cid := range descIDs {
		if _, err := closeOpenAttemptsTx(ctx, tx, cid, model.AttemptDone, now); err != nil {
			return err
		}
	}
	closed, err := closeOpenAttemptsTx(ctx, tx, t.ID, model.AttemptDone, now)
	if err != nil {
		return err
	}
	if closed == 0 && t.OwnerRole != model.OwnerUser && t.IsLeaf {
		ag, err := liveAgentFromCtxTx(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := insertClosedAttemptTx(ctx, tx, t, ag, model.AttemptDone, now, now, now); err != nil {
			return err
		}
	}
	return nil
}

// completionFileChecksTx fills res with the task's file_refs missing from the agent's
// checkout and the open tasks that share its files.
func completionFileChecksTx(ctx context.Context, tx *Tx, t model.Task, res *model.CompleteResult) error {
	if !skipFileRefCheck(ctx) {
		var root string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(root_path, '') FROM projects WHERE id = ?`, t.ProjectID).Scan(&root); err != nil {
			return err
		}
		if name := AgentFrom(ctx); name != "" {
			var wt string
			if err := tx.QueryRowContext(ctx, `SELECT worktree FROM agents WHERE owner_id = ? AND LOWER(name) = LOWER(?) AND left_at IS NULL`, tx.userID, name).Scan(&wt); err == nil && strings.TrimSpace(wt) != "" {
				// The agent's checkout is the only folder that can answer. If this host cannot
				// see it, root_path here is some other copy: skip the check (feedback #17).
				root = ""
				if isLocalDir(wt) {
					root = wt
				}
			}
		}
		res.MissingFileRefs = missingFileRefs(root, t.FileRefs)
	}
	exact, dirs, hubs, err := possiblyStaleTx(ctx, tx, t)
	if err != nil {
		return err
	}
	res.PossiblyStale = exact
	res.PossiblyStaleDirs = dirs
	res.SkippedHubFiles = hubs
	return nil
}

// propagateCompletionTx syncs the ancestors of a just-completed task, fires invalidation
// rules for the tasks completed directly, and records what that flagged and unblocked in res.
func propagateCompletionTx(ctx context.Context, tx *Tx, t model.Task, descIDs []int64, roleStr, nameStr string, res *model.CompleteResult) error {
	completedIDs := append([]int64{t.ID}, descIDs...)
	direct := completedIDs
	flaggedBefore := len(tx.ruleFlagged)
	if t.ParentID != nil {
		autoKeys, autoIDs, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr)
		if err != nil {
			return err
		}
		res.AutoCompleted = autoKeys
		completedIDs = append(completedIDs, autoIDs...)
	}

	// Auto-completed ancestors already fired their rules.
	if err := fireInvalidationRulesTx(ctx, tx, direct, roleStr, nameStr); err != nil {
		return err
	}
	res.FlaggedStale = append([]string(nil), tx.ruleFlagged[flaggedBefore:]...)

	unblocked, err := findNewlyUnblockedTx(ctx, tx, completedIDs)
	if err != nil {
		return err
	}
	res.NewlyUnblocked = unblocked
	return nil
}

// completionPayload is the task_completed activity payload.
func completionPayload(key, resText, recordedBy, roleStr string, res model.CompleteResult, completedChildren int) map[string]any {
	payload := map[string]any{
		"key":            key,
		"resolution":     resText,
		"auto_completed": res.AutoCompleted,
	}
	if recordedBy != roleStr {
		// An agent recorded this on the user's behalf (--by-user); keep who actually ran it.
		payload["recorded_by"] = recordedBy
	}
	if len(res.FlaggedStale) > 0 {
		payload["flagged_stale"] = res.FlaggedStale
	}
	if completedChildren > 0 {
		payload["completed_children"] = completedChildren
	}
	return payload
}

// CompleteTask marks a task done, records its resolution, auto-completes eligible parents,
// and returns newly unblocked downstream tasks.
func (s *Store) CompleteTask(ctx context.Context, projectKey, ref, resolution string, byUser, completeChildren, ackStale bool, actorRole model.OwnerRole, actorName string) (model.CompleteResult, error) {
	recordedBy, _ := normalizeActor(actorRole, actorName)
	callerRole := actorRole
	if byUser {
		actorRole = model.OwnerUser
	}
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var res model.CompleteResult
	var targetKey string

	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, completeChildren); err != nil {
			return err
		}
		tasks := []model.Task{t}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}
		t = tasks[0]

		if err := guardInReview(t, "completed"); err != nil {
			return err
		}
		if t.Status == model.StatusCancelled {
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("%s is cancelled and cannot be completed", t.Key),
				fmt.Sprintf("Reopen it first with "+reopenHint+".", t.Key),
			)
		}
		if t.Status == model.StatusDone && t.OwnerRole == model.OwnerUser {
			if actorRole != model.OwnerUser {
				return model.NewAppError(
					model.ErrCodeGuardrailUserTask,
					fmt.Sprintf("%s is already answered, and only the user can change the answer", t.Key),
					"If the user changed or refined their answer, record it with ptm_resolve (by_user: true): it is added to the resolution as a dated amendment.",
				)
			}
			if err := amendResolutionTx(ctx, tx, t, resolution, recordedBy, roleStr, nameStr); err != nil {
				return err
			}
			targetKey = t.Key
			return nil
		}
		if t.Status == model.StatusDone {
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("%s is already done", t.Key),
				fmt.Sprintf("Reopen it first with "+reopenHint+", or change its resolution with ptm_update {task: %q, resolution}.", t.Key, t.Key),
			)
		}

		if err := checkCompletableTx(ctx, tx, t, actorRole, completeChildren, ackStale); err != nil {
			return err
		}
		if err := guardHeldForCompletionTx(ctx, tx, t, byUser, completeChildren, callerRole); err != nil {
			return err
		}

		now := nowUTC()
		var completedDescIDs []int64
		if completeChildren {
			if completedDescIDs, err = completeDescendantsTx(ctx, tx, t.ID, actorRole, ackStale, now); err != nil {
				return err
			}
		}

		resText := t.Resolution
		if strings.TrimSpace(resolution) != "" {
			resText = strings.TrimSpace(resolution)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET status = 'done', resolution = ?, blocked_reason = '', review_after = '',
			    wait_kind = '', wait_target = '', wait_then = '',
			    completed_at = ?, needs_update = 0, needs_update_source = NULL,
			    needs_update_origin_id = NULL, needs_update_reason = '', needs_update_at = NULL,
			    version = version + 1, updated_at = ?
			WHERE id = ?
		`, resText, now, now, t.ID); err != nil {
			return err
		}
		if err := closeCompletionAttemptsTx(ctx, tx, t, completedDescIDs, now); err != nil {
			return err
		}

		if err := propagateCompletionTx(ctx, tx, t, completedDescIDs, roleStr, nameStr, &res); err != nil {
			return err
		}

		payload := completionPayload(t.Key, resText, recordedBy, roleStr, res, len(completedDescIDs))
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_completed", payload); err != nil {
			return err
		}

		if err := completionFileChecksTx(ctx, tx, t, &res); err != nil {
			return err
		}

		targetKey = t.Key
		return nil
	})
	if err != nil {
		return model.CompleteResult{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, targetKey)
	if err != nil {
		return model.CompleteResult{}, err
	}
	res.Task = detail.Task
	return res, nil
}

// amendResolutionTx records the user's change to the answer of a resolved for:user task: the
// amendment is appended to the resolution under a dated heading, so the original answer stays
// readable, and every open task that depends on it is flagged needs_update, because it was
// planned on the old answer.
func amendResolutionTx(ctx context.Context, tx *Tx, t model.Task, amendment, recordedBy, roleStr, nameStr string) error {
	amendment = strings.TrimSpace(amendment)
	if amendment == "" {
		return validationErr(fmt.Sprintf("%s is already answered; pass the amendment as resolution", t.Key))
	}
	now := nowUTC()
	resText := fmt.Sprintf("Amended %s: %s", now[:10], amendment)
	if prev := strings.TrimSpace(t.Resolution); prev != "" {
		resText = prev + "\n\n" + resText
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET resolution = ?, version = version + 1, updated_at = ? WHERE id = ?`, resText, now, t.ID); err != nil {
		return err
	}
	impacted, err := findImpactedDependentsForSetTx(ctx, tx, []int64{t.ID})
	if err != nil {
		return err
	}
	reason := fmt.Sprintf("The user amended the answer to %s: %s", t.Key, amendment)
	var flagged []string
	for _, dep := range impacted {
		res, err := flagSubtreeTx(ctx, tx, dep.ID, dep.ID, reason, false, roleStr, nameStr)
		if err != nil {
			return err
		}
		flagged = append(flagged, res.FlaggedKeys...)
	}
	payload := map[string]any{
		"key":                 t.Key,
		"amendment":           amendment,
		"previous_resolution": t.Resolution,
	}
	if recordedBy != roleStr {
		payload["recorded_by"] = recordedBy
	}
	if len(flagged) > 0 {
		payload["flagged_stale"] = flagged
	}
	return logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_resolution_amended", payload)
}

// keepOldResolutionTx copies the resolution of a task about to be reopened to a comment, where
// the next worker reads it.
func keepOldResolutionTx(ctx context.Context, tx *Tx, t model.Task, roleStr, nameStr, now string) error {
	old := strings.TrimSpace(t.Resolution)
	if old == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_comments(task_id, author_role, author_name, body, created_at)
		VALUES (?, ?, ?, ?, ?)
	`, t.ID, roleStr, nameStr, fmt.Sprintf("Reopened; it was %s with this resolution:\n\n%s", t.Status, old), now)
	return err
}

// doneAmongTx returns those of ids whose task is done.
func doneAmongTx(ctx context.Context, tx *Tx, ids []int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM tasks WHERE status = 'done' AND id IN (SELECT value FROM json_each(?))`, idList(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// syncAncestorsTx walks upward from startParentID updating composite parent statuses:
// - If a parent has non-cancelled children:
//   - All children done & !needs_update => auto-complete parent (status='done')
//   - Any child open & parent was 'done' => auto-reopen parent (status='todo' or 'in_progress')
//   - Any child is 'in_progress' & parent is 'todo' => bubble up 'in_progress'
//
// - A parent left without children that nobody started itself goes from 'in_progress' to 'todo'.
//
// Returns auto-completed keys and IDs.
func syncAncestorsTx(ctx context.Context, tx *Tx, startParentID *int64, actorRole, actorName string) ([]string, []int64, error) {
	var autoKeys []string
	var autoIDs []int64

	curID := startParentID
	seen := map[int64]bool{}
	for curID != nil {
		// Defense in depth: the parent graph is acyclic by construction (MoveTask and the
		// ancestor checks refuse cycles), but never loop forever if that is ever violated.
		if seen[*curID] {
			return nil, nil, fmt.Errorf("store: parent cycle detected at task id %d", *curID)
		}
		seen[*curID] = true
		var parent model.Task
		var nextParent sql.NullInt64
		var nu int
		var st, owner, kind string
		err := tx.QueryRowContext(ctx, `
			SELECT id, project_id, key, parent_id, status, needs_update, owner_role, kind, resolution
			FROM tasks WHERE id = ?
		`, *curID).Scan(&parent.ID, &parent.ProjectID, &parent.Key, &nextParent, &st, &nu, &owner, &kind, &parent.Resolution)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		parent.Status = model.Status(st)
		parent.NeedsUpdate = nu != 0
		parent.OwnerRole = model.OwnerRole(owner)
		parent.Kind = model.Kind(kind)

		var total, doneCount, inProgressCount int
		err = tx.QueryRowContext(ctx, `
			SELECT
			  COUNT(CASE WHEN status != 'cancelled' THEN 1 END),
			  COUNT(CASE WHEN status = 'done' THEN 1 END),
			  COUNT(CASE WHEN status = 'in_progress' THEN 1 END)
			FROM tasks WHERE parent_id = ?
		`, parent.ID).Scan(&total, &doneCount, &inProgressCount)
		if err != nil {
			return nil, nil, err
		}

		// Cancelled parents stay cancelled, and externally blocked parents keep their block
		// until someone unblocks it.
		if total == 0 && parent.Status == model.StatusInProgress {
			// Its last open child is gone. Unless someone started the parent itself, nobody is
			// working on it: it is a leaf again and ready (PTM-895).
			now := nowUTC()
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET status = 'todo', version = version + 1, updated_at = ?
				WHERE id = ? AND NOT EXISTS (SELECT 1 FROM task_claims WHERE task_id = tasks.id)
			`, now, parent.ID); err != nil {
				return nil, nil, err
			}
		}
		if total > 0 && parent.Status != model.StatusCancelled && parent.Status != model.StatusBlocked {
			now := nowUTC()
			if doneCount == total && !parent.NeedsUpdate {
				// A for:user parent is never closed for the user: once its children are done it
				// waits in the user queue for an answer. The exception is a decision split into
				// sub-decisions the user answered one by one: their answers are the parent's answer.
				resolution := ""
				closeIt := parent.Status != model.StatusDone && parent.OwnerRole != model.OwnerUser
				if parent.Status != model.StatusDone && parent.OwnerRole == model.OwnerUser {
					var err error
					if resolution, closeIt, err = subDecisionRollupTx(ctx, tx, parent); err != nil {
						return nil, nil, err
					}
				}
				if closeIt {
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET status = 'done', completed_at = ?,
						  resolution = CASE WHEN TRIM(resolution) = '' THEN ? ELSE resolution END,
						  version = version + 1, updated_at = ? WHERE id = ?
					`, now, resolution, now, parent.ID); err != nil {
						return nil, nil, err
					}
					autoKeys = append(autoKeys, parent.Key)
					autoIDs = append(autoIDs, parent.ID)
					if err := logActivityTx(ctx, tx, parent.ProjectID, &parent.ID, "system", actorName, "auto_completed", map[string]any{
						"key": parent.Key,
					}); err != nil {
						return nil, nil, err
					}
				}
			} else if doneCount < total {
				if parent.Status == model.StatusDone {
					newStatus := model.StatusTodo
					if inProgressCount > 0 {
						newStatus = model.StatusInProgress
					}
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET status = ?, completed_at = NULL, version = version + 1, updated_at = ? WHERE id = ?
					`, string(newStatus), now, parent.ID); err != nil {
						return nil, nil, err
					}
					if err := logActivityTx(ctx, tx, parent.ProjectID, &parent.ID, "system", actorName, "auto_reopened", map[string]any{
						"key":    parent.Key,
						"status": newStatus,
					}); err != nil {
						return nil, nil, err
					}
				} else if parent.Status == model.StatusTodo && inProgressCount > 0 {
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET status = 'in_progress', version = version + 1, updated_at = ? WHERE id = ?
					`, now, parent.ID); err != nil {
						return nil, nil, err
					}
				} else if parent.Status == model.StatusInProgress && inProgressCount == 0 {
					// No child is in progress any more (reopened, blocked, cancelled or deleted).
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET status = 'todo', version = version + 1, updated_at = ? WHERE id = ?
					`, now, parent.ID); err != nil {
						return nil, nil, err
					}
				}
			}
		}

		if nextParent.Valid {
			v := nextParent.Int64
			curID = &v
		} else {
			curID = nil
		}
	}
	// Last, so a rule aimed at an ancestor cannot stop that ancestor from completing here.
	if err := fireInvalidationRulesTx(ctx, tx, autoIDs, actorRole, actorName); err != nil {
		return nil, nil, err
	}
	return autoKeys, autoIDs, nil
}

// subDecisionRollupTx reports whether a for:user decision or question whose open children are
// all done can close on its own: it can when every non-cancelled child is itself a for:user
// decision or question, so the user answered each part. The returned resolution lists those
// answers, for a parent that has none of its own yet.
func subDecisionRollupTx(ctx context.Context, tx *Tx, parent model.Task) (string, bool, error) {
	if parent.Kind != model.KindDecision && parent.Kind != model.KindQuestion {
		return "", false, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT key, title, kind, owner_role, resolution
		FROM tasks WHERE parent_id = ? AND status != 'cancelled'
		ORDER BY sort_order ASC, task_num ASC
	`, parent.ID)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	var b strings.Builder
	b.WriteString("Resolved from its sub-decisions:")
	n := 0
	for rows.Next() {
		var key, title, kind, owner, res string
		if err := rows.Scan(&key, &title, &kind, &owner, &res); err != nil {
			return "", false, err
		}
		k := model.Kind(kind)
		if model.OwnerRole(owner) != model.OwnerUser || (k != model.KindDecision && k != model.KindQuestion) {
			return "", false, nil
		}
		fmt.Fprintf(&b, "\n- %s %s", key, strings.TrimSpace(title))
		if r := strings.TrimSpace(res); r != "" {
			fmt.Fprintf(&b, ": %s", r)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	return b.String(), n > 0, nil
}

func maybeAutoCompleteTaskTx(ctx context.Context, tx *Tx, taskID int64, actorRole, actorName string) ([]string, []int64, error) {
	return syncAncestorsTx(ctx, tx, &taskID, actorRole, actorName)
}

func findNewlyUnblockedTx(ctx context.Context, tx *Tx, completedIDs []int64) ([]model.TaskRef, error) {
	if len(completedIDs) == 0 {
		return nil, nil
	}
	// Find direct dependents of completedIDs (and their open leaf descendants), then evaluate effective readiness.
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT td.task_id FROM task_dependencies td WHERE td.depends_on_id IN (SELECT value FROM json_each(?))
	`, idList(completedIDs))
	if err != nil {
		return nil, err
	}
	var candidateRootIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		candidateRootIDs = append(candidateRootIDs, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(candidateRootIDs) == 0 {
		return nil, nil
	}

	g, err := loadGraphTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	// Only load and evaluate the candidate subtrees, not every open task in the database.
	candidateSet := make(map[int64]bool)
	var candIDs []int64
	for _, root := range candidateRootIDs {
		for _, id := range collectSubtreeIDs(root, g.childrenOf) {
			if !candidateSet[id] {
				candidateSet[id] = true
				candIDs = append(candIDs, id)
			}
		}
	}
	candTasks, err := queryTasksTx(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+
		` WHERE t.status = 'todo' AND t.id IN (SELECT value FROM json_each(?)) ORDER BY t.priority ASC, t.task_num ASC`, idList(candIDs))
	if err != nil {
		return nil, err
	}
	if err := computeEffectiveStatesTx(ctx, tx, candTasks); err != nil {
		return nil, err
	}

	var out []model.TaskRef
	for _, t := range candTasks {
		if t.EffectiveState == model.EffectiveReady {
			out = append(out, model.TaskRef{
				ID:         t.ID,
				Key:        t.Key,
				Title:      t.Title,
				Status:     t.Status,
				OwnerRole:  t.OwnerRole,
				Kind:       t.Kind,
				Priority:   t.Priority,
				Difficulty: t.Difficulty,
			})
		}
	}
	return out, nil
}

func validateSubtreeForCompletionTx(ctx context.Context, tx *Tx, rootID int64, descIDs []int64, actorRole model.OwnerRole, ackStale bool) error {
	subtreeSet := make(map[int64]bool, len(descIDs)+1)
	subtreeSet[rootID] = true
	for _, id := range descIDs {
		subtreeSet[id] = true
	}

	descTasks, err := queryTasksTx(ctx, tx, `
		SELECT `+taskSelectCols+taskFromJoins+`
		WHERE t.id IN (SELECT value FROM json_each(?))
		ORDER BY t.task_num ASC
	`, idList(descIDs))
	if err != nil {
		return err
	}
	if err := computeEffectiveStatesTx(ctx, tx, descTasks); err != nil {
		return err
	}

	for _, d := range descTasks {
		if d.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("cannot complete subtree: child %s is assigned to user", d.Key),
				fmt.Sprintf("Present user tasks to the user and record their answer with "+resolveHint+".", d.Key),
			)
		}
		if d.NeedsUpdate && !ackStale {
			return model.NewAppError(
				model.ErrCodeGuardrailStaleTask,
				fmt.Sprintf("cannot complete subtree: child %s is marked needs_update (%s)", d.Key, d.NeedsUpdateReason),
				"Refresh/clear stale child tasks first, or pass ack_stale: true.",
			)
		}
		if d.Status == model.StatusBlocked || d.EffectiveState == model.EffectiveBlockedExternal {
			return model.NewAppError(
				model.ErrCodeGuardrailBlocked,
				fmt.Sprintf("cannot complete subtree: child %s is blocked externally", d.Key),
				"Unblock child "+d.Key+" first.",
			)
		}
		var extDeps []string
		for _, b := range d.BlockingDeps {
			if !subtreeSet[b.ID] {
				extDeps = append(extDeps, b.Key)
			}
		}
		if len(extDeps) > 0 {
			return model.NewAppError(
				model.ErrCodeGuardrailBlocked,
				fmt.Sprintf("cannot complete subtree: child %s is blocked by unfinished external dependencies: %s", d.Key, strings.Join(extDeps, ", ")),
				"Complete the external blocking dependencies first.",
			)
		}
	}
	return nil
}

func ensureNoUserOwnedInIDsTx(ctx context.Context, tx *Tx, ids []int64, parentKey, action string) error {
	if len(ids) == 0 {
		return nil
	}
	var userKey string
	err := tx.QueryRowContext(ctx, `
		SELECT key FROM tasks WHERE id IN (SELECT value FROM json_each(?)) AND owner_role = 'user' LIMIT 1
	`, idList(ids)).Scan(&userKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return model.NewAppError(
		model.ErrCodeGuardrailUserTask,
		fmt.Sprintf("cannot %s %s because descendant %s is assigned to user", action, parentKey, userKey),
		"Present user tasks to the user; only they can change them.",
	)
}
