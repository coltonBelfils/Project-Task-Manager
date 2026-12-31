package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ptm/internal/model"
)

var agentNames = strings.Fields(`blue green red amber violet teal coral indigo olive silver
	copper jade ruby cobalt ivory plum sage bronze pearl onyx cedar maple willow aspen
	falcon heron otter lynx badger raven comet ember river canyon harbor meadow`)

func olderThan(ts string, d time.Duration) bool {
	t, err := time.Parse(time.RFC3339Nano, ts)
	return err != nil || time.Since(t) > d
}

// RateLimitBlocksWake reports whether a rate-limited agent should still pause automated wakes at now.
func RateLimitBlocksWake(a model.Agent, now time.Time) bool {
	if a.State != model.AgentRateLimited {
		return false
	}
	if a.ResumeAt == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339Nano, a.ResumeAt)
	if err != nil {
		return true
	}
	return now.Before(t)
}

const agentCols = `a.id, a.name, p.key, a.session_key, a.provider, a.model, a.machine, a.worktree, a.thread, a.thread_url,
	a.state, a.wake_paused, a.wake_error, a.wake_error_at, a.status_note, a.resume_at, a.read_pos, a.last_active_at`

func scanAgent(r rowScanner) (model.Agent, error) {
	var a model.Agent
	err := r.Scan(&a.ID, &a.Name, &a.ProjectKey, &a.SessionKey, &a.Provider, &a.Model, &a.Machine, &a.Worktree, &a.Thread, &a.ThreadURL,
		&a.State, &a.WakePaused, &a.WakeError, &a.WakeErrorAt, &a.StatusNote, &a.ResumeAt, &a.ReadPos, &a.LastActiveAt)
	a.Stale = olderThan(a.LastActiveAt, claimStaleAfter)
	return a, err
}

