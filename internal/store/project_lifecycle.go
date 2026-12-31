package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"ptm/internal/model"
)

// errDryRun rolls a transaction back after it has computed its report.
var errDryRun = errors.New("dry run")

// ProjectRemovalOptions says how DeleteProject and ResetProject go about it.
type ProjectRemovalOptions struct {
	DryRun bool // only report what would go
	ByUser bool // the user told the calling agent to
}

// DeleteProject permanently removes a project with everything in it but a record of the removal
// (ListProjectRemovals). An archived project can be deleted.
func (s *Store) DeleteProject(ctx context.Context, keyOrSlug string, opts ProjectRemovalOptions, actorRole model.OwnerRole, actorName string) (model.ProjectRemoval, error) {
	return s.removeProjectContents(ctx, keyOrSlug, "delete", opts, actorRole, actorName, func(tx *Tx, p model.Project) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, p.ID)
		return err
	})
}

// ResetProject deletes a project's tasks and notes and restarts numbering at 1. The project
// itself and its activity log stay.
func (s *Store) ResetProject(ctx context.Context, keyOrSlug string, opts ProjectRemovalOptions, actorRole model.OwnerRole, actorName string) (model.ProjectRemoval, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	return s.removeProjectContents(ctx, keyOrSlug, "reset", opts, actorRole, actorName, func(tx *Tx, p model.Project) error {
		if err := ensureWritableProject(p); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM tasks WHERE project_id = ?`,
			`DELETE FROM tags WHERE project_id = ?`,
			`DELETE FROM notes WHERE project_id = ?`,
			`DELETE FROM project_note_overrides WHERE project_id = ?`,
			`DELETE FROM team_messages WHERE project_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, p.ID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET next_task_num = 1, updated_at = ? WHERE id = ?`, nowUTC(), p.ID); err != nil {
			return err
		}
		return logActivityTx(ctx, tx, p.ID, nil, roleStr, nameStr, "project_reset", map[string]any{"key": p.Key})
	})
}

func (s *Store) removeProjectContents(ctx context.Context, keyOrSlug, action string, opts ProjectRemovalOptions, actorRole model.OwnerRole, actorName string, remove func(*Tx, model.Project) error) (model.ProjectRemoval, error) {
	var out model.ProjectRemoval
	err := s.withTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, keyOrSlug)
		if err != nil {
			return err
		}
		out = model.ProjectRemoval{DryRun: opts.DryRun, ImpactedDependents: []model.TaskRef{}}
		if out.ReplacedProject, err = countProjectContentsTx(ctx, tx, p.ID); err != nil {
			return err
		}
		tasks, err := queryTasksTx(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.project_id = ?`, p.ID)
		if err != nil {
			return err
		}
		ids := make([]int64, 0, len(tasks))
		for _, t := range tasks {
			ids = append(ids, t.ID)
			if !t.Status.IsTerminal() {
				out.OpenTasks++
			}
		}
		impacted, err := findImpactedDependentsForSetTx(ctx, tx, ids)
		if err != nil {
			return err
		}
		out.ImpactedDependents = append(out.ImpactedDependents, impacted...)
		if err := guardRemovalTx(ctx, tx, p, action, opts, actorRole); err != nil {
			if appErr := (*model.AppError)(nil); !opts.DryRun || !errors.As(err, &appErr) {
				return err
			}
			out.Refused = err.Error()
		}
		if err := promoteOrphanedStaleOriginsTx(ctx, tx, ids); err != nil {
			return err
		}
		if err := remove(tx, p); err != nil {
			return err
		}
		if opts.DryRun {
			return errDryRun
		}
		return recordRemovalTx(ctx, tx, action, out.ReplacedProject, out.OpenTasks, opts.ByUser, actorRole, actorName)
	})
	if errors.Is(err, errDryRun) {
		err = nil
	}
	if err != nil {
		return model.ProjectRemoval{}, err
	}
	return out, nil
}

