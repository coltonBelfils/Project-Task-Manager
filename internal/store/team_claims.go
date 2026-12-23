package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ptm/internal/model"
)

type takeOverCtxKey struct{}

// WithTakeOver lets StartTask take a task another agent holds.
func WithTakeOver(ctx context.Context) context.Context {
	return context.WithValue(ctx, takeOverCtxKey{}, true)
}

// loadHoldingsTx fills in the agents' tasks and files.
func loadHoldingsTx(ctx context.Context, tx *Tx, agents []model.Agent) error {
	for i := range agents {
		a := &agents[i]
		a.Tasks, a.Files = nil, nil
		tasks, err := claimedTasksTx(ctx, tx, `c.agent_id = ?`, a.ID)
		if err != nil {
			return err
		}
		a.Tasks = tasks
		rows, err := tx.QueryContext(ctx, `SELECT path, exclusive FROM agent_files WHERE agent_id = ? ORDER BY path`, a.ID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var f model.AgentFile
			if err := rows.Scan(&f.Path, &f.Exclusive); err != nil {
				_ = rows.Close()
				return err
			}
			a.Files = append(a.Files, f)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		var unread int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM team_messages m JOIN projects p ON p.id = m.project_id
			WHERE p.owner_id = ? AND m.id > ? AND m.kind != 'log' AND COALESCE(m.from_agent_id, 0) != ?
			  AND (m.to_agent_id = ? OR (m.to_agent_id IS NULL AND m.to_name = '' AND p.key = ?))`,
			tx.userID, a.ReadPos, a.ID, a.ID, a.ProjectKey).Scan(&unread); err != nil {
			return err
		}
		a.Unread = unread
	}
	return nil
}

func scanAgentTasks(rows *sql.Rows) ([]model.AgentTask, error) {
	defer rows.Close()
	var out []model.AgentTask
	for rows.Next() {
		var t model.AgentTask
		var refs string
		if err := rows.Scan(&t.Key, &t.Title, &refs); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(refs), &t.FileRefs)
		out = append(out, t)
	}
	return out, rows.Err()
}

func claimedTasksTx(ctx context.Context, tx *Tx, where string, arg any) ([]model.AgentTask, error) {
	rows, err := tx.QueryContext(ctx, `SELECT t.key, t.title, t.file_refs FROM task_claims c JOIN tasks t ON t.id = c.task_id
		WHERE `+where+` ORDER BY c.claimed_at, t.id`, arg)
	if err != nil {
		return nil, err
	}
	return scanAgentTasks(rows)
}

// unnamedInProgressLeavesTx returns every in_progress leaf in the project that is not held
// by a live agent, including legacy or unblocked leaves without a task_claims row.
func unnamedInProgressLeavesTx(ctx context.Context, tx *Tx, projectID int64) ([]model.AgentTask, error) {
	rows, err := tx.QueryContext(ctx, `SELECT t.key, t.title, t.file_refs
		FROM tasks t
		LEFT JOIN task_claims c ON c.task_id = t.id
		WHERE t.project_id = ?
		  AND t.status = 'in_progress'
		  AND NOT EXISTS (SELECT 1 FROM tasks k WHERE k.parent_id = t.id AND k.status != 'cancelled')
		  AND c.agent_id IS NULL
		ORDER BY COALESCE(NULLIF(c.claimed_at, ''), t.updated_at), t.id`, projectID)
	if err != nil {
		return nil, err
	}
	return scanAgentTasks(rows)
}

// userHolder holds a task that the user started.
const userHolder = "user"

// claimTaskTx gives t to the context's agent (or an unnamed caller), refusing when someone
// else holds it. It runs inside StartTask's transaction, so two starts cannot both succeed.
func claimTaskTx(ctx context.Context, tx *Tx, t model.Task, role model.OwnerRole) error {
	var me *model.Agent
	if name := AgentFrom(ctx); name != "" {
		a, err := agentByNameTx(ctx, tx, name)
		if err != nil {
			return err
		}
		me = &a
	}
	var holderID sql.NullInt64
	var holder, claimedAt string
	err := tx.QueryRowContext(ctx, `SELECT agent_id, holder, claimed_at FROM task_claims WHERE task_id = ?`, t.ID).Scan(&holderID, &holder, &claimedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	held := err == nil
	if !held && t.Status == model.StatusInProgress {
		held, holder, claimedAt = true, "unnamed", t.UpdatedAt
	}
	mine := held && me != nil && holderID.Valid && holderID.Int64 == me.ID
	if held && !mine {
		if role == model.OwnerUser {
			return nil // the user may touch any task; whoever works on it keeps it
		}
		if takeOver, _ := ctx.Value(takeOverCtxKey{}).(bool); !takeOver {
			lastActive := claimedAt
			var state, statusNote, resumeAt string
			if holderID.Valid {
				if err := tx.QueryRowContext(ctx, `SELECT last_active_at, state, status_note, resume_at FROM agents WHERE id = ?`, holderID.Int64).Scan(&lastActive, &state, &statusNote, &resumeAt); err != nil {
					return err
				}
			}
			return heldError(t.Key, holder, holderID.Valid, lastActive, state, statusNote, resumeAt, me != nil)
		}
		if holderID.Valid {
			by := "another agent"
			if me != nil {
				by = me.Name
			}
			if _, err := addMessageTx(ctx, tx, message{projectID: t.ProjectID, kind: "event", role: "ptm", toID: holderID.Int64, to: holder,
				task: t.Key, body: fmt.Sprintf("%s took over %s from you. Stop working on it.", by, t.Key)}); err != nil {
				return err
			}
		}
		// Deleted rather than updated, so the old holder's files are released with its last claim.
		if _, err := closeOpenAttemptsTx(ctx, tx, t.ID, model.AttemptTakenOver, nowUTC()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ?`, t.ID); err != nil {
			return err
		}
	}
	now := nowUTC()
	var agentID any
	holder = "unnamed"
	if role == model.OwnerUser {
		holder = userHolder
	}
	if me != nil {
		agentID, holder = me.ID, me.Name
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_claims(task_id, agent_id, holder, claimed_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(task_id) DO UPDATE SET claimed_at = excluded.claimed_at`, t.ID, agentID, holder, now); err != nil {
		return err
	}
	if mine {
		if _, err := ensureOpenAttemptTx(ctx, tx, t, me, claimedAt, now); err != nil {
			return err
		}
		return nil
	}
	if !(role == model.OwnerUser && me == nil && t.OwnerRole == model.OwnerUser) {
		if err := openAttemptTx(ctx, tx, t, me, now); err != nil {
			return err
		}
	}
	if me == nil {
		return nil
	}
	_, err = addMessageTx(ctx, tx, message{projectID: t.ProjectID, kind: "log", role: "ptm", task: t.Key,
		body: fmt.Sprintf("%s started %s: %s", me.Name, t.Key, t.Title)})
	return err
}

func heldError(key, holder string, named bool, lastActive, state, statusNote, resumeAt string, callerNamed bool) error {
	stale := olderThan(lastActive, claimStaleAfter)
	var msg, hint string
	switch {
	case named:
		msg = fmt.Sprintf("%s is already being worked on by agent %s, last active %s", key, holder, ago(lastActive))
		if state == model.AgentRateLimited {
			switch {
			case resumeAt != "":
				msg += fmt.Sprintf(" (rate limited until %s (%s))", resumeAt, FormatUntil(resumeAt))
			case statusNote != "":
				msg += fmt.Sprintf(" (rate limited: %s)", statusNote)
			default:
				msg += " (rate limited)"
			}
		}
		hint = fmt.Sprintf(`Pick another task, or ask them: ptm_team {action: "send", to: %q, message: "..."}.`, holder)
		if !callerNamed {
			hint += fmt.Sprintf(" If you are %s, pass agent: %q.", holder, holder)
		}
	case holder == "user":
		msg = fmt.Sprintf("%s was started by the user, %s", key, ago(lastActive))
		hint = "Pick another task, or ask the user."
	default:
		msg = fmt.Sprintf("%s is already in progress, started %s by an agent that gave no name", key, ago(lastActive))
		hint = `If that was you, carry on; ptm_show {detail: "full"} has its context. Otherwise pick another task.`
	}
	if stale {
		hint += " The holder looks gone, so you may take it with take_over: true. Check for its unfinished branch or edits first."
	} else {
		hint += " Use take_over: true only if the user says so."
	}
	return model.NewAppError(model.ErrCodeConflict, msg, hint)
}

// ReleaseClaim frees a task for other agents and returns it to todo (a control for the user).
func (s *Store) ReleaseClaim(ctx context.Context, project, ref string) error {
	return s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, project, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, false); err != nil {
			return err
		}
		var holderID sql.NullInt64
		var holder, claimedAt string
		err = tx.QueryRowContext(ctx, `SELECT agent_id, holder, claimed_at FROM task_claims WHERE task_id = ?`, t.ID).Scan(&holderID, &holder, &claimedAt)
		if errors.Is(err, sql.ErrNoRows) {
			if t.Status != model.StatusInProgress {
				return notFoundErr(t.Key + " is not claimed")
			}
			err = nil
		} else if err != nil {
			return err
		}
		if holderID.Valid {
			if _, err := addMessageTx(ctx, tx, message{projectID: t.ProjectID, kind: "event", role: "ptm", toID: holderID.Int64, to: holder,
				task: t.Key, body: fmt.Sprintf("The user released your claim on %s. Stop working on it.", t.Key)}); err != nil {
				return err
			}
		}
		return releaseInProgressTx(ctx, tx, t, holderID, claimedAt)
	})
}

// releaseInProgressTx puts an in_progress task back to todo, closes its attempt and drops its
// claim.
func releaseInProgressTx(ctx context.Context, tx *Tx, t model.Task, holderID sql.NullInt64, claimedAt string) error {
	now := nowUTC()
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'todo', version = version + 1, updated_at = ? WHERE id = ? AND status = 'in_progress'`, now, t.ID); err != nil {
		return err
	}
	closed, err := closeOpenAttemptsTx(ctx, tx, t.ID, model.AttemptReleased, now)
	if err != nil {
		return err
	}
	if closed == 0 {
		var holderAgent *model.Agent
		if holderID.Valid {
			if a, err := agentByIDTx(ctx, tx, holderID.Int64); err == nil {
				holderAgent = &a
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if _, err := insertClosedAttemptTx(ctx, tx, t, holderAgent, model.AttemptReleased, nonEmptyOr(claimedAt, t.UpdatedAt), now, now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ?`, t.ID); err != nil {
		return err
	}
	if t.ParentID != nil {
		_, _, err = syncAncestorsTx(ctx, tx, t.ParentID, string(model.OwnerUser), "")
	}
	return err
}

// endGoneAgentTx ends an agent whose session no longer exists (its thread was archived or
// deleted): its tasks go back to todo with a comment saying why, and it leaves the team.
func endGoneAgentTx(ctx context.Context, tx *Tx, a model.Agent, reason string) error {
	tasks, err := claimedTasksTx(ctx, tx, `c.agent_id = ?`, a.ID)
	if err != nil {
		return err
	}
	reason = cleanStatusNote(reason)
	if reason == "" {
		reason = "its session ended"
	}
	for _, at := range tasks {
		// Not resolveWritableTaskTx: this is housekeeping, which an archived project allows too.
		t, err := resolveTaskTx(ctx, tx, a.ProjectKey, at.Key)
		if err != nil {
			return err
		}
		var claimedAt string
		if err := tx.QueryRowContext(ctx, `SELECT claimed_at FROM task_claims WHERE task_id = ?`, t.ID).Scan(&claimedAt); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if t.Status == model.StatusInProgress {
			if err := releaseInProgressTx(ctx, tx, t, sql.NullInt64{Int64: a.ID, Valid: true}, claimedAt); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_comments(task_id, author_role, author_name, body, created_at)
			VALUES (?, 'agent', 'ptm', ?, ?)`, t.ID,
			fmt.Sprintf("Released: agent %s ended (%s) while it held this task. Check its worktree and branch for unfinished work before starting again.", a.Name, reason),
			nowUTC()); err != nil {
			return err
		}
	}
	if err := leaveTx(ctx, tx, a.ID); err != nil {
		return err
	}
	pid, err := projectIDTx(ctx, tx, a.ProjectKey)
	if err != nil {
		return err
	}
	return advanceMergeTurnsTx(ctx, tx, pid)
}

type claimHolder struct {
	agentID         sql.NullInt64
	name, claimedAt string
}

// releasableClaimTx returns who holds an in_progress task, refusing a caller that may not give
// it up: only the holding agent (or an unnamed one for an unnamed claim) and the user may.
func releasableClaimTx(ctx context.Context, tx *Tx, t model.Task, actorRole model.OwnerRole) (claimHolder, error) {
	var c claimHolder
	if err := guardUserOwned(t, actorRole, "released"); err != nil {
		return c, err
	}
	if t.Status != model.StatusInProgress {
		return c, model.NewAppError(model.ErrCodeValidation,
			fmt.Sprintf("%s is not in progress (status: %s), so there is nothing to release", t.Key, t.Status), "")
	}
	err := tx.QueryRowContext(ctx, `SELECT agent_id, holder, claimed_at FROM task_claims WHERE task_id = ?`, t.ID).Scan(&c.agentID, &c.name, &c.claimedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	} else if err != nil {
		return c, err
	}
	if actorRole == model.OwnerUser {
		return c, nil
	}
	return c, claimRefusal(ctx, t.Key, c, "release", "")
}

// claimRefusal refuses the calling agent an action on a task that a named agent or the user
// holds. An unnamed claim refuses nobody.
func claimRefusal(ctx context.Context, key string, c claimHolder, verb, more string) error {
	me := AgentFrom(ctx)
	switch {
	case c.name == "user":
		return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s was started by the user", key), fmt.Sprintf("Only the user can %s it.", verb))
	case c.agentID.Valid && !strings.EqualFold(c.name, me):
		hint := fmt.Sprintf("Only %s or the user can %s it.", c.name, verb)
		if me == "" {
			hint += fmt.Sprintf(" If you are %s, pass agent: %q.", c.name, c.name)
		}
		return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s is held by agent %s", key, c.name), hint+more)
	}
	return nil
}

// asSystem marks a change ptm makes by itself, which no agent's claim stops.
func asSystem(ctx context.Context) context.Context {
	return context.WithValue(ctx, systemCtxKey{}, true)
}

// guardHeldTx refuses an agent a change that would end the work on any of the tasks ids while
// another agent, or the user, holds one of them (PTM-892). An open subtask counts: a task with
// subtasks is not worked on itself, so the first one ends its holder's claim (PTM-949).
// Taking a task over goes through StartTask, which tells the old holder.
func guardHeldTx(ctx context.Context, tx *Tx, ids []int64, actorRole model.OwnerRole, verb string) error {
	if system, _ := ctx.Value(systemCtxKey{}).(bool); system || actorRole == model.OwnerUser {
		return nil
	}
	if len(ids) == 0 {
		return nil
	}
	byUser, _ := ctx.Value(byUserCtxKey{}).(bool) // the user said so: their own claim is no obstacle
	// Few tasks are claimed at any time, so read them all rather than ask for each id.
	rows, err := tx.QueryContext(ctx, `
		SELECT t.id, p.key || '-' || t.task_num, c.agent_id, c.holder, c.claimed_at
		FROM task_claims c JOIN tasks t ON t.id = c.task_id JOIN projects p ON p.id = t.project_id
		WHERE t.status = 'in_progress' ORDER BY t.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var key string
		var c claimHolder
		if err := rows.Scan(&id, &key, &c.agentID, &c.name, &c.claimedAt); err != nil {
			return err
		}
		if !slices.Contains(ids, id) || (byUser && c.name == "user") {
			continue
		}
		if err := claimRefusal(ctx, key, c, verb,
			" If they are gone for 2 hours or the user told you to, take it over first with ptm_start {take_over: true}."); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ReleaseTask hands an in_progress task back to todo for whoever started it: the agent that
// holds it (named by the context, or an unnamed agent for an unnamed claim) or the user.
// An agent cannot release a task another agent or the user holds. reason goes to the activity log.
func (s *Store) ReleaseTask(ctx context.Context, project, ref, reason string, actorRole model.OwnerRole, actorName string) (model.Task, error) {
	roleStr, nameStr := normalizeActor(actorRole, actorName)
	var key string
	err := s.withTx(ctx, func(tx *Tx) error {
		t, err := resolveWritableTaskTx(ctx, tx, project, ref)
		if err != nil {
			return err
		}
		if err := guardDispatchedTx(ctx, tx, t.ID, false); err != nil {
			return err
		}
		claim, err := releasableClaimTx(ctx, tx, t, actorRole)
		if err != nil {
			return err
		}
		holderID, holder, claimedAt := claim.agentID, claim.name, claim.claimedAt
		me := AgentFrom(ctx)
		// The task_claims_release trigger drops the claim (and the holder's files with its last one).
		now := nowUTC()
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'todo', version = version + 1, updated_at = ? WHERE id = ?`, now, t.ID); err != nil {
			return err
		}
		closed, err := closeOpenAttemptsTx(ctx, tx, t.ID, model.AttemptReleased, now)
		if err != nil {
			return err
		}
		if closed == 0 {
			var holderAgent *model.Agent
			if holderID.Valid {
				if a, err := agentByIDTx(ctx, tx, holderID.Int64); err == nil {
					holderAgent = &a
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			if _, err := insertClosedAttemptTx(ctx, tx, t, holderAgent, model.AttemptReleased, nonEmptyOr(claimedAt, t.UpdatedAt), now, now); err != nil {
				return err
			}
		}
		if t.ParentID != nil {
			if _, _, err := syncAncestorsTx(ctx, tx, t.ParentID, roleStr, nameStr); err != nil {
				return err
			}
		}
		if err := logActivityTx(ctx, tx, t.ProjectID, &t.ID, roleStr, nameStr, "task_released", map[string]any{
			"key":    t.Key,
			"holder": holder,
			"reason": reason,
		}); err != nil {
			return err
		}
		if me != "" {
			body := fmt.Sprintf("%s released %s: %s", me, t.Key, t.Title)
			if r := strings.TrimSpace(reason); r != "" {
				body += " (" + r + ")"
			}
			if _, err := addMessageTx(ctx, tx, message{projectID: t.ProjectID, kind: "log", role: "ptm", task: t.Key, body: body}); err != nil {
				return err
			}
		}
		key = t.Key
		return nil
	})
	if err != nil {
		return model.Task{}, err
	}
	detail, err := s.GetTask(ctx, project, key)
	return detail.Task, err
}

// OverlapsWith lists live agents, other than the context's, whose files overlap refs.
func (s *Store) OverlapsWith(ctx context.Context, project string, refs []string) ([]model.Overlap, error) {
	agents, err := s.ListAgents(ctx, project)
	if err != nil {
		return nil, err
	}
	return Overlaps(agents, AgentFrom(ctx), refs), nil
}

// Overlaps lists the agents in agents, except self and stale ones, whose files overlap refs.
func Overlaps(agents []model.Agent, self string, refs []string) []model.Overlap {
	var out []model.Overlap
	for _, a := range agents {
		if a.Stale || strings.EqualFold(a.Name, self) {
			continue
		}
		o := model.Overlap{Agent: a.Name, State: a.State}
		add := func(f string) {
			p := cleanFile(f)
			if p == "" || slices.Contains(o.Files, p) {
				return
			}
			if slices.ContainsFunc(refs, func(r string) bool {
				c := cleanFile(r)
				return c != "" && model.PathsOverlap(c, p)
			}) {
				o.Files = append(o.Files, p)
			}
		}
		for _, t := range a.Tasks {
			o.Tasks = append(o.Tasks, t.Key)
			for _, f := range t.FileRefs {
				add(f)
			}
		}
		for _, f := range a.Files {
			add(f.Path)
		}
		if len(o.Files) > 0 {
			out = append(out, o)
		}
	}
	return out
}

// ClaimFiles makes files exclusively the agent's, refusing any that another live agent holds
// exclusively or has edited.
func (s *Store) ClaimFiles(ctx context.Context, name string, files []string) (model.Agent, error) {
	var out model.Agent
	err := s.withTx(ctx, func(tx *Tx) error {
		a, err := agentByNameTx(ctx, tx, name)
		if err != nil {
			return err
		}
		if len(files) == 0 {
			return model.NewAppError(model.ErrCodeValidation, "files is required", "List repository-relative paths.")
		}
		team, err := listAgentsTx(ctx, tx, a.ProjectKey)
		if err != nil {
			return err
		}
		for _, f := range files {
			p := cleanFile(f)
			if p == "" {
				return validationErr(fmt.Sprintf("%q is not a repository-relative file or directory", f))
			}
			for _, o := range team {
				if o.ID == a.ID || o.Stale {
					continue
				}
				for _, held := range o.Files {
					if model.PathsOverlap(p, held.Path) {
						return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("agent %s is already working in %s", o.Name, held.Path),
							fmt.Sprintf(`Agree with them first: ptm_team {action: "send", to: %q, needs_reply: true, message: "..."}.`, o.Name))
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO agent_files(agent_id, path, exclusive, created_at) VALUES (?, ?, 1, ?)
				ON CONFLICT DO UPDATE SET exclusive = 1`, a.ID, p, nowUTC()); err != nil {
				return err
			}
		}
		agents := []model.Agent{a}
		err = loadHoldingsTx(ctx, tx, agents)
		out = agents[0]
		return err
	})
	return out, err
}

// ReleaseFiles gives up the agent's hold on files; none means all of them.
func (s *Store) ReleaseFiles(ctx context.Context, name string, files []string) error {
	return s.withTx(ctx, func(tx *Tx) error {
		a, err := agentByNameTx(ctx, tx, name)
		if err != nil {
			return err
		}
		if len(files) == 0 {
			_, err := tx.ExecContext(ctx, `DELETE FROM agent_files WHERE agent_id = ?`, a.ID)
			return err
		}
		for _, f := range files {
			if _, err := tx.ExecContext(ctx, `DELETE FROM agent_files WHERE agent_id = ? AND path = ?`, a.ID, cleanFile(f)); err != nil {
				return err
			}
		}
		return nil
	})
}

// cleanFile normalizes a file ref or path to a repository-relative path, or returns "".
func cleanFile(f string) string {
	if p := model.FileRefPath(f); p != "" {
		f = p
	}
	return model.CleanPath(f)
}
