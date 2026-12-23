package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ptm/internal/model"
)

type mergeTurn struct {
	model.MergeTurn
	id, agentID int64
	lastActive  string
}

func mergeTurnsTx(ctx context.Context, tx *Tx, projectID int64) ([]mergeTurn, error) {
	rows, err := tx.QueryContext(ctx, `SELECT t.id, t.branch, a.name, a.id, COALESCE(t.started_at, ''), a.last_active_at
		FROM merge_turns t JOIN agents a ON a.id = t.agent_id WHERE t.project_id = ? ORDER BY t.branch, t.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mergeTurn
	for rows.Next() {
		var t mergeTurn
		if err := rows.Scan(&t.id, &t.Branch, &t.Agent, &t.agentID, &t.StartedAt, &t.lastActive); err != nil {
			return nil, err
		}
		t.Active = t.StartedAt != ""
		out = append(out, t)
	}
	return out, rows.Err()
}

// advanceMergeTurnsTx drops expired turns and starts the next one on each branch, telling
// the agent whose turn it now is.
func advanceMergeTurnsTx(ctx context.Context, tx *Tx, projectID int64) error {
	turns, err := mergeTurnsTx(ctx, tx, projectID)
	if err != nil {
		return err
	}
	expired := map[string]string{} // branch -> agent whose turn ran out
	decided := map[string]bool{}
	for _, t := range turns {
		if decided[t.Branch] {
			continue
		}
		if t.Active && olderThan(t.StartedAt, mergeTurnExpiry) && olderThan(t.lastActive, mergeTurnExpiry) {
			if _, err := tx.ExecContext(ctx, `DELETE FROM merge_turns WHERE id = ?`, t.id); err != nil {
				return err
			}
			if _, err := addMessageTx(ctx, tx, message{projectID: projectID, kind: "event", role: "ptm", toID: t.agentID, to: t.Agent,
				body: fmt.Sprintf("Your turn to merge into %s expired. Call merge_start again before you merge or push.", t.Branch)}); err != nil {
				return err
			}
			expired[t.Branch] = t.Agent
			continue
		}
		decided[t.Branch] = true
		if t.Active {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE merge_turns SET started_at = ? WHERE id = ?`, nowUTC(), t.id); err != nil {
			return err
		}
		body := fmt.Sprintf("It is your turn to merge into %s. Call ptm_team {action: \"merge_start\", agent: %q, branch: %q} for the steps.", t.Branch, t.Agent, t.Branch)
		if who := expired[t.Branch]; who != "" {
			body += fmt.Sprintf(" %s's turn expired part-way, so check the state of %s first.", who, t.Branch)
		}
		if _, err := addMessageTx(ctx, tx, message{projectID: projectID, kind: "event", role: "ptm", toID: t.agentID, to: t.Agent, body: body, needsReply: true}); err != nil {
			return err
		}
	}
	return nil
}