// RenameProject changes a project's key and every task key with it. With renumber, tasks are
// also numbered 1..n in their current order. Mentions of the old keys in task text, comments
// and notes are rewritten; the activity log keeps them as history.
func (s *Store) RenameProject(ctx context.Context, keyOrSlug, newKey string, renumber bool, actorRole model.OwnerRole, actorName string) (model.RekeyResult, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	newKey, err := model.NormalizeProjectKey(newKey)
	if err != nil {
		return model.RekeyResult{}, err
	}
	out := model.RekeyResult{Keys: map[string]string{}}
	err = s.withTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, keyOrSlug)
		if err != nil {
			return err
		}
		if err := ensureWritableProject(p); err != nil {
			return err
		}
		if err := guardProjectWorkTx(ctx, tx, p, actorRole, false, "renamed"); err != nil {
			return err
		}
		if p.Key == newKey && !renumber {
			return validationErr(fmt.Sprintf("project is already called %s", newKey))
		}
		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET key = ?, updated_at = ? WHERE id = ?`, newKey, now, p.ID); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				return projectConflictError(ctx, tx, p.ID, newKey, "", "")
			}
			return err
		}
		tasks, err := queryTasksTx(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.project_id = ? ORDER BY t.task_num`, p.ID)
		if err != nil {
			return err
		}
		if renumber {
			// New tasks sort by their number, so compact sort_order as well (keeping the order).
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET sort_order = r.n
				FROM (SELECT id, ROW_NUMBER() OVER (ORDER BY sort_order, task_num) AS n FROM tasks WHERE project_id = ?) r
				WHERE tasks.id = r.id
			`, p.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE projects SET next_task_num = ? WHERE id = ?`, len(tasks)+1, p.ID); err != nil {
				return err
			}
		}
		// Ascending order: a compacted number is never above the old one, so it is always free.
		for i, t := range tasks {
			num := t.TaskNum
			if renumber {
				num = int64(i + 1)
			}
			key := fmt.Sprintf("%s-%d", newKey, num)
			out.Keys[t.Key] = key
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET key = ?, task_num = ?, version = version + 1 WHERE id = ?`, key, num, t.ID); err != nil {
				return err
			}
		}
		if out.TextsUpdated, err = rewriteKeyMentionsTx(ctx, tx, out.Keys); err != nil {
			return err
		}
		if out.Project, err = resolveProjectTx(ctx, tx, newKey); err != nil {
			return err
		}
		return logActivityTx(ctx, tx, p.ID, nil, roleStr, nameStr, "project_renamed", map[string]any{
			"from": p.Key, "to": newKey, "renumbered": renumber,
		})
	})
	if err != nil {
		return model.RekeyResult{}, err
	}
	return out, nil
}

// MoveTaskToProject moves a task and its subtree into another project, at the top level or under
// parentRef there. The tasks get new keys; dependencies, references, comments, tags, rules and
// history stay attached, including links to tasks left behind.
func (s *Store) MoveTaskToProject(ctx context.Context, projectKey, ref, destKey, parentRef string, actorRole model.OwnerRole, actorName string) (model.RekeyResult, error) {
	var out model.RekeyResult
	err := s.RunInTx(ctx, func(ctx context.Context) error {
		return s.withTx(ctx, func(tx *Tx) error {
			t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
			if err != nil {
				return err
			}
			if err := guardDispatchedTx(ctx, tx, t.ID, true); err != nil { // the subtree gets new keys
				return err
			}
			dest, err := resolveDestinationTx(ctx, tx, t.ProjectID, destKey)
			if err != nil {
				return err
			}
			if t.ParentID != nil {
				if _, err := s.MoveTask(ctx, "", t.Key, "none", actorRole, actorName); err != nil {
					return err
				}
			}
			ids, err := getDescendantIDsTx(ctx, tx, t.ID, true)
			if err != nil {
				return err
			}
			if out, err = rehomeTasksTx(ctx, tx, append(ids, t.ID), dest, actorRole, actorName); err != nil {
				return err
			}
			if p := strings.TrimSpace(parentRef); p != "" && !strings.EqualFold(p, "none") {
				_, err = s.MoveTask(ctx, dest.Key, out.Keys[t.Key], p, actorRole, actorName)
			}
			return err
		})
	})
	if err != nil {
		return model.RekeyResult{}, err
	}
	return out, nil
}

// MergeProject moves every task and note of one project into another. The emptied project stays.
func (s *Store) MergeProject(ctx context.Context, srcKey, destKey string, actorRole model.OwnerRole, actorName string) (model.RekeyResult, error) {
	var out model.RekeyResult
	err := s.withTx(ctx, func(tx *Tx) error {
		src, err := resolveProjectTx(ctx, tx, srcKey)
		if err != nil {
			return err
		}
		if err := ensureWritableProject(src); err != nil {
			return err
		}
		dest, err := resolveDestinationTx(ctx, tx, src.ID, destKey)
		if err != nil {
			return err
		}
		if err := guardProjectWorkTx(ctx, tx, src, actorRole, false, "merged"); err != nil {
			return err
		}
		tasks, err := queryTasksTx(ctx, tx, `SELECT `+taskSelectCols+taskFromJoins+` WHERE t.project_id = ?`, src.ID)
		if err != nil {
			return err
		}
		ids := make([]int64, 0, len(tasks))
		for _, t := range tasks {
			ids = append(ids, t.ID)
		}
		if out, err = rehomeTasksTx(ctx, tx, ids, dest, actorRole, actorName); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE notes SET project_id = ? WHERE project_id = ?`, dest.ID, src.ID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		out.NotesMoved = int(n)
		return mergeTasklessUsageTx(ctx, tx, src.ID, dest.ID)
	})
	if err != nil {
		return model.RekeyResult{}, err
	}
	return out, nil
}