func agentByNameTx(ctx context.Context, tx *Tx, name string) (model.Agent, error) {
	a, err := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents a JOIN projects p ON p.id = a.project_id
		WHERE a.owner_id = ? AND LOWER(a.name) = LOWER(?) AND a.left_at IS NULL`, tx.userID, strings.TrimSpace(name)))
	if errors.Is(err, sql.ErrNoRows) {
		return a, model.NewAppError(model.ErrCodeNotFound, fmt.Sprintf("no agent named %q is on the team", name),
			`Join with ptm_team {action: "join"} to get a name, or see who is here with ptm_team {action: "status"}.`)
	}
	return a, err
}

// agentName normalizes and checks a team name; "" stays "". Reserved names would read as the
// person, ptm itself or everyone.
func agentName(raw, hint string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if len(name) > 24 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return "", model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid agent name %q", raw), hint)
	}
	switch name {
	case "user", "ptm", "unnamed", "all", "everyone":
		return "", validationErr(fmt.Sprintf("agent name %q is reserved", name))
	}
	return name, nil
}

// JoinTeam registers an agent session and gives it a name. A session that joined before keeps
// its name; so does a named agent without a session key (one that runs without ptm-link).
func (s *Store) JoinTeam(ctx context.Context, in model.JoinRequest) (model.Agent, error) {
	var out model.Agent
	if strings.TrimSpace(in.Project) == "" && len(in.Paths) > 0 {
		for _, path := range in.Paths {
			if p, err := s.DetectProject(ctx, path); err != nil {
				return out, err
			} else if p != nil {
				in.Project = p.Key
				break
			}
		}
		if in.Project == "" {
			return out, notFoundErr("no ptm project for this repository")
		}
	}
	err := s.withTx(ctx, func(tx *Tx) error {
		p, err := resolveWritableProjectTx(ctx, tx, in.Project)
		if err != nil {
			return err
		}
		now := nowUTC()
		name, err := agentName(in.Name, "Use up to 24 letters, digits or dashes, or leave it out to get one.")
		if err != nil {
			return err
		}
		if err := sweepIdleAgentsTx(ctx, tx); err != nil {
			return err
		}
		live, err := liveAgentsTx(ctx, tx)
		if err != nil {
			return err
		}
		taken := map[string]bool{}
		for _, a := range live {
			bySession := in.SessionKey != "" && a.SessionKey == in.SessionKey
			byName := in.SessionKey == "" && name != "" && a.SessionKey == "" && a.Name == name
			if bySession || byName {
				out = a
			} else if olderThan(a.LastActiveAt, agentGoneAfter) {
				if err := leaveTx(ctx, tx, a.ID); err != nil {
					return err
				}
			} else {
				taken[a.Name] = true
			}
		}
		if out.ID == 0 && in.SessionKey != "" {
			// A session that finished its work comes back as the agent it was, if its name is free.
			if out, err = reviveAgentTx(ctx, tx, model.AgentBusy, `a.session_key = ?`, in.SessionKey); err != nil {
				return err
			}
		}
		modelIn := cleanModel(in.Model)
		if out.ID != 0 {
			_, err := tx.ExecContext(ctx, `UPDATE agents SET project_id = ?, last_active_at = ?,
				provider = COALESCE(NULLIF(?, ''), provider), model = COALESCE(NULLIF(?, ''), model),
				machine = COALESCE(NULLIF(?, ''), machine),
				worktree = COALESCE(NULLIF(?, ''), worktree), thread = COALESCE(NULLIF(?, ''), thread),
				thread_url = COALESCE(NULLIF(?, ''), thread_url) WHERE id = ?`,
				p.ID, now, in.Provider, modelIn, in.Machine, in.Worktree, in.Thread, in.ThreadURL, out.ID)
			if err != nil {
				return err
			}
			out, err = agentByNameTx(ctx, tx, out.Name)
			return err
		}
		if name != "" && taken[name] {
			return model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("another agent is already named %q", name), "Leave name out to get a free one.")
		}
		if name == "" {
			// Prefer a free name that no session gave up within the last hour.
			recent, err := recentlyLeftNamesTx(ctx, tx)
			if err != nil {
				return err
			}
			for i := range agentNames {
				n := agentNames[(int(p.ID)*7+i)%len(agentNames)]
				if !taken[n] && !recent[n] {
					name = n
					break
				}
			}
		}
		for i := 0; name == ""; i++ {
			// Start each project somewhere else in the list so names differ between projects.
			n := agentNames[(int(p.ID)*7+i)%len(agentNames)]
			if i >= len(agentNames) {
				n = fmt.Sprintf("%s-%d", n, i/len(agentNames)+1)
			}
			if !taken[n] {
				name = n
			}
		}
		var last int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM team_messages`).Scan(&last); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO agents(owner_id, project_id, name, session_key, provider, model, machine, worktree,
			thread, thread_url, read_pos, joined_at, last_active_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			tx.userID, p.ID, name, in.SessionKey, in.Provider, modelIn, in.Machine, in.Worktree, in.Thread, in.ThreadURL, last, now, now); err != nil {
			return err
		}
		out, err = agentByNameTx(ctx, tx, name)
		return err
	})
	return out, err
}

// finishedAgentsTx returns the project's sessions that left the team within agentHiddenAfter
// and could come back (they have a session or thread), newest first, one per name, leaving out
// names someone on the team holds now.
func finishedAgentsTx(ctx context.Context, tx *Tx, projectID int64) ([]model.Agent, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+agentCols+` FROM agents a JOIN projects p ON p.id = a.project_id
		WHERE a.owner_id = ? AND a.project_id = ? AND a.left_at IS NOT NULL AND a.left_at > ?
		AND (a.session_key != '' OR a.thread != '')
		AND NOT EXISTS (SELECT 1 FROM agents b WHERE b.owner_id = a.owner_id AND b.left_at IS NULL AND LOWER(b.name) = LOWER(a.name))
		ORDER BY a.left_at DESC, a.id DESC`, tx.userID, projectID, time.Now().Add(-agentHiddenAfter).UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Agent
	seen := map[string]bool{}
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		if k := strings.ToLower(a.Name); !seen[k] && len(out) < 30 {
			seen[k] = true
			a.Stale = false
			out = append(out, a)
		}
	}
	return out, rows.Err()
}

