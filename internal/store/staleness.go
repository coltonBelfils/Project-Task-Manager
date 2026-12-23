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
		return model.FlagUpdateResult{}, model.NewAppError(model.ErrCodeValidation, "a reason is required when flagging needs_update", "Say what code change invalidated this task, such as flag_stale: \"what changed\".")
	}
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var out model.FlagUpdateResult

	err := s.withTx(ctx, func(tx *Tx) error {
		root, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}

		if root.Status == model.StatusCancelled {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s is cancelled", root.Key), "Reopen it first if its plan needs revisiting.")
		}
		out, err = flagWithDependentsTx(ctx, tx, root.ID, cleanReason, includeDone, cascadeDependents, roleStr, nameStr)
		return err
	})
	return out, err
}

// flagWithDependentsTx flags rootID's subtree and, with cascadeDependents, everything downstream of it.
func flagWithDependentsTx(ctx context.Context, tx *Tx, rootID int64, reason string, includeDone, cascadeDependents bool, roleStr, nameStr string) (model.FlagUpdateResult, error) {
	res, err := flagSubtreeTx(ctx, tx, rootID, rootID, reason, includeDone, roleStr, nameStr)
	if err != nil {
		return res, err
	}
	out := res

	if cascadeDependents && len(res.ImpactedDependents) > 0 {
		seen := make(map[string]bool, len(res.FlaggedKeys))
		for _, k := range res.FlaggedKeys {
			seen[k] = true
		}
		visited := map[string]bool{}
		queue := append([]model.TaskRef(nil), res.ImpactedDependents...)
		var finalImpacted []model.TaskRef
		cascadeReason := fmt.Sprintf("Upstream dependency %s marked needs_update: %s", res.RootKey, reason)
		for len(queue) > 0 {
			dep := queue[0]
			queue = queue[1:]
			if visited[dep.Key] {
				continue
			}
			visited[dep.Key] = true
			finalImpacted = append(finalImpacted, dep)
			subRes, err := flagSubtreeTx(ctx, tx, dep.ID, rootID, cascadeReason, includeDone, roleStr, nameStr)
			if err != nil {
				return out, err
			}
			for _, fk := range subRes.FlaggedKeys {
				if !seen[fk] {
					seen[fk] = true
					out.FlaggedKeys = append(out.FlaggedKeys, fk)
				}
			}
			for _, k := range subRes.AlreadyDirectKeys {
				if !seen[k] {
					seen[k] = true
					out.AlreadyDirectKeys = append(out.AlreadyDirectKeys, k)
				}
			}
			for _, nextDep := range subRes.ImpactedDependents {
				if !visited[nextDep.Key] {
					queue = append(queue, nextDep)
				}
			}
		}
		out.ImpactedDependents = finalImpacted
	}
	return out, nil
}