func resolveDestinationTx(ctx context.Context, tx *Tx, srcID int64, destKey string) (model.Project, error) {
	dest, err := resolveProjectTx(ctx, tx, destKey)
	if err != nil {
		return dest, err
	}
	if dest.ID == srcID {
		return dest, validationErr(fmt.Sprintf("already in project %s", dest.Key))
	}
	return dest, ensureWritableProject(dest)
}

// rehomeTasksTx gives the tasks (a set closed under parent links) new numbers at the end of dest.
func rehomeTasksTx(ctx context.Context, tx *Tx, ids []int64, dest model.Project, actorRole model.OwnerRole, actorName string) (model.RekeyResult, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	out := model.RekeyResult{Keys: map[string]string{}}
	tasks, err := queryTasksTx(ctx, tx, `
		SELECT `+taskSelectCols+taskFromJoins+`
		WHERE t.id IN (SELECT value FROM json_each(?)) ORDER BY t.sort_order, t.task_num
	`, idList(ids))
	if err != nil {
		return out, err
	}
	if err := loadTagsForTasksTx(ctx, tx, tasks); err != nil {
		return out, err
	}
	next := dest.NextTaskNum
	var lastOrder float64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(sort_order), 0) FROM tasks WHERE project_id = ?`, dest.ID).Scan(&lastOrder); err != nil {
		return out, err
	}
	now := nowUTC()
	for i, t := range tasks {
		key := fmt.Sprintf("%s-%d", dest.Key, next)
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET project_id = ?, task_num = ?, key = ?, sort_order = ?, version = version + 1, updated_at = ? WHERE id = ?
		`, dest.ID, next, key, max(lastOrder, float64(dest.NextTaskNum-1))+float64(i+1), now, t.ID); err != nil {
			return out, err
		}
		if err := setTaskTagsTx(ctx, tx, dest.ID, t.ID, t.Tags); err != nil {
			return out, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE activity_log SET project_id = ? WHERE task_id = ?`, dest.ID, t.ID); err != nil {
			return out, err
		}
		// Telemetry, usage, dispatch runs and dispatch requests follow their task (PTM-340, PTM-396).
		for _, table := range []string{"task_attempts", "model_usage", "dispatch_runs", "dispatch_requests"} {
			if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET project_id = ? WHERE task_id = ?`, dest.ID, t.ID); err != nil {
				return out, err
			}
		}
		if err := logActivityTx(ctx, tx, dest.ID, &t.ID, roleStr, nameStr, "task_moved_project", map[string]any{"from": t.Key, "key": key}); err != nil {
			return out, err
		}
		out.Keys[t.Key] = key
		next++
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET next_task_num = ?, updated_at = ? WHERE id = ?`, next, now, dest.ID); err != nil {
		return out, err
	}
	if out.TextsUpdated, err = rewriteKeyMentionsTx(ctx, tx, out.Keys); err != nil {
		return out, err
	}
	out.Project, err = resolveProjectTx(ctx, tx, dest.Key)
	return out, err
}

var taskKeyMention = regexp.MustCompile(`\b[A-Z][A-Z0-9]{1,9}-[0-9]+\b`)

// rewriteKeys replaces task keys found in the map. Keys inside a path, file or branch name
// (docs/LOW-1.md, LOW-1-fix) are left alone, because those names did not change.
func rewriteKeys(s string, keys map[string]string) string {
	var b strings.Builder
	last := 0
	prevKeyEnd := -1 // end of the last free-standing key, so "LOW-1/LOW-2" counts as two keys
	for _, m := range taskKeyMention.FindAllStringIndex(s, -1) {
		if m[0] > 0 && strings.ContainsRune(`/\-`, rune(s[m[0]-1])) && !(s[m[0]-1] == '/' && prevKeyEnd == m[0]-1) {
			continue
		}
		if rest := s[m[1]:]; len(rest) > 1 && strings.ContainsRune(`/\-.`, rune(rest[0])) && isAlnum(rest[1]) {
			if loc := taskKeyMention.FindStringIndex(rest[1:]); rest[0] != '/' || loc == nil || loc[0] != 0 {
				continue
			}
		}
		prevKeyEnd = m[1]
		if to, ok := keys[s[m[0]:m[1]]]; ok {
			b.WriteString(s[last:m[0]])
			b.WriteString(to)
			last = m[1]
		}
	}
	return b.String() + s[last:]
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// rewriteKeyMentionsTx updates mentions of renamed keys in all of the owner's text and returns
// how many fields changed.
func rewriteKeyMentionsTx(ctx context.Context, tx *Tx, keys map[string]string) (int, error) {
	const ownTasks = `(SELECT t.id FROM tasks t JOIN projects p ON p.id = t.project_id WHERE p.owner_id = ?)`
	fields := []struct{ table, scope, cols string }{
		{"tasks", "id IN " + ownTasks, "title description acceptance_criteria resolution blocked_reason needs_update_reason"},
		{"task_comments", "task_id IN " + ownTasks, "body"},
		{"task_references", "from_task_id IN " + ownTasks, "note"},
		{"task_invalidation_rules", "target_task_id IN " + ownTasks, "reason"},
		{"notes", "owner_id = ?", "title summary body"},
	}
	type change struct {
		rowid int64
		text  string
	}
	total := 0
	for _, f := range fields {
		for _, col := range strings.Fields(f.cols) {
			rows, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT rowid, %s FROM %s WHERE %s AND %s LIKE '%%-%%'`, col, f.table, f.scope, col), tx.userID)
			if err != nil {
				return 0, err
			}
			var changes []change
			for rows.Next() {
				var c change
				if err := rows.Scan(&c.rowid, &c.text); err != nil {
					rows.Close()
					return 0, err
				}
				if n := rewriteKeys(c.text, keys); n != c.text {
					changes = append(changes, change{c.rowid, n})
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return 0, err
			}
			for _, c := range changes {
				if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET %s = ? WHERE rowid = ?`, f.table, col), c.text, c.rowid); err != nil {
					return 0, err
				}
			}
			total += len(changes)
		}
	}
	return total, nil
}

// mergeTasklessUsageTx moves model_usage rows that belong to no task from src to dest. A row
// whose slot (agent, day, provider, model, effort, run, charged or not) dest already has is added into that row, so
// each slot stays a single row and recordUsageTx never adds a delta to two rows.
func mergeTasklessUsageTx(ctx context.Context, tx *Tx, srcID, destID int64) error {
	const match = `d.project_id = ? AND d.task_id IS NULL AND d.agent_name = s.agent_name AND d.day = s.day
		AND d.provider = s.provider AND d.model = s.model AND d.effort = s.effort
		AND d.dispatch_run_id IS s.dispatch_run_id AND (d.charge_usd IS NULL) = (s.charge_usd IS NULL)`
	if _, err := tx.ExecContext(ctx, `UPDATE model_usage AS d SET
			input_tokens = d.input_tokens + s.input_tokens, output_tokens = d.output_tokens + s.output_tokens,
			cached_tokens = d.cached_tokens + s.cached_tokens, cache_write_tokens = d.cache_write_tokens + s.cache_write_tokens,
			requests = d.requests + s.requests, charge_usd = d.charge_usd + s.charge_usd, updated_at = MAX(d.updated_at, s.updated_at)
		FROM model_usage AS s WHERE s.project_id = ? AND s.task_id IS NULL AND `+match, srcID, destID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM model_usage AS s WHERE s.project_id = ? AND s.task_id IS NULL
		AND EXISTS (SELECT 1 FROM model_usage AS d WHERE `+match+`)`, srcID, destID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE model_usage SET project_id = ? WHERE project_id = ? AND task_id IS NULL`, destID, srcID)
	return err
}
