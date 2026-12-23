package store

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"ptm/internal/model"
)

// UpdateTaskInput defines partial updates for an existing task.
type UpdateTaskInput struct {
	Title              *string                `json:"title,omitempty"`
	Description        *string                `json:"description,omitempty"`
	AcceptanceCriteria *string                `json:"acceptance_criteria,omitempty"`
	Kind               *model.Kind            `json:"kind,omitempty"`
	OwnerRole          *model.OwnerRole       `json:"owner_role,omitempty"`
	Priority           *model.Priority        `json:"priority,omitempty"`
	Difficulty         *model.Difficulty      `json:"difficulty,omitempty"`
	FileRefs           *[]string              `json:"file_refs,omitempty"`
	VerifyCmds         *[]string              `json:"verify_cmds,omitempty"`
	FileScopePolicy    *model.FileScopePolicy `json:"file_scope_policy,omitempty"`
	Tags               *[]string              `json:"tags,omitempty"`
	Refs               []InlineRefInput       `json:"refs,omitempty"`
	Resolution         *string                `json:"resolution,omitempty"`
	SortOrder          *float64               `json:"sort_order,omitempty"`
	ClearUpdate        bool                   `json:"clear_update,omitempty"`
	ExpectedVersion    *int64                 `json:"expected_version,omitempty"`
	// ReviewAfter sets (YYYY-MM-DD) or clears ("") the review date of a blocked task.
	ReviewAfter *string         `json:"review_after,omitempty"`
	ActorRole   model.OwnerRole `json:"-"`
	ActorName   string          `json:"-"`
}

func checkVersion(t model.Task, expected int64) error {
	if t.Version == expected {
		return nil
	}
	return model.NewAppError(
		model.ErrCodeVersionMismatch,
		fmt.Sprintf("version conflict on %s: expected %d, actual %d", t.Key, expected, t.Version),
		"Fetch the latest task state and retry.",
	)
}

// CheckTaskVersion refuses with VERSION_MISMATCH when the task is not at version expected: the
// check of expected_version for a change made of several store calls.
func (s *Store) CheckTaskVersion(ctx context.Context, projectKey, ref string, expected int64) error {
	return s.withReadTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		return checkVersion(t, expected)
	})
}

// checkTaskUpdateAllowed enforces expected_version and the for:user guardrails of UpdateTask.
func checkTaskUpdateAllowed(t model.Task, in UpdateTaskInput) error {
	if in.ExpectedVersion != nil {
		if err := checkVersion(t, *in.ExpectedVersion); err != nil {
			return err
		}
	}
	if in.Resolution != nil || in.Kind != nil {
		if err := guardUserOwned(t, in.ActorRole, "have its resolution or kind changed"); err != nil {
			return err
		}
	}
	if t.OwnerRole == model.OwnerUser && in.OwnerRole != nil && *in.OwnerRole != model.OwnerUser && in.ActorRole != model.OwnerUser {
		return model.NewAppError(
			model.ErrCodeGuardrailUserTask,
			fmt.Sprintf("%s is assigned to user and cannot be reassigned to %s by an agent", t.Key, *in.OwnerRole),
			"Only the user can reassign a for:user task.",
		)
	}
	return nil
}