// ClearNeedsUpdate clears the needs_update flag on a task, and optionally recursively on
// descendants whose staleness originated from that task (or all descendants with forceAll=true).
func (s *Store) ClearNeedsUpdate(ctx context.Context, projectKey, ref string, recursive, forceAll bool, note string, actorRole model.OwnerRole, actorName string) (model.ClearUpdateResult, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var out model.ClearUpdateResult

	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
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

		var clearedDesc []int64
		if recursive {
			// Propagated flags whose origin is t or one of its ancestors were reviewed with t.
			// Flags that originate inside the subtree (a descendant flagged on its own) are kept.
			reviewed := map[int64]bool{t.ID: true}
			for pid := t.ParentID; pid != nil; {
				reviewed[*pid] = true
				var next sql.NullInt64
				if err := tx.QueryRowContext(ctx, `SELECT parent_id FROM tasks WHERE id = ?`, *pid).Scan(&next); err != nil {
					return err
				}
				if !next.Valid {
					break
				}
				v := next.Int64
				pid = &v
			}
			descIDs, err := getDescendantIDsTx(ctx, tx, t.ID, true)
			if err != nil {
				return err
			}
			for _, cid := range descIDs {
				var cKey string
				var cNU int
				var cOrig sql.NullInt64
				if err := tx.QueryRowContext(ctx, `
					SELECT key, needs_update, needs_update_origin_id
					FROM tasks WHERE id = ?
				`, cid).Scan(&cKey, &cNU, &cOrig); err != nil {
					return err
				}
				if cNU == 0 {
					continue
				}
				if !forceAll && (!cOrig.Valid || !reviewed[cOrig.Int64]) {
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
				clearedDesc = append(clearedDesc, cid)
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

		// Cleared composites may now be able to auto-complete; evaluate deepest first.
		seenAuto := map[string]bool{}
		for i := len(clearedDesc) - 1; i >= 0; i-- {
			id := clearedDesc[i]
			keys, _, err := syncAncestorsTx(ctx, tx, &id, roleStr, nameStr)
			if err != nil {
				return err
			}
			for _, k := range keys {
				if !seenAuto[k] {
					seenAuto[k] = true
					out.AutoCompleted = append(out.AutoCompleted, k)
				}
			}
		}
		autoKeys, _, err := syncAncestorsTx(ctx, tx, &t.ID, roleStr, nameStr)
		if err != nil {
			return err
		}
		for _, k := range autoKeys {
			if !seenAuto[k] {
				seenAuto[k] = true
				out.AutoCompleted = append(out.AutoCompleted, k)
			}
		}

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
						// The origin is not itself stale, so it missed the batch enrichment above (PTM-94).
						one := []model.Task{orig}
						if err := loadTagsForTasksTx(ctx, tx, one); err != nil {
							return err
						}
						if err := computeEffectiveStatesTx(ctx, tx, one); err != nil {
							return err
						}
						g.Origin = &one[0]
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

// ancestorIDsTx returns the IDs of taskID's ancestors, nearest first.
func ancestorIDsTx(ctx context.Context, tx *Tx, taskID int64) ([]int64, error) {
	var out []int64
	cur := taskID
	for i := 0; i < 10000; i++ {
		var parent sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT parent_id FROM tasks WHERE id = ?`, cur).Scan(&parent); err != nil {
			return nil, err
		}
		if !parent.Valid {
			return out, nil
		}
		out = append(out, parent.Int64)
		cur = parent.Int64
	}
	return out, nil
}

// reconcileInheritedStalenessTx makes taskID's subtree agree with its (new) position:
// flags it 'propagated' from the nearest stale ancestor, and clears flags that were
// propagated from an old ancestor (oldAncestors) that is no longer above it. Direct
// flags and flags cascaded from dependencies are left alone, as are done/cancelled tasks.
func reconcileInheritedStalenessTx(ctx context.Context, tx *Tx, taskID int64, oldAncestors []int64) error {
	ancestors, err := ancestorIDsTx(ctx, tx, taskID)
	if err != nil {
		return err
	}
	current := make(map[int64]bool, len(ancestors))
	for _, a := range ancestors {
		current[a] = true
	}

	var originID int64
	var reason string
	for _, a := range ancestors {
		var nu int
		var src sql.NullString
		var orig sql.NullInt64
		var r, st string
		if err := tx.QueryRowContext(ctx, `
			SELECT needs_update, needs_update_source, needs_update_origin_id, needs_update_reason, status
			FROM tasks WHERE id = ?`, a).Scan(&nu, &src, &orig, &r, &st); err != nil {
			return err
		}
		if nu == 0 || model.Status(st) == model.StatusCancelled {
			continue
		}
		originID, reason = a, r
		if src.String == string(model.StalePropagated) && orig.Valid {
			originID = orig.Int64
		}
		break
	}

	stale := make(map[int64]bool, len(oldAncestors))
	for _, a := range oldAncestors {
		if !current[a] {
			stale[a] = true
		}
	}

	desc, err := getDescendantIDsTx(ctx, tx, taskID, true)
	if err != nil {
		return err
	}
	now := nowUTC()
	for _, id := range append([]int64{taskID}, desc...) {
		var nu int
		var src sql.NullString
		var orig sql.NullInt64
		var st string
		if err := tx.QueryRowContext(ctx, `
			SELECT needs_update, needs_update_source, needs_update_origin_id, status FROM tasks WHERE id = ?`,
			id).Scan(&nu, &src, &orig, &st); err != nil {
			return err
		}
		if model.Status(st).IsTerminal() || (nu != 0 && src.String == string(model.StaleDirect)) {
			continue
		}
		fromOldAncestor := nu != 0 && orig.Valid && stale[orig.Int64]
		switch {
		case originID != 0 && (nu == 0 || fromOldAncestor):
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET needs_update = 1, needs_update_source = 'propagated', needs_update_origin_id = ?,
				    needs_update_reason = ?, needs_update_at = ?, version = version + 1, updated_at = ?
				WHERE id = ?`, originID, reason, now, now, id); err != nil {
				return err
			}
		case originID == 0 && fromOldAncestor:
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET needs_update = 0, needs_update_source = NULL, needs_update_origin_id = NULL,
				    needs_update_reason = '', needs_update_at = NULL, version = version + 1, updated_at = ?
				WHERE id = ?`, now, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func promoteOrphanedStaleOriginsTx(ctx context.Context, tx *Tx, deletedIDs []int64) error {
	if len(deletedIDs) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET needs_update_source = 'direct', needs_update_origin_id = id
		WHERE needs_update = 1
		  AND needs_update_origin_id IN (SELECT value FROM json_each(?1))
		  AND id NOT IN (SELECT value FROM json_each(?1))
	`, idList(deletedIDs))
	return err
}

// flagSubtreeTx flags rootID and its descendants as needs_update. When originID equals
// rootID the root is flagged 'direct'; otherwise (a cascaded dependent) the root and its
// descendants are 'propagated' from originID. Cancelled tasks are never flagged, done
// descendants only with includeDone, and existing 'direct' flags are never overwritten.
func flagSubtreeTx(ctx context.Context, tx *Tx, rootID, originID int64, reason string, includeDone bool, actorRole, actorName string) (model.FlagUpdateResult, error) {
	root, err := scanTaskByQuery(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.id = ?`, rootID)
	if err != nil {
		return model.FlagUpdateResult{}, err
	}
	now := nowUTC()
	res := model.FlagUpdateResult{RootKey: root.Key}

	flagOne := func(id int64, key string, status model.Status, nu bool, src string, direct bool) error {
		if status == model.StatusCancelled || (status == model.StatusDone && !includeDone && id != originID) {
			return nil
		}
		if nu && src == string(model.StaleDirect) && id != originID {
			res.AlreadyDirectKeys = append(res.AlreadyDirectKeys, key)
			return nil
		}
		source := string(model.StalePropagated)
		if direct {
			source = string(model.StaleDirect)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET needs_update = 1, needs_update_source = ?, needs_update_origin_id = ?,
			    needs_update_reason = ?, needs_update_at = ?, version = version + 1, updated_at = ?
			WHERE id = ?
		`, source, originID, reason, now, now, id); err != nil {
			return err
		}
		res.FlaggedKeys = append(res.FlaggedKeys, key)
		return nil
	}

	rootSrc := ""
	if root.NeedsUpdateSource != "" {
		rootSrc = string(root.NeedsUpdateSource)
	}
	if err := flagOne(root.ID, root.Key, root.Status, root.NeedsUpdate, rootSrc, rootID == originID); err != nil {
		return model.FlagUpdateResult{}, err
	}

	descIDs, err := getDescendantIDsTx(ctx, tx, root.ID, true)
	if err != nil {
		return model.FlagUpdateResult{}, err
	}
	for _, cid := range descIDs {
		var cKey, cStatus string
		var cNU int
		var cSrc sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT key, status, needs_update, needs_update_source FROM tasks WHERE id = ?`, cid).Scan(&cKey, &cStatus, &cNU, &cSrc); err != nil {
			return model.FlagUpdateResult{}, err
		}
		if err := flagOne(cid, cKey, model.Status(cStatus), cNU != 0, cSrc.String, false); err != nil {
			return model.FlagUpdateResult{}, err
		}
	}

	allSub := append([]int64{root.ID}, descIDs...)
	impacted, err := findImpactedDependentsForSetTx(ctx, tx, allSub)
	if err != nil {
		return model.FlagUpdateResult{}, err
	}
	res.ImpactedDependents = impacted

	if err := logActivityTx(ctx, tx, root.ProjectID, &root.ID, actorRole, actorName, "flagged_needs_update", map[string]any{
		"key":           root.Key,
		"reason":        reason,
		"flagged_count": len(res.FlaggedKeys),
	}); err != nil {
		return model.FlagUpdateResult{}, err
	}
	return res, nil
}
