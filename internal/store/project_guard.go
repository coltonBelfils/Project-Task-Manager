package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// projectWork is what goes on in a project that a change to all of it would cut short.
type projectWork struct {
	held []string // "RV-2 is held by alice"
	runs []string // "RV-3 is being worked by dispatch run 5"
	asks []string // open for:user tasks
}

// projectWorkTx lists the tasks other agents or the user hold, as the calling agent sees it, the
// active dispatch runs and the open for:user tasks of a project.
func projectWorkTx(ctx context.Context, tx *Tx, projectID int64) (projectWork, error) {
	var w projectWork
	collect := func(out *[]string, query string, line func(key, name string, id sql.NullInt64) string) error {
		rows, err := tx.QueryContext(ctx, query, projectID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key, name string
			var id sql.NullInt64
			if err := rows.Scan(&key, &name, &id); err != nil {
				return err
			}
			if l := line(key, name, id); l != "" {
				*out = append(*out, l)
			}
		}
		return rows.Err()
	}
	if err := collect(&w.held, `SELECT t.key, c.holder, c.agent_id FROM task_claims c JOIN tasks t ON t.id = c.task_id
		WHERE t.project_id = ? AND t.status = 'in_progress' ORDER BY t.task_num`, func(key, name string, id sql.NullInt64) string {
		if claimRefusal(ctx, key, claimHolder{agentID: id, name: name}, "", "") == nil {
			return ""
		}
		if name == "user" {
			name = "the user"
		}
		return key + " is held by " + name
	}); err != nil {
		return w, err
	}
	if err := collect(&w.runs, `SELECT t.key, r.state, r.id FROM dispatch_runs r JOIN tasks t ON t.id = r.task_id
		WHERE t.project_id = ? AND r.state NOT IN ('succeeded', 'failed', 'cancelled') ORDER BY t.task_num, r.id`, func(key, state string, id sql.NullInt64) string {
		return fmt.Sprintf("%s is being worked by dispatch run %d (%s)", key, id.Int64, state)
	}); err != nil {
		return w, err
	}
	return w, collect(&w.asks, `SELECT key, '', NULL FROM tasks
		WHERE project_id = ? AND owner_role = 'user' AND status NOT IN ('done', 'cancelled') ORDER BY task_num`, func(key, _ string, _ sql.NullInt64) string {
		return key
	})
}

// guardProjectWorkTx refuses a change to a whole project while a dispatch run works in it,
// whoever asks, or, for an agent, while someone else holds one of its tasks (PTM-898). done is
// what the project would be: "renamed". by_user does not override another agent, only a claim
// of the user's own.
func guardProjectWorkTx(ctx context.Context, tx *Tx, p model.Project, actorRole model.OwnerRole, byUser bool, done string) error {
	w, err := projectWorkTx(ctx, tx, p.ID)
	if err != nil {
		return err
	}
	in, hint := w.runs, stopRunHint
	if actorRole != model.OwnerUser {
		for _, h := range w.held {
			if byUser && strings.HasSuffix(h, " is held by the user") {
				continue
			}
			in = append(in, h)
		}
		if len(in) > len(w.runs) {
			hint = "Wait until they are done, or ask them to release it. If they are gone for 2 hours, take the task over with ptm_start {take_over: true}. The user can do it at any time."
		}
	}
	if len(in) == 0 {
		return nil
	}
	return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s cannot be %s now: %s", p.Key, done, clipList(in, "; ")), hint)
}

