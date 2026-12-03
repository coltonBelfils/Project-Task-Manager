package store

import (
	"context"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// RollupTask summarizes a finished parent task's completed/cancelled descendants into its
// resolution and hides those descendants from default listings, trees, context, and graphs.
func (s *Store) RollupTask(ctx context.Context, projectKey, ref, summary string, actorRole model.OwnerRole, actorName string) (model.RollupResult, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var result model.RollupResult
	var targetKey string

	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, projectKey, ref)
		if err != nil {
			return err
		}
		if t.OwnerRole == model.OwnerUser && actorRole != model.OwnerUser {
			return guardUserOwned(t, actorRole, "rolled up")
		}
		if t.Status != model.StatusDone {
			return model.NewAppError(
				model.ErrCodeValidation,
				fmt.Sprintf("cannot roll up %s (status: %s); only done tasks can be rolled up", t.Key, t.Status),
				"Complete all subtasks and mark the parent done first.",
			)
		}

		descIDs, err := getDescendantIDsTx(ctx, tx, t.ID, true)
		if err != nil {
			return err
		}
		if len(descIDs) == 0 {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s has no subtasks to roll up", t.Key), "")
		}

		placeholders := make([]string, len(descIDs))
		args := make([]any, len(descIDs))
		for i, id := range descIDs {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT id, key, title, status, resolution
			FROM tasks
			WHERE id IN (%s)
			ORDER BY task_num ASC
		`, strings.Join(placeholders, ",")), args...)
		if err != nil {
			return err
		}
		type descInfo struct {
			id         int64
			key        string
			title      string
			status     model.Status
			resolution string
		}
		var descs []descInfo
		for rows.Next() {
			var d descInfo
			var st string
			if err := rows.Scan(&d.id, &d.key, &d.title, &st, &d.resolution); err != nil {
				_ = rows.Close()
				return err
			}
			d.status = model.Status(st)
			if !d.status.IsTerminal() {
				_ = rows.Close()
				return model.NewAppError(
					model.ErrCodeValidation,
					fmt.Sprintf("cannot roll up %s while subtask %s is %s", t.Key, d.key, d.status),
					"Finish or cancel all subtasks before rolling up.",
				)
			}
			descs = append(descs, d)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		resSummary := strings.TrimSpace(summary)
		if resSummary == "" {
			var b strings.Builder
			if strings.TrimSpace(t.Resolution) != "" {
				b.WriteString(strings.TrimSpace(t.Resolution))
				b.WriteString("\n\n")
			}
			b.WriteString("Rolled up subtasks:")
			for _, d := range descs {
				fmt.Fprintf(&b, "\n- %s (%s): %s", d.key, d.status, d.title)
				if r := strings.TrimSpace(d.resolution); r != "" {
					fmt.Fprintf(&b, " — %s", r)
				}
			}
			resSummary = b.String()
		}

		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET resolution = ?, version = version + 1, updated_at = ? WHERE id = ?
		`, resSummary, now, t.ID); err != nil {
			return err
		}

		updArgs := append([]any{t.ID, now}, args...)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE tasks SET rolled_up_into_id = ?, updated_at = ? WHERE id IN (%s)
		`, strings.Join(placeholders, ",")), updArgs...); err != nil {
			return err
		}

		keys := make([]string, 0, len(descs))
		for _, d := range descs {
			keys = append(keys, d.key)
		}
		result.RolledUpCount = len(keys)
		result.RolledUpKeys = keys
		targetKey = t.Key

		return logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_rolled_up", map[string]any{
			"key":             t.Key,
			"rolled_up_count": len(keys),
			"rolled_up_keys":  keys,
		})
	})
	if err != nil {
		return model.RollupResult{}, err
	}
	detail, err := s.GetTask(ctx, projectKey, targetKey)
	if err != nil {
		return model.RollupResult{}, err
	}
	result.Task = detail.Task
	return result, nil
}