// applyTaskUpdateFields validates the fields set in in and copies them onto t.
func applyTaskUpdateFields(t *model.Task, in UpdateTaskInput) error {
	if in.Title != nil {
		title := strings.TrimSpace(*in.Title)
		if title == "" {
			return validationErr("task title cannot be empty")
		}
		t.Title = title
	}
	if in.Description != nil {
		t.Description = strings.TrimSpace(*in.Description)
	}
	if in.AcceptanceCriteria != nil {
		t.AcceptanceCriteria = strings.TrimSpace(*in.AcceptanceCriteria)
	}
	if in.Kind != nil {
		if !in.Kind.Valid() {
			return validationErr(fmt.Sprintf("invalid kind %q", *in.Kind))
		}
		t.Kind = *in.Kind
	}
	if in.OwnerRole != nil {
		if !in.OwnerRole.Valid() {
			return validationErr(fmt.Sprintf("invalid owner_role %q", *in.OwnerRole))
		}
		t.OwnerRole = *in.OwnerRole
	}
	if in.Priority != nil {
		if !in.Priority.Valid() {
			return validationErr(fmt.Sprintf("invalid priority %d", *in.Priority))
		}
		t.Priority = *in.Priority
	}
	if in.Difficulty != nil {
		d, err := model.NormalizeDifficulty(string(*in.Difficulty))
		if err != nil {
			return err
		}
		t.Difficulty = d
	}
	if in.FileRefs != nil {
		t.FileRefs = *in.FileRefs
	}
	if in.VerifyCmds != nil {
		t.VerifyCmds = *in.VerifyCmds
	}
	if in.FileScopePolicy != nil {
		p, err := model.NormalizeFileScopePolicy(string(*in.FileScopePolicy))
		if err != nil {
			return err
		}
		t.FileScopePolicy = p
	}
	if in.Resolution != nil {
		t.Resolution = strings.TrimSpace(*in.Resolution)
	}
	if in.SortOrder != nil {
		t.SortOrder = *in.SortOrder
	}
	if in.ReviewAfter != nil {
		d, err := NormalizeReviewDate(*in.ReviewAfter)
		if err != nil {
			return err
		}
		if d != "" && t.Status != model.StatusBlocked {
			return model.NewAppError(model.ErrCodeValidation,
				fmt.Sprintf("%s is %s; review_after only applies to blocked tasks", t.Key, t.Status),
				fmt.Sprintf("Block it with a reason and review date (ptm_update {task: %q, action: \"block\", reason, review_after}), or add a dependency on the work it waits for.", t.Key))
		}
		t.ReviewAfter = d
	}
	return nil
}