// SweepMergeTurns passes on expired merge turns in all of the user's projects.
func (s *Store) SweepMergeTurns(ctx context.Context) error {
	return s.withTx(ctx, func(tx *Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT t.project_id FROM merge_turns t JOIN projects p ON p.id = t.project_id WHERE p.owner_id = ?`, tx.userID)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, id := range ids {
			if err := advanceMergeTurnsTx(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

func branchName(b string) string {
	if b = strings.TrimSpace(b); b == "" {
		return defaultBranch
	}
	return b
}

// MergeStart queues the agent to merge into branch. ahead lists the agents before it; none
// means it has the turn. expired names an agent whose turn ran out just now.
func (s *Store) MergeStart(ctx context.Context, name, branch string) (ahead []string, expired string, err error) {
	branch = branchName(branch)
	err = s.withTx(ctx, func(tx *Tx) error {
		a, err := agentByNameTx(ctx, tx, name)
		if err != nil {
			return err
		}
		pid, err := projectIDTx(ctx, tx, a.ProjectKey)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agents SET last_active_at = ? WHERE id = ?`, nowUTC(), a.ID); err != nil {
			return err
		}
		before, err := mergeTurnsTx(ctx, tx, pid)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO merge_turns(project_id, branch, agent_id, created_at) VALUES (?, ?, ?, ?)
			ON CONFLICT DO NOTHING`, pid, branch, a.ID, nowUTC()); err != nil {
			return err
		}
		var last int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM team_messages`).Scan(&last); err != nil {
			return err
		}
		if err := advanceMergeTurnsTx(ctx, tx, pid); err != nil {
			return err
		}
		// The reply already says it is the caller's turn, so the notice would be a repeat.
		if _, err := tx.ExecContext(ctx, `DELETE FROM team_messages WHERE id > ? AND to_agent_id = ? AND needs_reply = 1`, last, a.ID); err != nil {
			return err
		}
		after, err := mergeTurnsTx(ctx, tx, pid)
		if err != nil {
			return err
		}
		for _, t := range before {
			if t.Branch == branch && t.Active && !slices.ContainsFunc(after, func(u mergeTurn) bool { return u.id == t.id }) {
				expired = t.Agent
			}
		}
		for _, t := range after {
			if t.Branch != branch {
				continue
			}
			if t.agentID == a.ID {
				break
			}
			ahead = append(ahead, t.Agent)
		}
		return nil
	})
	return ahead, expired, err
}

// MergeDoneInput ends a merge turn. An empty Commit means the agent gave it up.
type MergeDoneInput struct {
	Agent, Branch, Commit, Task string
	Files                       []string
}

// MergeDone ends the agent's turn (or place in the queue), tells everyone what changed, and
// passes the turn on.
func (s *Store) MergeDone(ctx context.Context, in MergeDoneInput) error {
	branch := branchName(in.Branch)
	return s.withTx(ctx, func(tx *Tx) error {
		a, err := agentByNameTx(ctx, tx, in.Agent)
		if err != nil {
			return err
		}
		pid, err := projectIDTx(ctx, tx, a.ProjectKey)
		if err != nil {
			return err
		}
		var active bool
		err = tx.QueryRowContext(ctx, `SELECT started_at IS NOT NULL FROM merge_turns WHERE project_id = ? AND branch = ? AND agent_id = ?`, pid, branch, a.ID).Scan(&active)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if in.Commit != "" && !active {
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("it is not your turn to merge into %s", branch),
				fmt.Sprintf("Your turn may have expired. Call merge_start, then check that %s still holds everyone's work before going on.", branch))
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM merge_turns WHERE project_id = ? AND branch = ? AND agent_id = ?`, pid, branch, a.ID); err != nil {
			return err
		}
		if in.Commit != "" {
			what := ""
			if in.Task != "" {
				t, err := resolveTaskTx(ctx, tx, a.ProjectKey, in.Task)
				if err != nil {
					return err
				}
				in.Task, what = t.Key, " "+t.Key
			}
			// A plain broadcast (no recipient, no needs_reply): every other agent on the team
			// reads it with its next ptm reply, and it wakes nobody.
			body := fmt.Sprintf("%s merged%s into %s (%s). If you work from %s, merge it into your branch before your own merge.",
				a.Name, what, branch, in.Commit, branch)
			if n := len(in.Files); n > 0 {
				body += " Files: " + strings.Join(in.Files[:min(n, 20)], ", ")
				if n > 20 {
					body += fmt.Sprintf(" and %d more", n-20)
				}
				body += "."
			}
			if _, err := addMessageTx(ctx, tx, message{projectID: pid, kind: "event", role: "ptm", fromID: a.ID, task: in.Task, body: clipRunes(body, maxMessageRunes)}); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM agent_files WHERE agent_id = ?`, a.ID); err != nil {
				return err
			}
		}
		return advanceMergeTurnsTx(ctx, tx, pid)
	})
}

// ReleaseMergeTurn removes an agent from a merge queue (a control for the user).
func (s *Store) ReleaseMergeTurn(ctx context.Context, name, branch string) error {
	return s.MergeDone(ctx, MergeDoneInput{Agent: name, Branch: branch})
}