func liveAgentsTx(ctx context.Context, tx *Tx) ([]model.Agent, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+agentCols+` FROM agents a JOIN projects p ON p.id = a.project_id
		WHERE a.owner_id = ? AND a.left_at IS NULL ORDER BY a.id`, tx.userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// leaveTx frees an agent's name, files and merge turns. Its tasks stay in progress, held by a
// name that no longer answers, so they can be taken over.
func leaveTx(ctx context.Context, tx *Tx, id int64) error {
	for _, q := range []string{
		`UPDATE agents SET left_at = last_active_at WHERE id = ?`,
		`DELETE FROM agent_files WHERE agent_id = ?`,
		`DELETE FROM merge_turns WHERE agent_id = ?`,
		`UPDATE task_claims SET agent_id = NULL, claimed_at = '' WHERE agent_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

// LeaveTeam ends an agent's membership.
func (s *Store) LeaveTeam(ctx context.Context, name string) error {
	return s.withTx(ctx, func(tx *Tx) error {
		a, err := agentByNameTx(ctx, tx, name)
		if err != nil {
			return err
		}
		if err := guardRunAgentTx(ctx, tx, a.Name); err != nil {
			return err
		}
		pid, err := projectIDTx(ctx, tx, a.ProjectKey)
		if err != nil {
			return err
		}
		if err := leaveTx(ctx, tx, a.ID); err != nil {
			return err
		}
		return advanceMergeTurnsTx(ctx, tx, pid)
	})
}

// GetAgent returns the named live agent without updating its activity timestamp.
func (s *Store) GetAgent(ctx context.Context, name string) (model.Agent, error) {
	var out model.Agent
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		out, err = agentByNameTx(ctx, tx, name)
		return err
	})
	return out, err
}

// TouchAgent records activity and returns the agent.
func (s *Store) TouchAgent(ctx context.Context, name string) (model.Agent, error) {
	return s.ReportAgent(ctx, model.TeamEvent{Agent: name})
}

// activeWriteEvery is how exact the last_active_at of a busy agent is. Whatever reads it counts in
// minutes or more (idleGrace is the shortest).
const activeWriteEvery = 30 * time.Second

// AgentActive records that an agent made a ptm call. Each call says so, and most say nothing new:
// those only read, so that they do not wait for the one SQLite writer (PTM-884).
func (s *Store) AgentActive(ctx context.Context, name string) (model.Agent, error) {
	a, err := s.GetAgent(ctx, name)
	if err == nil && a.State == model.AgentBusy && a.WakeError == "" && a.StatusNote == "" && a.ResumeAt == "" &&
		!olderThan(a.LastActiveAt, activeWriteEvery) {
		return a, nil
	}
	return s.ReportAgent(ctx, model.TeamEvent{Agent: name, State: model.AgentBusy})
}

// ReportAgent applies what ptm-link (or an MCP call) knows about an agent.
func (s *Store) ReportAgent(ctx context.Context, ev model.TeamEvent) (model.Agent, error) {
	if err := validateTelemetryDelta(ev.Telemetry); err != nil {
		return model.Agent{}, err
	}
	if err := validateUsage(ev.Usage); err != nil {
		return model.Agent{}, err
	}
	modelIn := cleanModel(ev.Model)
	if modelIn == "" && ev.Telemetry != nil {
		modelIn = cleanModel(ev.Telemetry.Model)
	}
	var out model.Agent
	err := s.withTx(ctx, func(tx *Tx) error {
		a, err := agentByNameTx(ctx, tx, ev.Agent)
		var app *model.AppError
		if key := strings.TrimSpace(ev.SessionKey); key != "" && errors.As(err, &app) && app.Code == model.ErrCodeNotFound {
			// The session's first hook joined it under a stray name that a bind has since retired
			// (PTM-414): the event belongs to the agent the session is bound to now.
			if b, berr := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents a JOIN projects p ON p.id = a.project_id
				WHERE a.owner_id = ? AND a.session_key = ? AND a.left_at IS NULL`, tx.userID, key)); berr == nil {
				a, err = b, nil
				ev.ReadTo = 0 // the stray's read position says nothing about the bound agent's inbox
			} else if !errors.Is(berr, sql.ErrNoRows) {
				return berr
			}
		}
		if errors.As(err, &app) && app.Code == model.ErrCodeNotFound && ev.State == model.AgentBusy && !ev.Quiet {
			// An agent that finished its work is working again: bring it back if its name is free.
			if b, rerr := reviveAgentTx(ctx, tx, model.AgentBusy, `LOWER(a.name) = LOWER(?)`, strings.TrimSpace(ev.Agent)); rerr != nil {
				return rerr
			} else if b.ID != 0 {
				a, err = b, nil
			}
		}
		if err != nil {
			return err
		}
		switch ev.State {
		case "", model.AgentBusy, model.AgentIdle, model.AgentInterrupted, model.AgentRateLimited:
		default:
			return validationErr(fmt.Sprintf("invalid agent state %q", ev.State))
		}
		var resumeAtIn string
		if raw := strings.TrimSpace(ev.ResumeAt); raw != "" {
			parsed, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid resume_at timestamp %q", ev.ResumeAt), "Use RFC3339 format.")
			}
			resumeAtIn = parsed.UTC().Format(time.RFC3339)
		}
		now := nowUTC()
		active := now
		if ev.Quiet {
			active = a.LastActiveAt
		}
		wakeErr, wakeErrAt := a.WakeError, a.WakeErrorAt
		if w := strings.TrimSpace(ev.WakeError); w != "" {
			wakeErr, wakeErrAt = clipRunes(w, 300), now
		} else if ev.ClearWakeError || !ev.Quiet {
			wakeErr, wakeErrAt = "", ""
		}
		nextState := a.State
		if ev.State != "" {
			nextState = ev.State
		}
		statusNote, resumeAt := a.StatusNote, a.ResumeAt
		switch {
		case ev.State == model.AgentRateLimited:
			statusNote, resumeAt = cleanStatusNote(ev.StatusNote), resumeAtIn
		case ev.StatusNote != "" || resumeAtIn != "":
			statusNote, resumeAt = cleanStatusNote(ev.StatusNote), resumeAtIn
		case ev.ClearStatusNote || (!ev.Quiet && nextState != model.AgentRateLimited):
			statusNote, resumeAt = "", ""
		}
		// A read position only moves forward, and never past a message that exists.
		if _, err := tx.ExecContext(ctx, `UPDATE agents SET last_active_at = ?, state = COALESCE(NULLIF(?, ''), state),
			model = COALESCE(NULLIF(?, ''), model),
			thread_url = COALESCE(NULLIF(?, ''), thread_url),
			read_pos = MAX(read_pos, MIN(?, (SELECT COALESCE(MAX(id), 0) FROM team_messages))),
			wake_error = ?, wake_error_at = ?, status_note = ?, resume_at = ? WHERE id = ?`,
			active, ev.State, modelIn, strings.TrimSpace(ev.ThreadURL), ev.ReadTo, wakeErr, wakeErrAt, statusNote, resumeAt, a.ID); err != nil {
			return err
		}
		if p := cleanFile(ev.Edited); p != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO agent_files(agent_id, path, created_at) VALUES (?, ?, ?)
				ON CONFLICT DO NOTHING`, a.ID, p, now); err != nil {
				return err
			}
		}
		out, err = agentByNameTx(ctx, tx, a.Name)
		if err != nil {
			return err
		}
		if ev.ID != "" && (ev.Telemetry != nil || len(ev.Usage) > 0) {
			repeat, err := repeatedEventTx(ctx, tx, ev.ID, now)
			if err != nil {
				return err
			}
			if repeat {
				ev.Telemetry, ev.Usage = nil, nil
			}
		}
		delta, mod := ev.Telemetry, modelIn
		if len(ev.Usage) > 0 {
			sum, err := recordUsageTx(ctx, tx, out, ev.Usage, now)
			if err != nil {
				return err
			}
			if delta != nil { // its token counts give way to the agent's records
				sum.DurationMs = delta.DurationMs
			}
			delta = sum
			if mod == "" {
				mod = sum.Model
			}
		}
		if err := applyAgentTelemetryDeltaTx(ctx, tx, out, mod, delta, len(ev.Usage) > 0, now); err != nil {
			return err
		}
		if ev.Gone != "" {
			if err := endGoneAgentTx(ctx, tx, out, ev.Gone); err != nil {
				return err
			}
			out.Dormant = true
			return nil
		}
		// An agent exists only while it has work: one whose turn ended holding nothing leaves.
		if ev.State == model.AgentIdle || ev.State == model.AgentInterrupted {
			held, err := agentHoldsWorkTx(ctx, tx, out)
			if err != nil || held {
				return err
			}
			if err := leaveTx(ctx, tx, out.ID); err != nil {
				return err
			}
			out.Dormant = true
		}
		return nil
	})
	return out, err
}

// eventIDsKept is how long the ids of recorded reports are remembered.
const eventIDsKept = 7 * 24 * time.Hour

// repeatedEventTx records the id of a report with token counts, and says whether those were
// recorded before: ptm-link repeats a report whose reply it never got.
func repeatedEventTx(ctx context.Context, tx *Tx, id, now string) (bool, error) {
	if len(id) > 100 {
		return false, validationErr("event id too long")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_event_ids WHERE created_at < ?`,
		time.Now().Add(-eventIDsKept).UTC().Format(time.RFC3339Nano)); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO agent_event_ids(owner_id, id, created_at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, tx.userID, id, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 0, err
}