// writeUpdatedTaskTx stores t's editable columns, clearing needs_update when clearUpdate.
func writeUpdatedTaskTx(ctx context.Context, tx *Tx, t model.Task, clearUpdate bool, now string) error {
	needsUpdateInt := 0
	if t.NeedsUpdate {
		needsUpdateInt = 1
	}
	var staleSrc any
	if t.NeedsUpdateSource != "" {
		staleSrc = string(t.NeedsUpdateSource)
	}
	var originID any
	if t.NeedsUpdateOriginID != nil {
		originID = *t.NeedsUpdateOriginID
	}
	var staleAt any
	if t.NeedsUpdateAt != "" {
		staleAt = t.NeedsUpdateAt
	}
	if clearUpdate {
		needsUpdateInt = 0
		staleSrc = nil
		originID = nil
		t.NeedsUpdateReason = ""
		staleAt = nil
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET title = ?, description = ?, acceptance_criteria = ?, kind = ?, owner_role = ?,
		    priority = ?, difficulty = ?, file_refs = ?, verify_cmds = ?, file_scope_policy = ?, resolution = ?, sort_order = ?,
		    needs_update = ?, needs_update_source = ?, needs_update_origin_id = ?,
		    needs_update_reason = ?, needs_update_at = ?, review_after = ?,
		    version = version + 1, updated_at = ?
		WHERE id = ?
	`, t.Title, t.Description, t.AcceptanceCriteria, string(t.Kind), string(t.OwnerRole),
		int(t.Priority), string(t.Difficulty), marshalFileRefs(t.FileRefs), marshalVerifyCmds(t.VerifyCmds), string(t.FileScopePolicy), t.Resolution, t.SortOrder,
		needsUpdateInt, staleSrc, originID, t.NeedsUpdateReason, staleAt, t.ReviewAfter,
		now, t.ID); err != nil {
		return err
	}
	return nil
}

// taskUpdatedPayload is the activity log's record of an update: the fields that changed, and for
// those that hold the plan what they held before, so a careless overwrite can be undone (PTM-899).
type taskUpdatedPayload struct {
	Key         string         `json:"key"`
	ClearUpdate bool           `json:"clear_update"`
	Fields      []string       `json:"fields,omitempty"`
	Previous    map[string]any `json:"previous,omitempty"`
}

// taskTextChanges compares two versions of a task, but for its tags and references.
func taskTextChanges(before, after model.Task) (fields []string, previous map[string]any) {
	previous = map[string]any{}
	for _, f := range []struct {
		name     string
		was, is  any
		keepPrev bool
	}{
		{"title", before.Title, after.Title, true},
		{"description", before.Description, after.Description, true},
		{"acceptance_criteria", before.AcceptanceCriteria, after.AcceptanceCriteria, true},
		{"resolution", before.Resolution, after.Resolution, true},
		{"kind", before.Kind, after.Kind, false},
		{"owner_role", before.OwnerRole, after.OwnerRole, false},
		{"priority", before.Priority, after.Priority, false},
		{"difficulty", before.Difficulty, after.Difficulty, false},
		{"file_scope_policy", before.FileScopePolicy, after.FileScopePolicy, false},
		{"sort_order", before.SortOrder, after.SortOrder, false},
		{"review_after", before.ReviewAfter, after.ReviewAfter, false},
	} {
		if f.was == f.is {
			continue
		}
		fields = append(fields, f.name)
		if f.keepPrev {
			previous[f.name] = f.was
		}
	}
	for _, f := range []struct {
		name    string
		was, is []string
	}{{"file_refs", before.FileRefs, after.FileRefs}, {"verify_cmds", before.VerifyCmds, after.VerifyCmds}} {
		if !slices.Equal(f.was, f.is) {
			fields = append(fields, f.name)
			previous[f.name] = append([]string{}, f.was...)
		}
	}
	return fields, previous
}

// UpdateTask applies partial updates to a task, optionally clearing needs_update atomically.
func (s *Store) UpdateTask(ctx context.Context, projectKey, ref string, in UpdateTaskInput) (model.Task, error) {
	normRefs, err := normalizeInlineRefs(in.Refs)
	if err != nil {
		return model.Task{}, err
	}
	actorRole, actorName := normalizeActor(in.ActorRole, in.ActorName)
	var updatedKey string

	err = s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := checkTaskUpdateAllowed(t, in); err != nil {
			return err
		}
		before := t
		if err := applyTaskUpdateFields(&t, in); err != nil {
			return err
		}
		if err := recordUserTaskEditTx(ctx, tx, before, t, actorRole, actorName); err != nil {
			return err
		}
		now := nowUTC()
		if err := writeUpdatedTaskTx(ctx, tx, t, in.ClearUpdate, now); err != nil {
			return err
		}

		fields, previous := taskTextChanges(before, t)
		if in.Tags != nil {
			tagged := []model.Task{before, t}
			if err := loadTagsForTasksTx(ctx, tx, tagged[:1]); err != nil {
				return err
			}
			if err := setTaskTagsTx(ctx, tx, t.ProjectID, t.ID, *in.Tags); err != nil {
				return err
			}
			if err := loadTagsForTasksTx(ctx, tx, tagged[1:]); err != nil {
				return err
			}
			if !slices.Equal(tagged[0].Tags, tagged[1].Tags) {
				fields = append(fields, "tags")
			}
		}

		for _, r := range normRefs {
			toTask, err := resolveTaskTx(ctx, tx, t.ProjectKey, r.to)
			if err != nil {
				return err
			}
			if err := upsertReferenceTx(ctx, tx, t.ID, toTask.ID, t.Key, r.rt, r.note, now); err != nil {
				return err
			}
		}
		if len(normRefs) > 0 {
			fields = append(fields, "refs")
		}

		if in.ClearUpdate {
			if _, _, err := maybeAutoCompleteTaskTx(ctx, tx, t.ID, actorRole, actorName); err != nil {
				return err
			}
		}

		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, actorRole, actorName, "task_updated", taskUpdatedPayload{
			Key: t.Key, ClearUpdate: in.ClearUpdate, Fields: fields, Previous: previous,
		}); err != nil {
			return err
		}
		updatedKey = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, updatedKey)
	if err != nil {
		return model.Task{}, err
	}
	return detail.Task, nil
}

// DeleteTask deletes a task (refusing if it has non-cancelled children unless cascade=true)
// and returns the canonical task key, the descendants deleted with it, and the open tasks
// that depended on the deleted subtree: their dependency edges are removed with it, so they may become ready.
//
// Deleting a prerequisite drops its dependency edges, so open dependents may suddenly look
// ready. An agent must pass force to do that; users may, and both get the dependents back.
func (s *Store) DeleteTask(ctx context.Context, projectKey, ref string, cascade, force bool, actorRole model.OwnerRole, actorName string) (model.DeleteResult, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	out := model.DeleteResult{RemovedSubtasks: []string{}, ImpactedDependents: []model.TaskRef{}}
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, true); err != nil {
			return err
		}
		if actorRole != model.OwnerUser {
			if err := guardInReview(t, "deleted by an agent"); err != nil {
				return err
			}
		}
		if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return model.NewAppError(
				model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is assigned to user and cannot be deleted autonomously by an agent", t.Key),
				"Present this task to the user; only they can change it.",
			)
		}
		var childCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM tasks WHERE parent_id = ? AND status != 'cancelled'`, t.ID).Scan(&childCount); err != nil {
			return err
		}
		if childCount > 0 && !cascade {
			return model.NewAppError(
				model.ErrCodeGuardrailComposite,
				fmt.Sprintf("%s has %d child subtask(s)", t.Key, childCount),
				"Pass cascade: true to delete the entire subtree, or move/delete children first.",
			)
		}

		allDescIDs, err := getDescendantIDsTx(ctx, tx, t.ID, true)
		if err != nil {
			return err
		}
		if actorRole != model.OwnerUser {
			if err := ensureNoUserOwnedInIDsTx(ctx, tx, allDescIDs, t.Key, "delete"); err != nil {
				return err
			}
		}

		// Promote any surviving stale tasks whose needs_update_origin_id is being deleted so they are not orphaned.
		deletedIDs := append([]int64{t.ID}, allDescIDs...)
		if err := guardHeldTx(ctx, tx, deletedIDs, actorRole, "delete"); err != nil {
			return err
		}
		if err := promoteOrphanedStaleOriginsTx(ctx, tx, deletedIDs); err != nil {
			return err
		}
		impacted, err := findImpactedDependentsForSetTx(ctx, tx, deletedIDs)
		if err != nil {
			return err
		}
		if len(impacted) > 0 && actorRole != model.OwnerUser && !force {
			keys := make([]string, 0, len(impacted))
			for _, d := range impacted {
				keys = append(keys, d.Key)
			}
			return model.NewAppError(
				model.ErrCodeConflict,
				fmt.Sprintf("%s has open dependents that would lose this dependency: %s", t.Key, strings.Join(keys, ", ")),
				"Cancel it instead (they stay recorded and get flagged), remove the dependencies first, or pass force: true to delete anyway.",
			)
		}

		// The parent_id foreign key cascades, so every descendant goes with the task.
		for _, id := range allDescIDs {
			var key string
			if err := tx.QueryRowContext(ctx, `SELECT key FROM tasks WHERE id = ?`, id).Scan(&key); err != nil {
				return err
			}
			out.RemovedSubtasks = append(out.RemovedSubtasks, key)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, t.ID); err != nil {
			return err
		}
		if t.ParentID != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}
		out.Deleted = t.Key
		out.ImpactedDependents = append(out.ImpactedDependents, impacted...)
		impactedKeys := make([]string, 0, len(impacted))
		for _, d := range impacted {
			impactedKeys = append(impactedKeys, d.Key)
		}
		return logActivityTx(ctx, tx, t.ProjectID, nil, roleStr, nameStr, "task_deleted", map[string]any{
			"key":                 t.Key,
			"title":               t.Title,
			"cascade":             cascade,
			"force":               force,
			"impacted_dependents": impactedKeys,
			"removed_subtasks":    out.RemovedSubtasks,
		})
	})
	return out, err
}

