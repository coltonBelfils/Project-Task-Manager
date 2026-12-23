package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"ptm/internal/model"
)

// Integration branches of parent tasks (PTM-913). ptm-link makes them; the row remembers where,
// and triggers mark it pending when the task is done, whatever closed it. The server lands what is
// pending (internal/landing).

// recordIntegrationBranchesTx notes the parent branches a finished git command made or used.
func recordIntegrationBranchesTx(ctx context.Context, tx *Tx, c model.LinkCommand, result string) error {
	switch c.Kind {
	case model.LinkCmdGitBranch, model.LinkCmdGitEnsureBranches:
	default:
		return nil
	}
	var p struct {
		RepoDir   string                 `json:"repo_dir"`
		Ancestors []model.BranchAncestor `json:"ancestors"`
	}
	var r struct {
		MainRoot string `json:"main_root"`
	}
	if json.Unmarshal(c.Payload, &p) != nil {
		return nil
	}
	if result != "" {
		_ = json.Unmarshal([]byte(result), &r)
	}
	repo := r.MainRoot
	if repo == "" {
		repo = p.RepoDir
	}
	for _, a := range p.Ancestors {
		t, err := resolveTaskTx(ctx, tx, "", a.TaskKey)
		var app *model.AppError
		if errors.As(err, &app) && app.Code == model.ErrCodeNotFound {
			continue // deleted or moved meanwhile
		}
		if err != nil {
			return err
		}
		if t.Status.IsTerminal() {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO integration_branches(task_id, machine, repo_dir) VALUES (?, ?, ?)
			ON CONFLICT(task_id) DO UPDATE SET machine = excluded.machine, repo_dir = excluded.repo_dir`, t.ID, c.Machine, repo); err != nil {
			return err
		}
	}
	return nil
}

const integrationBranchSelect = `SELECT t.id, p.key, t.key, t.title, b.machine, b.repo_dir, b.pending_since, b.tried_at, b.note
	FROM integration_branches b JOIN tasks t ON t.id = b.task_id JOIN projects p ON p.id = t.project_id
	LEFT JOIN team_settings s ON s.project_id = p.id
	WHERE p.owner_id = ?`

func queryIntegrationBranchesTx(ctx context.Context, tx *Tx, where string, args ...any) ([]model.PendingLanding, error) {
	rows, err := tx.QueryContext(ctx, integrationBranchSelect+where, append([]any{tx.userID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.PendingLanding
	for rows.Next() {
		var l model.PendingLanding
		if err := rows.Scan(&l.TaskID, &l.Project, &l.Task, &l.Title, &l.Machine, &l.RepoDir, &l.Since, &l.TriedAt, &l.Note); err != nil {
			return nil, err
		}
		l.Branch = model.TaskBranchName(l.Task)
		out = append(out, l)
	}
	return out, rows.Err()
}

func pendingLandingsTx(ctx context.Context, tx *Tx, projectID int64) ([]model.PendingLanding, error) {
	where, args := ` AND b.pending_since <> '' AND p.archived = 0 AND COALESCE(s.git_flow, 1) = 1`, []any{}
	if projectID != 0 {
		where, args = where+` AND p.id = ?`, append(args, projectID)
	}
	return queryIntegrationBranchesTx(ctx, tx, where+` ORDER BY b.pending_since, t.id`, args...)
}

// PendingLandings lists the done parents whose integration branch has not landed yet.
func (s *Store) PendingLandings(ctx context.Context, project string, allProjects bool) ([]model.PendingLanding, error) {
	var out []model.PendingLanding
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var id int64
		if !allProjects {
			p, err := resolveProjectTx(ctx, tx, project)
			if err != nil {
				return err
			}
			id = p.ID
		}
		var err error
		out, err = pendingLandingsTx(ctx, tx, id)
		return err
	})
	return out, err
}

// IntegrationBranch returns what is known of a task's integration branch, or nil; Since is ""
// unless it waits to land.
func (s *Store) IntegrationBranch(ctx context.Context, taskID int64) (*model.PendingLanding, error) {
	var out *model.PendingLanding
	err := s.withReadTx(ctx, func(tx *Tx) error {
		l, err := queryIntegrationBranchesTx(ctx, tx, ` AND t.id = ?`, taskID)
		if len(l) > 0 {
			out = &l[0]
		}
		return err
	})
	return out, err
}

// ForgetIntegrationBranch is called when a task's integration branch has landed, is gone, or is
// left to its pull request.
func (s *Store) ForgetIntegrationBranch(ctx context.Context, taskID int64) error {
	return s.withTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM integration_branches WHERE task_id = ? AND task_id IN
			(SELECT t.id FROM tasks t JOIN projects p ON p.id = t.project_id WHERE p.owner_id = ?)`, taskID, tx.userID)
		return err
	})
}

// NoteLanding says why a pending landing has not happened. tried marks an attempt that failed.
func (s *Store) NoteLanding(ctx context.Context, taskID int64, note string, tried bool) error {
	note = clipRunes(Redact(strings.TrimSpace(note)), 1000)
	return s.withTx(ctx, func(tx *Tx) error {
		l, err := queryIntegrationBranchesTx(ctx, tx, ` AND t.id = ? AND b.pending_since <> ''`, taskID)
		if err != nil || len(l) == 0 || (!tried && l[0].Note == note) {
			return err
		}
		at := sql.NullString{String: nowUTC(), Valid: tried}
		_, err = tx.ExecContext(ctx, `UPDATE integration_branches SET note = ?, tried_at = COALESCE(?, tried_at) WHERE task_id = ?`, note, at, taskID)
		return err
	})
}
