package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// FlagNeedsUpdate marks the target task and all non-terminal descendants recursively as needs_update.
// Pre-existing 'direct' flags on descendants are preserved. Optionally includes done descendants or
// cascades into transitive downstream dependents.
func (s *Store) FlagNeedsUpdate(ctx context.Context, projectKey, ref, reason string, includeDone, cascadeDependents bool, actorRole model.OwnerRole, actorName string) (model.FlagUpdateResult, error) {
	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		return model.FlagUpdateResult{}, model.NewAppError(model.ErrCodeValidation, "a reason is required when flagging needs_update", "Pass --reason \"...\" explaining what code change invalidated this task.")
	}
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var out model.FlagUpdateResult

	err := s.withTx(ctx, func(tx *Tx) error {
		root, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}

		res, err := flagSubtreeTx(ctx, tx, root.ID, cleanReason, includeDone, roleStr, nameStr)
		if err != nil {
			return err
		}
		out = res

		if cascadeDependents && len(res.ImpactedDependents) > 0 {
			seen := make(map[string]bool, len(res.FlaggedKeys))
			for _, k := range res.FlaggedKeys {
				seen[k] = true
			}
			queue := append([]model.TaskRef(nil), res.ImpactedDependents...)
			var finalImpacted []model.TaskRef
			seenImpacted := make(map[string]bool)

			for len(queue) > 0 {
				dep := queue[0]
				queue = queue[1:]
				if seen[dep.Key] {
					continue
				}
				seen[dep.Key] = true
				subRes, err := flagSubtreeTx(ctx, tx, dep.ID, fmt.Sprintf("Upstream dependency %s marked needs_update: %s", root.Key, cleanReason), includeDone, roleStr, nameStr)
				if err != nil {
					return err
				}
				for _, fk := range subRes.FlaggedKeys {
					if !seen[fk] {
						seen[fk] = true
					}
					out.FlaggedKeys = append(out.FlaggedKeys, fk)
				}
				out.AlreadyDirectKeys = append(out.AlreadyDirectKeys, subRes.AlreadyDirectKeys...)
				if !seenImpacted[dep.Key] {
					seenImpacted[dep.Key] = true
					finalImpacted = append(finalImpacted, dep)
				}
				for _, nextDep := range subRes.ImpactedDependents {
					if !seen[nextDep.Key] {
						queue = append(queue, nextDep)
					}
				}
			}
			out.ImpactedDependents = finalImpacted
		}

		return nil
	})
	return out, err
}

// ClearNeedsUpdate clears the needs_update flag on a task, and optionally recursively on
// descendants whose staleness originated from that task (or all descendants with forceAll=true).
func (s *Store) ClearNeedsUpdate(ctx context.Context, projectKey, ref string, recursive, forceAll bool, note string, actorRole model.OwnerRole, actorName string) (model.ClearUpdateResult, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var out model.ClearUpdateResult

	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		now := nowUTC()

		if t.NeedsUpdate {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET needs_update = 0, needs_update_source = NULL, needs_update_origin_id = NULL,
				    needs_update_reason = '', needs_update_at = NULL,
				    version = version + 1, updated_at = ?
				WHERE id = ?
			`, now, t.ID); err != nil {
				return err
			}
			out.ClearedKeys = append(out.ClearedKeys, t.Key)
		}

		if recursive {
			descIDs, err := getDescendantIDsTx(ctx, tx, t.ID, true)
			if err != nil {
				return err
			}
			for _, cid := range descIDs {
				var cKey string
				var cNU int
				var cSrc sql.NullString
				var cOrig sql.NullInt64
				if err := tx.QueryRowContext(ctx, `
					SELECT key, needs_update, needs_update_source, needs_update_origin_id
					FROM tasks WHERE id = ?
				`, cid).Scan(&cKey, &cNU, &cSrc, &cOrig); err != nil {
					return err
				}
				if cNU == 0 {
					continue
				}
				// Preserve independent direct flags unless forceAll or originated from t.
				if !forceAll && cSrc.String == string(model.StaleDirect) && (!cOrig.Valid || cOrig.Int64 != t.ID) {
					out.SkippedDirect = append(out.SkippedDirect, cKey)
					continue
				}
				if !forceAll && cOrig.Valid && cOrig.Int64 != t.ID {
					out.SkippedDirect = append(out.SkippedDirect, cKey)
					continue
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks
					SET needs_update = 0, needs_update_source = NULL, needs_update_origin_id = NULL,
					    needs_update_reason = '', needs_update_at = NULL,
					    version = version + 1, updated_at = ?
					WHERE id = ?
				`, now, cid); err != nil {
					return err
				}
				out.ClearedKeys = append(out.ClearedKeys, cKey)
			}
		}

		if strings.TrimSpace(note) != "" {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO task_comments(task_id, author_user_id, author_role, author_name, body, created_at)
				VALUES (?, ?, ?, ?, ?, ?)
			`, t.ID, tx.userID, roleStr, nameStr, "Cleared needs_update: "+strings.TrimSpace(note), now); err != nil {
				return err
			}
		}

		autoKeys, _, err := syncAncestorsTx(ctx, tx, &t.ID, roleStr, nameStr)
		if err != nil {
			return err
		}
		out.AutoCompleted = autoKeys

		return logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "cleared_needs_update", map[string]any{
			"key":       t.Key,
			"cleared":   out.ClearedKeys,
			"recursive": recursive,
			"note":      strings.TrimSpace(note),
		})
	})
	return out, err
}

// ListStale returns all tasks flagged needs_update, grouped by their originating root task.
func (s *Store) ListStale(ctx context.Context, projectKey string, allProjects, directOnly bool) ([]model.StaleGroup, error) {
	var groups []model.StaleGroup
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var where []string
		var args []any

		where = append(where, ownedBy, "t.needs_update = 1")
		args = append(args, tx.userID)
		if directOnly {
			where = append(where, "t.needs_update_source = 'direct'")
		}
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, projectKey)
			if err != nil {
				return err
			}
			where = append(where, "t.project_id = ?")
			args = append(args, p.ID)
		} else {
			where = append(where, "p.archived = 0")
		}

		tasks, err := queryTasksTx(ctx, tx, `
			SELECT `+taskSelectCols+taskFromJoins+`
			WHERE `+strings.Join(where, " AND ")+`
			ORDER BY t.needs_update_at DESC, t.task_num ASC
		`, args...)
		if err != nil {
			return err
		}
		if err := loadTagsForTasksTx(ctx, tx, tasks); err != nil {
			return err
		}
		if err := computeEffectiveStatesTx(ctx, tx, tasks); err != nil {
			return err
		}

		taskByID := make(map[int64]model.Task, len(tasks))
		for _, t := range tasks {
			taskByID[t.ID] = t
		}

		groupMap := make(map[int64]*model.StaleGroup)
		var order []int64
		for _, t := range tasks {
			var origID int64
			if t.NeedsUpdateOriginID != nil {
				origID = *t.NeedsUpdateOriginID
			}
			g, ok := groupMap[origID]
			if !ok {
				g = &model.StaleGroup{}
				if origID > 0 {
					if orig, exists := taskByID[origID]; exists {
						oc := orig
						g.Origin = &oc
					} else if orig, err := scanTaskByQuery(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.id = ?`, origID); err == nil {
						g.Origin = &orig
					}
				}
				groupMap[origID] = g
				order = append(order, origID)
			}
			g.Tasks = append(g.Tasks, t)
		}

		groups = make([]model.StaleGroup, 0, len(order))
		for _, oid := range order {
			groups = append(groups, *groupMap[oid])
		}
		return nil
	})
	return groups, err
}