// guardRemovalTx is guardProjectWorkTx for a delete or reset, which an agent may only do when
// the user told it to.
func guardRemovalTx(ctx context.Context, tx *Tx, p model.Project, action string, opts ProjectRemovalOptions, actorRole model.OwnerRole) error {
	done := map[string]string{"delete": "deleted", "reset": "reset"}[action]
	if actorRole != model.OwnerUser && !opts.ByUser {
		w, err := projectWorkTx(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		msg := fmt.Sprintf("only the user can have %s %s", p.Key, done)
		if len(w.asks) > 0 {
			msg += "; it has open tasks that belong to them: " + clipList(w.asks, ", ")
		}
		return model.NewAppError(model.ErrCodeGuardrailUserTask, msg, "Ask the user. If they agree, pass by_user: true.")
	}
	return guardProjectWorkTx(ctx, tx, p, actorRole, opts.ByUser, done)
}

// guardArchiveTx refuses an agent's archive that would stop someone's work or take questions out
// of the user's queue, and tells the user, who may archive anyway, what it stops (PTM-938).
func guardArchiveTx(ctx context.Context, tx *Tx, p model.Project, in UpdateProjectInput) ([]string, error) {
	w, err := projectWorkTx(ctx, tx, p.ID)
	if err != nil {
		return nil, err
	}
	if in.ActorRole == model.OwnerUser || (in.ActorRole == "" && strings.TrimSpace(in.ActorName) == "") {
		var out []string
		if work := append(w.held, w.runs...); len(work) > 0 {
			out = append(out, "Work goes on in the archived project and cannot be recorded: "+clipList(work, "; "))
		}
		if len(w.asks) > 0 {
			out = append(out, "Open tasks that left your queue: "+clipList(w.asks, ", "))
		}
		return out, nil
	}
	if len(w.asks) > 0 && !in.ByUser {
		return nil, model.NewAppError(model.ErrCodeGuardrailUserTask,
			fmt.Sprintf("archiving %s would take open tasks that belong to the user out of their queue: %s", p.Key, clipList(w.asks, ", ")),
			"Ask the user. If they agree, pass by_user: true.")
	}
	return nil, guardProjectWorkTx(ctx, tx, p, in.ActorRole, in.ByUser, "archived")
}

// clipList joins at most 10 entries and counts the rest.
func clipList(items []string, sep string) string {
	const most = 10
	if len(items) <= most {
		return strings.Join(items, sep)
	}
	return fmt.Sprintf("%s%sand %d more", strings.Join(items[:most], sep), sep, len(items)-most)
}

func recordRemovalTx(ctx context.Context, tx *Tx, action string, gone model.ReplacedProject, open int, byUser bool, actorRole model.OwnerRole, actorName string) error {
	role, name := normalizeActor(actorRole, actorName)
	if a := AgentFrom(ctx); a != "" {
		name = a
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO project_removals(owner_id, action, project_key, project_name, tasks, open_tasks, notes, actor_role, actor_name, by_user, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, tx.userID, action, gone.Key, gone.Name, gone.Counts.Tasks, open, gone.Counts.Notes,
		role, name, byUser && role == string(model.OwnerAgent), nowUTC())
	return err
}

// recordReplacementTx records the project a forced import deletes.
func recordReplacementTx(ctx context.Context, tx *Tx, projectID int64, gone model.ReplacedProject, opts ImportOptions) error {
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE project_id = ? AND status NOT IN ('done', 'cancelled')`, projectID).Scan(&open); err != nil {
		return err
	}
	return recordRemovalTx(ctx, tx, "replace", gone, open, false, opts.ActorRole, opts.ActorName)
}

// ListProjectRemovals returns who deleted, reset or replaced the owner's projects, newest first
// (limit 0: the last 50).
func (s *Store) ListProjectRemovals(ctx context.Context, limit int) ([]model.ProjectRemovalRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	out := []model.ProjectRemovalRecord{}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT action, project_key, project_name, tasks, open_tasks, notes, actor_role, actor_name, by_user, created_at
			FROM project_removals WHERE owner_id = ? ORDER BY id DESC LIMIT ?`, tx.userID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r model.ProjectRemovalRecord
			if err := rows.Scan(&r.Action, &r.Key, &r.Name, &r.Tasks, &r.OpenTasks, &r.Notes, &r.ActorRole, &r.ActorName, &r.ByUser, &r.At); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}