// MoveTask changes a task's parent_id (or moves it to top-level when newParentRef is "" or "none"),
// checking for cycles/deadlocks in the combined graph and syncing both old and new ancestor chains.
func (s *Store) MoveTask(ctx context.Context, projectKey, ref, newParentRef string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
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
		oldParentID := t.ParentID
		oldAncestors, err := ancestorIDsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		var newParentID int64
		var newParentVal any

		np := strings.TrimSpace(newParentRef)
		if np != "" && !strings.EqualFold(np, "none") && !strings.EqualFold(np, "root") {
			pTask, err := resolveWritableTaskTx(ctx, tx, projectKey, np)
			if err != nil {
				return err
			}
			if pTask.ProjectID != t.ProjectID {
				return validationErr("cannot move task across projects")
			}
			if err := ensureNotInCancelledTx(ctx, tx, pTask, "cannot move under"); err != nil {
				return err
			}
			if err := guardHeldTx(ctx, tx, []int64{pTask.ID}, actorRole, "move a task under"); err != nil {
				return err
			}
			newParentID = pTask.ID
			newParentVal = pTask.ID
		}

		if err := validateCombinedGraphTx(ctx, tx, nil, &[2]int64{t.ID, newParentID}); err != nil {
			return err
		}

		now := nowUTC()
		if err := keepUserGatesTx(ctx, tx, actorRole, func() error {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET parent_id = ?, version = version + 1, updated_at = ? WHERE id = ?
			`, newParentVal, now, t.ID); err != nil {
				return err
			}
			if err := reconcileInheritedStalenessTx(ctx, tx, t.ID, oldAncestors); err != nil {
				return err
			}
			if oldParentID != nil {
				if _, _, err := syncAncestorsTx(ctx, tx, oldParentID, roleStr, nameStr); err != nil {
					return err
				}
			}
			if newParentID > 0 {
				if _, _, err := syncAncestorsTx(ctx, tx, &newParentID, roleStr, nameStr); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}

		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_moved", map[string]any{
			"key":        t.Key,
			"new_parent": np,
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

// AddComment appends a comment to a task.
func (s *Store) AddComment(ctx context.Context, projectKey, ref, body string, authorRole model.OwnerRole, authorName string) (model.Comment, error) {
	var out model.Comment
	err := s.withTx(ctx, func(tx *Tx) (err error) {
		out, err = addCommentTx(ctx, tx, projectKey, ref, body, authorRole, authorName)
		return err
	})
	return out, err
}

func addCommentTx(ctx context.Context, tx *Tx, projectKey, ref, body string, authorRole model.OwnerRole, authorName string) (model.Comment, error) {
	clean := strings.TrimSpace(body)
	if clean == "" {
		return model.Comment{}, validationErr("comment body cannot be empty")
	}
	roleStr, nameStr := normalizeActor(authorRole, authorName)
	t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
	if err != nil {
		return model.Comment{}, err
	}
	now := nowUTC()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO task_comments(task_id, author_user_id, author_role, author_name, body, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, t.ID, tx.userID, roleStr, nameStr, clean, now)
	if err != nil {
		return model.Comment{}, err
	}
	id, _ := res.LastInsertId()
	out := model.Comment{
		ID:         id,
		TaskID:     t.ID,
		TaskKey:    t.Key,
		AuthorRole: model.OwnerRole(roleStr),
		AuthorName: nameStr,
		Body:       clean,
		CreatedAt:  now,
	}
	return out, logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "comment_added", map[string]any{
		"key": t.Key,
	})
}