// agentHoldsWorkTx reports whether an agent still has something to do or to wait for: a claimed
// task, files it claimed for itself, a merge turn, an active dispatch run, a question to a live
// agent (needs_reply, within the last day) that has no answer yet, or an unread message from
// the user (within the last day).
func agentHoldsWorkTx(ctx context.Context, tx *Tx, a model.Agent) (bool, error) {
	var held bool
	err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM task_claims WHERE agent_id = ?1)
		OR EXISTS (SELECT 1 FROM agent_files WHERE agent_id = ?1 AND exclusive = 1)
		OR EXISTS (SELECT 1 FROM merge_turns WHERE agent_id = ?1)
		OR EXISTS (SELECT 1 FROM dispatch_runs WHERE owner_id = ?2 AND (LOWER(agent_name) = LOWER(?3) OR LOWER(requested_by_agent) = LOWER(?3))
			AND state NOT IN ('succeeded', 'failed', 'cancelled'))
		OR EXISTS (SELECT 1 FROM team_messages q JOIN agents b ON b.id = q.to_agent_id AND b.left_at IS NULL
			WHERE q.from_agent_id = ?1 AND q.needs_reply = 1 AND q.created_at > ?4
			AND NOT EXISTS (SELECT 1 FROM team_messages r WHERE r.from_agent_id = q.to_agent_id AND r.to_agent_id = ?1 AND r.id > q.id))
		OR EXISTS (SELECT 1 FROM team_messages m WHERE m.to_agent_id = ?1 AND m.from_role = 'user' AND m.id > ?5 AND m.created_at > ?4)`,
		a.ID, tx.userID, a.Name, time.Now().Add(-agentHiddenAfter).UTC().Format(time.RFC3339Nano), a.ReadPos).Scan(&held)
	return held, err
}

// reviveAgentTx brings back the most recent agent matching where that left within the last
// week, if its name and session are free, in the given state. It returns the zero Agent if
// there is none.
func reviveAgentTx(ctx context.Context, tx *Tx, state, where string, arg any) (model.Agent, error) {
	var id int64
	var name, session string
	err := tx.QueryRowContext(ctx, `SELECT a.id, a.name, a.session_key FROM agents a WHERE a.owner_id = ? AND `+where+`
		AND a.left_at IS NOT NULL AND a.left_at > ? ORDER BY a.left_at DESC, a.id DESC LIMIT 1`,
		tx.userID, arg, time.Now().Add(-agentGoneAfter).UTC().Format(time.RFC3339Nano)).Scan(&id, &name, &session)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Agent{}, nil
	}
	if err != nil {
		return model.Agent{}, err
	}
	var busy bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM agents WHERE owner_id = ?1 AND left_at IS NULL
		AND (LOWER(name) = LOWER(?2) OR (?3 != '' AND session_key = ?3)))`, tx.userID, name, session).Scan(&busy); err != nil || busy {
		return model.Agent{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE agents SET left_at = NULL, state = ?, status_note = '', resume_at = '',
		last_active_at = ? WHERE id = ?`, state, nowUTC(), id); err != nil {
		return model.Agent{}, err
	}
	return agentByNameTx(ctx, tx, name)
}

// recentlyLeftNamesTx returns the names that sessions gave up within nameCooldown.
func recentlyLeftNamesTx(ctx context.Context, tx *Tx) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT LOWER(name) FROM agents WHERE owner_id = ? AND left_at IS NOT NULL AND left_at > ?`,
		tx.userID, time.Now().Add(-nameCooldown).UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

// sweepIdleAgentsTx ends agents that hold no work and are idle (past idleGrace) or have not
// been heard from in claimStaleAfter. An agent exists only while it has work, so a session
// without ptm-link hooks (no session and no thread), which never reports the end of a turn,
// counts as idle: it ends idleGrace after its last ptm call once it holds nothing. The grace
// covers the moment between joining and claiming a task or creating a dispatch run.
// Rate-limited agents are kept until they are stale.
func sweepIdleAgentsTx(ctx context.Context, tx *Tx) error {
	live, err := liveAgentsTx(ctx, tx)
	if err != nil {
		return err
	}
	for _, a := range live {
		hookless := a.SessionKey == "" && a.Thread == "" && a.State != model.AgentRateLimited
		idle := (a.State == model.AgentIdle || a.State == model.AgentInterrupted || hookless) && olderThan(a.LastActiveAt, idleGrace)
		if !idle && !olderThan(a.LastActiveAt, claimStaleAfter) {
			continue
		}
		held, err := agentHoldsWorkTx(ctx, tx, a)
		if err != nil {
			return err
		}
		if !held {
			if err := leaveTx(ctx, tx, a.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// SweepIdleAgents ends the user's agents that have nothing left to do (see sweepIdleAgentsTx).
func (s *Store) SweepIdleAgents(ctx context.Context) error {
	return s.withTx(ctx, func(tx *Tx) error { return sweepIdleAgentsTx(ctx, tx) })
}

// ListAgents returns every live agent of the user that was active in the last day or still
// holds a task, with its tasks and files. project "" means all projects.
func (s *Store) ListAgents(ctx context.Context, project string) ([]model.Agent, error) {
	out := []model.Agent{}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		var err error
		out, err = listAgentsTx(ctx, tx, project)
		return err
	})
	return out, err
}

func listAgentsTx(ctx context.Context, tx *Tx, project string) ([]model.Agent, error) {
	live, err := liveAgentsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if project != "" {
		p, err := resolveProjectTx(ctx, tx, project)
		if err != nil {
			return nil, err
		}
		live = slices.DeleteFunc(live, func(a model.Agent) bool { return a.ProjectKey != p.Key })
	}
	if err := loadHoldingsTx(ctx, tx, live); err != nil {
		return nil, err
	}
	out := slices.DeleteFunc(live, func(a model.Agent) bool {
		return len(a.Tasks) == 0 && olderThan(a.LastActiveAt, agentHiddenAfter)
	})
	if out == nil {
		out = []model.Agent{}
	}
	return out, nil
}

// AllowWake decides whether a message from fromRole may wake an agent, and counts it. Only
// wakes by other agents count towards the runaway guard.
func (s *Store) AllowWake(ctx context.Context, name, fromRole string) (bool, error) {
	if fromRole == "user" {
		return true, nil
	}
	allowed := false
	err := s.withTx(ctx, func(tx *Tx) error {
		a, err := agentByNameTx(ctx, tx, name)
		if err != nil {
			return err
		}
		pid, err := projectIDTx(ctx, tx, a.ProjectKey)
		if err != nil {
			return err
		}
		paused, _, _, err := teamSettingsTx(ctx, tx, pid)
		if err != nil || paused || a.WakePaused || a.State == model.AgentInterrupted || RateLimitBlocksWake(a, time.Now().UTC()) {
			return err
		}
		if fromRole != "agent" {
			allowed = true
			return nil
		}
		hourAgo := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_wakes WHERE agent_id = ? AND at < ?`, a.ID, hourAgo); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_wakes WHERE agent_id = ?`, a.ID).Scan(&n); err != nil {
			return err
		}
		if n >= maxWakesPerHour {
			if _, err := tx.ExecContext(ctx, `UPDATE agents SET wake_paused = 1 WHERE id = ?`, a.ID); err != nil {
				return err
			}
			_, err := addMessageTx(ctx, tx, message{projectID: pid, kind: "log", role: "ptm",
				body: fmt.Sprintf("Paused waking %s: other agents woke it %d times in an hour. Resume it here if that was intended.", a.Name, n)})
			return err
		}
		allowed = true
		_, err = tx.ExecContext(ctx, `INSERT INTO agent_wakes(agent_id, at) VALUES (?, ?)`, a.ID, nowUTC())
		return err
	})
	return allowed && err == nil, err
}

// ResumeWaking lifts the runaway guard (and any active rate_limited state) from an agent.
func (s *Store) ResumeWaking(ctx context.Context, name string) error {
	return s.withTx(ctx, func(tx *Tx) error {
		a, err := agentByNameTx(ctx, tx, name)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_wakes WHERE agent_id = ?`, a.ID); err != nil {
			return err
		}
		state, statusNote, resumeAt := a.State, a.StatusNote, a.ResumeAt
		if state == model.AgentRateLimited {
			state, statusNote, resumeAt = model.AgentIdle, "", ""
		}
		_, err = tx.ExecContext(ctx, `UPDATE agents SET wake_paused = 0, state = ?, status_note = ?, resume_at = ? WHERE id = ?`,
			state, statusNote, resumeAt, a.ID)
		return err
	})
}

// BindAgentSession attaches an agent session (SessionKey "t3:<threadId>", say) to a live agent
// that was joined ahead of it by name, such as a dispatch run's pre-claimed agent. From then on
// the session's hooks join as that agent. If the session's first hook already joined it under a
// name of its own, that stray agent leaves, unless it holds a task.
func (s *Store) BindAgentSession(ctx context.Context, in model.BindSessionRequest) (model.Agent, error) {
	var out model.Agent
	key := strings.TrimSpace(in.SessionKey)
	if strings.TrimSpace(in.Agent) == "" || key == "" {
		return out, validationErr("agent and session_key are required")
	}
	err := s.withTx(ctx, func(tx *Tx) error {
		a, err := agentByNameTx(ctx, tx, in.Agent)
		if err != nil {
			return err
		}
		if a.SessionKey != "" && a.SessionKey != key {
			return model.NewAppError(model.ErrCodeConflict,
				fmt.Sprintf("agent %q already belongs to another session", a.Name), "Pre-claim a fresh agent for each launched session.")
		}
		var strayID int64
		var strayName string
		err = tx.QueryRowContext(ctx, `SELECT id, name FROM agents WHERE owner_id = ? AND session_key = ? AND left_at IS NULL AND id != ?`,
			tx.userID, key, a.ID).Scan(&strayID, &strayName)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			var held int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_claims WHERE agent_id = ?`, strayID).Scan(&held); err != nil {
				return err
			}
			if held > 0 {
				return model.NewAppError(model.ErrCodeConflict,
					fmt.Sprintf("session %s already works as agent %q, which holds a task", key, strayName), "")
			}
			if err := leaveTx(ctx, tx, strayID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agents SET session_key = ?, last_active_at = ?,
			provider = COALESCE(NULLIF(?, ''), provider), machine = COALESCE(NULLIF(?, ''), machine),
			worktree = COALESCE(NULLIF(?, ''), worktree), thread = COALESCE(NULLIF(?, ''), thread),
			thread_url = COALESCE(NULLIF(?, ''), thread_url) WHERE id = ?`,
			key, nowUTC(), strings.TrimSpace(in.Provider), strings.TrimSpace(in.Machine), strings.TrimSpace(in.Worktree),
			strings.TrimSpace(in.Thread), strings.TrimSpace(in.ThreadURL), a.ID); err != nil {
			return err
		}
		out, err = agentByNameTx(ctx, tx, a.Name)
		return err
	})
	return out, err
}

// AgentDispatch returns the active dispatch run pre-claimed for agent, or nil.
func (s *Store) AgentDispatch(ctx context.Context, agent string) (*model.AgentDispatch, error) {
	if strings.TrimSpace(agent) == "" {
		return nil, nil
	}
	runs, err := s.ListDispatchRuns(ctx, DispatchRunFilter{AgentName: agent, ActiveOnly: true, Limit: 1})
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	r := runs[0]
	return &model.AgentDispatch{RunID: r.ID, TaskKey: r.TaskKey, TaskBranch: r.TaskBranch, ParentBranch: r.ParentBranch}, nil
}
