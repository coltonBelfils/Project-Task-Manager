package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"ptm/internal/model"
)

// ListActivity returns recent activity events for a project (or across all projects). The text
// that updates replaced is left out: TaskActivity has it.
func (s *Store) ListActivity(ctx context.Context, projectKey string, allProjects bool, limit int) ([]model.ActivityEvent, error) {
	return s.listActivity(ctx, `CASE WHEN json_valid(a.payload_json) THEN json_remove(a.payload_json, '$.previous') ELSE a.payload_json END`, limit,
		func(tx *Tx) (string, []any, error) {
			if allProjects {
				return " AND p.archived = 0", nil, nil
			}
			p, err := resolveProjectTx(ctx, tx, projectKey)
			return " AND a.project_id = ?", []any{p.ID}, err
		})
}

// TaskActivity returns a task's recent activity events in full.
func (s *Store) TaskActivity(ctx context.Context, projectKey, ref string, limit int) ([]model.ActivityEvent, error) {
	return s.listActivity(ctx, `a.payload_json`, limit, func(tx *Tx) (string, []any, error) {
		t, err := resolveTaskTx(ctx, tx, projectKey, ref)
		// The log is indexed by project.
		return " AND a.project_id = ? AND a.task_id = ?", []any{t.ProjectID, t.ID}, err
	})
}

// listActivity returns the newest events that scope selects, with payload as their payload.
func (s *Store) listActivity(ctx context.Context, payload string, limit int, scope func(*Tx) (string, []any, error)) ([]model.ActivityEvent, error) {
	// A missing limit gets the default; an oversized one is capped, not reset (PTM-63).
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}
	out := []model.ActivityEvent{}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		where, args, err := scope(tx)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT a.id, a.project_id, p.key, a.task_id, COALESCE(t.key, ''), a.actor_role, a.actor_name, a.action, `+payload+`, a.created_at
			FROM activity_log a
			JOIN projects p ON p.id = a.project_id
			LEFT JOIN tasks t ON t.id = a.task_id
			WHERE`+ownedBy+where+`
			ORDER BY a.id DESC
			LIMIT ?
		`, append(append([]any{tx.userID}, args...), limit)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ev model.ActivityEvent
			var tid sql.NullInt64
			var payloadStr string
			if err := rows.Scan(&ev.ID, &ev.ProjectID, &ev.ProjectKey, &tid, &ev.TaskKey, &ev.ActorRole, &ev.ActorName, &ev.Action, &payloadStr, &ev.CreatedAt); err != nil {
				return err
			}
			if tid.Valid {
				v := tid.Int64
				ev.TaskID = &v
			}
			ev.Payload = jsonRawOrString(payloadStr)
			out = append(out, ev)
		}
		return rows.Err()
	})
	return out, err
}

func jsonRawOrString(s string) any {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return map[string]any{}
	}
	if json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	return s
}
