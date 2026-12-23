package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"ptm/internal/model"
)

const (
	// claimStaleAfter is how long an agent can be inactive before others may take its tasks.
	claimStaleAfter = 2 * time.Hour
	// mergeTurnExpiry is how long an inactive agent keeps the merge turn.
	mergeTurnExpiry = 15 * time.Minute
	// agentHiddenAfter hides inactive agents that hold nothing; agentGoneAfter frees their name.
	agentHiddenAfter = 24 * time.Hour
	agentGoneAfter   = 7 * 24 * time.Hour
	// idleGrace is how long an idle agent that holds no work may stay before the sweep ends it
	// (its own idle report ends it at once); it covers a join racing its first claim.
	idleGrace = 2 * time.Minute
	// nameCooldown keeps a new agent from taking a name that a session left so recently that it
	// may still be using it.
	nameCooldown     = time.Hour
	messageRetention = 30 * 24 * time.Hour
	// maxWakesPerHour is the runaway guard on agents waking one agent.
	maxWakesPerHour = 60
	maxMessageRunes = 4000
	defaultBranch   = "main"
)

var agentNames = strings.Fields(`blue green red amber violet teal coral indigo olive silver
	copper jade ruby cobalt ivory plum sage bronze pearl onyx cedar maple willow aspen
	falcon heron otter lynx badger raven comet ember river canyon harbor meadow`)

type agentCtxKey struct{}

// WithAgent names the agent a context acts as, for claims, authorship and discovered_from.
func WithAgent(ctx context.Context, name string) context.Context {
	if name = strings.TrimSpace(name); name == "" {
		return ctx
	}
	return context.WithValue(ctx, agentCtxKey{}, name)
}

// AgentFrom returns the agent name set by WithAgent, or "".
func AgentFrom(ctx context.Context) string {
	name, _ := ctx.Value(agentCtxKey{}).(string)
	return name
}

type takeOverCtxKey struct{}

// WithTakeOver lets StartTask take a task another agent holds.
func WithTakeOver(ctx context.Context) context.Context {
	return context.WithValue(ctx, takeOverCtxKey{}, true)
}

func olderThan(ts string, d time.Duration) bool {
	t, err := time.Parse(time.RFC3339Nano, ts)
	return err != nil || time.Since(t) > d
}

func ago(ts string) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return "at an unknown time"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	default:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
}

// FormatAgo formats an RFC3339Nano timestamp as a human-readable relative age.
func FormatAgo(ts string) string { return ago(ts) }

func formatUntilAt(ts string, now time.Time) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ""
	}
	d := t.Sub(now)
	switch {
	case d <= 0:
		return "now"
	case d < time.Minute:
		return "in <1m"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	default:
		h := int(d / time.Hour)
		m := int((d % time.Hour) / time.Minute)
		if m == 0 {
			return fmt.Sprintf("in %dh", h)
		}
		return fmt.Sprintf("in %dh %dm", h, m)
	}
}

// FormatUntil formats an RFC3339Nano future timestamp as a human-readable countdown.
func FormatUntil(ts string) string { return formatUntilAt(ts, time.Now()) }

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

// statusSecretPatterns match credentials (API keys, GitHub, Slack and AWS key ids, bearer
// tokens). Kept in step with runner.secretPatterns and
// link.hookSecretPatterns. sk- also covers OpenRouter's sk-or- keys.
var statusSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`ptm_(?:w_)?[0-9a-fA-F]{16,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{10,}`),
	regexp.MustCompile(`AIza[0-9A-Za-z_-]{16,}`),
	regexp.MustCompile(`gsk_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`nvapi-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`),
	regexp.MustCompile(`xox[abeprs]-[0-9A-Za-z-]{10,}`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{8,}`),
}

// containsSecret reports whether s holds something that looks like a credential.
func containsSecret(s string) bool {
	for _, pat := range statusSecretPatterns {
		if pat.MatchString(s) {
			return true
		}
	}
	return apiKeyAssignment.MatchString(s)
}

// apiKeyAssignment matches NAME_API_KEY=value style assignments and JSON keys such as
// "api_key": "...", so a key pasted into profile options is caught even without a known prefix.
var apiKeyAssignment = regexp.MustCompile(`(?i)(api[_-]?key|secret|token|password|authorization)"?\s*[=:]\s*"?[^"\s,}]{8,}`)

func cleanStatusNote(s string) string {
	s = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	for _, pat := range statusSecretPatterns {
		s = pat.ReplaceAllString(s, "[redacted]")
	}
	if r := []rune(s); len(r) > 240 {
		s = string(r[:240])
	}
	return s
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

func projectIDTx(ctx context.Context, tx *Tx, key string) (int64, error) {
	p, err := resolveProjectTx(ctx, tx, key)
	return p.ID, err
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
			return out, model.NewAppError(model.ErrCodeNotFound, "no ptm project for this repository", "")
		}
	}
	err := s.withTx(ctx, func(tx *Tx) error {
		p, err := resolveWritableProjectTx(ctx, tx, in.Project)
		if err != nil {
			return err
		}
		now := nowUTC()
		name := strings.ToLower(strings.TrimSpace(in.Name))
		for _, c := range name {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') || len(name) > 24 {
				return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid agent name %q", in.Name), "Use up to 24 letters, digits or dashes, or leave it out to get one.")
			}
		}
		if name == "user" || name == "ptm" || name == "unnamed" || name == "all" || name == "everyone" {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("agent name %q is reserved", name), "")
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
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid agent state %q", ev.State), "")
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
			if r := []rune(w); len(r) > 300 {
				w = string(r[:300])
			}
			wakeErr, wakeErrAt = w, now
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
			// Usage read from the agent's records replaces the hook payload's token counts.
			if delta != nil {
				sum.DurationMs = delta.DurationMs
			}
			delta = sum
			if mod == "" {
				mod = sum.Model
			}
		}
		if err := applyAgentTelemetryDeltaTx(ctx, tx, out, mod, delta, now); err != nil {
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
		return false, model.NewAppError(model.ErrCodeValidation, "event id too long", "")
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
		OR EXISTS (SELECT 1 FROM dispatch_runs WHERE owner_id = ?2 AND LOWER(agent_name) = LOWER(?3)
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

// TeamStatus returns who is working in a project, the merge queue and the team settings.
func (s *Store) TeamStatus(ctx context.Context, project string) (model.TeamStatus, error) {
	out := model.TeamStatus{Merge: []model.MergeTurn{}}
	err := s.withReadTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, project)
		if err != nil {
			return err
		}
		out.ProjectKey = p.Key
		if out.Agents, err = listAgentsTx(ctx, tx, p.Key); err != nil {
			return err
		}
		if out.Unnamed, err = unnamedInProgressLeavesTx(ctx, tx, p.ID); err != nil {
			return err
		}
		if out.Finished, err = finishedAgentsTx(ctx, tx, p.ID); err != nil {
			return err
		}
		if out.WakePaused, out.GitFlow, out.MergeStrategy, err = teamSettingsTx(ctx, tx, p.ID); err != nil {
			return err
		}
		if out.PendingLandings, err = pendingLandingsTx(ctx, tx, p.ID); err != nil {
			return err
		}
		turns, err := mergeTurnsTx(ctx, tx, p.ID)
		for _, t := range turns {
			out.Merge = append(out.Merge, t.MergeTurn)
		}
		return err
	})
	return out, err
}

func teamSettingsTx(ctx context.Context, tx *Tx, projectID int64) (wakePaused, gitFlow bool, mergeStrategy string, err error) {
	gitFlow = true
	mergeStrategy = model.MergeDirect
	err = tx.QueryRowContext(ctx, `SELECT wake_paused, git_flow, merge_strategy FROM team_settings WHERE project_id = ?`, projectID).Scan(&wakePaused, &gitFlow, &mergeStrategy)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

// MergeStrategy returns the project's merge strategy (model.MergeDirect or model.MergePR).
func (s *Store) MergeStrategy(ctx context.Context, project string) (string, error) {
	strategy := model.MergeDirect
	err := s.withReadTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, project)
		if err != nil {
			return err
		}
		_, _, strategy, err = teamSettingsTx(ctx, tx, p.ID)
		return err
	})
	return strategy, err
}

// SetTeamSettings changes a project's team settings; nil leaves one as it is. Each value
// that actually changes is logged as team_settings_changed with its old and new value.
func (s *Store) SetTeamSettings(ctx context.Context, project string, wakePaused, gitFlow *bool, mergeStrategy *string, actorRole model.OwnerRole, actorName string) error {
	var newStrategy string
	if mergeStrategy != nil {
		v, ok := model.NormalizeMergeStrategy(*mergeStrategy)
		if !ok {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid merge_strategy %q", *mergeStrategy),
				"Use direct (push the merge to the parent branch) or pr (open a pull request).")
		}
		newStrategy = v
	}
	return s.withTx(ctx, func(tx *Tx) error {
		p, err := resolveWritableProjectTx(ctx, tx, project)
		if err != nil {
			return err
		}
		w, g, m, err := teamSettingsTx(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		changes := map[string]any{}
		var strategyChange []string
		if mergeStrategy != nil && newStrategy != m {
			changes["merge_strategy"] = map[string]string{"from": m, "to": newStrategy}
			strategyChange = []string{m, newStrategy}
			m = newStrategy
		}
		if wakePaused != nil && *wakePaused != w {
			changes["wake_paused"] = map[string]bool{"from": w, "to": *wakePaused}
			w = *wakePaused
		}
		if gitFlow != nil && *gitFlow != g {
			changes["git_flow"] = map[string]bool{"from": g, "to": *gitFlow}
			g = *gitFlow
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO team_settings(project_id, wake_paused, git_flow, merge_strategy) VALUES (?, ?, ?, ?)
			ON CONFLICT(project_id) DO UPDATE SET wake_paused = excluded.wake_paused, git_flow = excluded.git_flow,
			merge_strategy = excluded.merge_strategy`, p.ID, w, g, m); err != nil {
			return err
		}
		if len(changes) == 0 {
			return nil
		}
		role, name := normalizeActor(actorRole, actorName)
		if err := logActivityTx(ctx, tx, p.ID, nil, role, name, "team_settings_changed", changes); err != nil {
			return err
		}
		var lines []string
		for _, k := range []string{"git_flow", "wake_paused"} {
			if c, ok := changes[k].(map[string]bool); ok {
				lines = append(lines, fmt.Sprintf("- %s: %t → %t", k, c["from"], c["to"]))
			}
		}
		if strategyChange != nil {
			lines = append(lines, fmt.Sprintf("- merge_strategy: %s → %s", strategyChange[0], strategyChange[1]))
		}
		return s.flagAgentChangeTx(ctx, tx, p.Key, role, name, "team settings", "Changed team settings:\n"+strings.Join(lines, "\n"))
	})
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
				return model.NewAppError(model.ErrCodeNotFound, t.Key+" is not claimed", "")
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

type (
	systemCtxKey       struct{}
	byUserCtxKey       struct{}
	orchestratorCtxKey struct{}
)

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
				return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%q is not a repository-relative file or directory", f), "")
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

// message is a team message about to be stored.
type message struct {
	projectID  int64
	kind, role string
	fromID     int64
	from       string
	toID       int64
	to         string
	task, body string
	needsReply bool
	answer     bool
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func addMessageTx(ctx context.Context, tx *Tx, m message) (int64, error) {
	cutoff := time.Now().UTC().Add(-messageRetention).Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `DELETE FROM team_messages WHERE project_id = ? AND created_at < ?`, m.projectID, cutoff); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO team_messages(project_id, kind, from_role, from_agent_id, from_name, to_agent_id, to_name,
		task_key, body, needs_reply, answer, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.projectID, m.kind, m.role, nullID(m.fromID), m.from, nullID(m.toID), m.to, m.task, m.body, m.needsReply, m.answer, nowUTC())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// PostEvent broadcasts a ptm event (not a user or agent message) to everyone on project's
// team, such as an integration branch landing (PTM-533). It wakes nobody.
func (s *Store) PostEvent(ctx context.Context, project, task, body string) error {
	return s.withTx(ctx, func(tx *Tx) error {
		pid, err := projectIDTx(ctx, tx, project)
		if err != nil {
			return err
		}
		if r := []rune(strings.TrimSpace(body)); len(r) > maxMessageRunes {
			body = string(r[:maxMessageRunes])
		}
		_, err = addMessageTx(ctx, tx, message{projectID: pid, kind: "event", role: "ptm", from: "ptm", task: task, body: strings.TrimSpace(body)})
		return err
	})
}

// SendInput is a chat message. From is the sending agent, or "" for the user.
type SendInput struct {
	Project    string
	From       string
	To         string // empty: everyone in the project
	Task       string
	Body       string
	NeedsReply bool
}

// dormantRecipientTx handles a message to a name that is not on the team. An agent that
// finished its work (went dormant) can be reached by the user only: it comes back, idle, so
// ptm-link wakes it with the message. Agents are told it finished instead of "no such agent".
func dormantRecipientTx(ctx context.Context, tx *Tx, to string, fromUser bool, b model.Agent, err error) (model.Agent, error) {
	var app *model.AppError
	if err == nil || !errors.As(err, &app) || app.Code != model.ErrCodeNotFound {
		return b, err
	}
	if fromUser {
		r, rerr := reviveAgentTx(ctx, tx, model.AgentIdle, `LOWER(a.name) = LOWER(?)`, to)
		if rerr != nil || r.ID != 0 {
			return r, rerr
		}
		return b, err
	}
	var left bool
	if qerr := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM agents WHERE owner_id = ? AND LOWER(name) = LOWER(?)
		AND left_at IS NOT NULL AND left_at > ?)`, tx.userID, to, time.Now().Add(-agentGoneAfter).UTC().Format(time.RFC3339Nano)).Scan(&left); qerr != nil {
		return b, qerr
	}
	if left {
		return b, model.NewAppError(model.ErrCodeNotFound, fmt.Sprintf("agent %q finished its work and left the team", to),
			"Agents cannot reach a finished session; only the user can. Read its tasks' resolutions for what it did, or ask the user.")
	}
	return b, err
}

// SendTeamMessage posts a chat message.
func (s *Store) SendTeamMessage(ctx context.Context, in SendInput) (model.TeamMessage, error) {
	var out model.TeamMessage
	err := s.withTx(ctx, func(tx *Tx) error {
		body := strings.TrimSpace(in.Body)
		if body == "" {
			return model.NewAppError(model.ErrCodeValidation, "message is required", "")
		}
		if len([]rune(body)) > maxMessageRunes {
			return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("message is longer than %d characters", maxMessageRunes), "Say what the other agent needs to act on; put detail in the task.")
		}
		m := message{kind: "message", role: "user", from: "user", body: body, needsReply: in.NeedsReply}
		project := in.Project
		if in.From != "" {
			a, err := agentByNameTx(ctx, tx, in.From)
			if err != nil {
				return err
			}
			m.role, m.from, m.fromID, project = "agent", a.Name, a.ID, a.ProjectKey
		}
		if to := strings.TrimSpace(in.To); to != "" && !strings.EqualFold(to, "everyone") && !strings.EqualFold(to, "all") {
			b, err := agentByNameTx(ctx, tx, to)
			if b, err = dormantRecipientTx(ctx, tx, to, in.From == "", b, err); err != nil {
				return err
			}
			if b.ID == m.fromID {
				return model.NewAppError(model.ErrCodeValidation, "that is you", "")
			}
			m.to, m.toID = b.Name, b.ID
			if project == "" {
				project = b.ProjectKey
			}
			// The first message back after a question is its answer, and wakes the one who asked.
			if m.fromID != 0 {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM team_messages q WHERE q.from_agent_id = ?1 AND q.to_agent_id = ?2
					AND q.needs_reply = 1 AND NOT EXISTS (SELECT 1 FROM team_messages r WHERE r.from_agent_id = ?2 AND r.to_agent_id = ?1 AND r.id > q.id))`,
					b.ID, m.fromID).Scan(&m.answer); err != nil {
					return err
				}
			}
		} else if in.NeedsReply {
			return model.NewAppError(model.ErrCodeValidation, "needs_reply only applies to one agent", "Name the agent in to.")
		}
		p, err := resolveWritableProjectTx(ctx, tx, project)
		if err != nil {
			return err
		}
		m.projectID = p.ID
		if in.Task != "" {
			t, err := resolveTaskTx(ctx, tx, p.Key, in.Task)
			if err != nil {
				return err
			}
			m.task = t.Key
		}
		id, err := addMessageTx(ctx, tx, m)
		if err != nil {
			return err
		}
		msgs, err := messagesTx(ctx, tx, `m.id = ?`, "", 1, id)
		if err == nil {
			out = msgs[0]
		}
		return err
	})
	return out, err
}

func messagesTx(ctx context.Context, tx *Tx, where, order string, limit int, args ...any) ([]model.TeamMessage, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.id, p.key, m.kind, m.from_role, m.from_name, m.to_name, m.task_key, m.body, m.needs_reply, m.answer, m.created_at
		FROM team_messages m JOIN projects p ON p.id = m.project_id WHERE p.owner_id = ? AND `+where+` ORDER BY m.id `+order+` LIMIT ?`,
		append(append([]any{tx.userID}, args...), limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.TeamMessage{}
	for rows.Next() {
		var m model.TeamMessage
		if err := rows.Scan(&m.ID, &m.ProjectKey, &m.Kind, &m.FromRole, &m.From, &m.To, &m.TaskKey, &m.Body, &m.NeedsReply, &m.Answer, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// TeamMessages returns a project's newest messages, oldest first. before 0 means the latest.
func (s *Store) TeamMessages(ctx context.Context, project string, before int64, limit int) ([]model.TeamMessage, error) {
	var out []model.TeamMessage
	err := s.withReadTx(ctx, func(tx *Tx) error {
		p, err := resolveProjectTx(ctx, tx, project)
		if err != nil {
			return err
		}
		if before <= 0 {
			before = 1 << 62
		}
		out, err = messagesTx(ctx, tx, `m.project_id = ? AND m.id < ?`, "DESC", limit, p.ID, before)
		slices.Reverse(out)
		return err
	})
	return out, err
}

func unreadTx(ctx context.Context, tx *Tx, a model.Agent, after int64, limit int) ([]model.TeamMessage, error) {
	return messagesTx(ctx, tx, `m.id > ? AND m.kind != 'log' AND COALESCE(m.from_agent_id, 0) != ?
		AND (m.to_agent_id = ? OR (m.to_agent_id IS NULL AND m.to_name = '' AND p.key = ?))`, "", limit, max(after, a.ReadPos), a.ID, a.ID, a.ProjectKey)
}

// PingAgent sends the agent a message from ptm, so it can see how messages reach it.
func (s *Store) PingAgent(ctx context.Context, name string) (model.TeamMessage, error) {
	var out model.TeamMessage
	err := s.withTx(ctx, func(tx *Tx) error {
		a, err := agentByNameTx(ctx, tx, name)
		if err != nil {
			return err
		}
		p, err := resolveWritableProjectTx(ctx, tx, a.ProjectKey)
		if err != nil {
			return err
		}
		body := PingBody
		id, err := addMessageTx(ctx, tx, message{projectID: p.ID, kind: "event", role: "ptm", toID: a.ID, to: a.Name, body: body})
		if err != nil {
			return err
		}
		msgs, err := messagesTx(ctx, tx, `m.id = ?`, "", 1, id)
		if err == nil {
			out = msgs[0]
		}
		return err
	})
	return out, err
}

// UnreadMessages returns messages the agent has not read, after id after, oldest first.
func (s *Store) UnreadMessages(ctx context.Context, name string, after int64, limit int) ([]model.TeamMessage, error) {
	var out []model.TeamMessage
	err := s.withReadTx(ctx, func(tx *Tx) error {
		a, err := agentByNameTx(ctx, tx, name)
		if err != nil {
			return err
		}
		out, err = unreadTx(ctx, tx, a, after, limit)
		return err
	})
	return out, err
}

// AgentUnread pairs a live agent with its unread messages for one team stream step.
type AgentUnread struct {
	AgentID   int64
	AgentName string
	Messages  []model.TeamMessage
}

// TeamStreamSnapshot reads the team_messages head, every live agent, and unread messages
// (after sent[agentID]) for agents on machine in one read transaction. Reading them together
// avoids a race where an agent leaves between ListAgents and UnreadMessages and aborts the
// stream (PTM-432).
func (s *Store) TeamStreamSnapshot(ctx context.Context, machine string, sent map[int64]int64, batch int) (head int64, agents []model.Agent, unread []AgentUnread, err error) {
	if batch <= 0 {
		batch = 100
	}
	err = s.withReadTx(ctx, func(tx *Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM team_messages`).Scan(&head); err != nil {
			return err
		}
		agents, err = listAgentsTx(ctx, tx, "")
		if err != nil {
			return err
		}
		if machine == "" {
			return nil
		}
		for _, ag := range agents {
			if ag.Machine != machine {
				continue
			}
			after := sent[ag.ID]
			var all []model.TeamMessage
			for {
				msgs, err := unreadTx(ctx, tx, ag, after, batch)
				if err != nil {
					return err
				}
				if len(msgs) == 0 {
					break
				}
				all = append(all, msgs...)
				after = msgs[len(msgs)-1].ID
				if len(msgs) < batch {
					break
				}
			}
			if len(all) > 0 {
				unread = append(unread, AgentUnread{AgentID: ag.ID, AgentName: ag.Name, Messages: all})
			}
		}
		return nil
	})
	return head, agents, unread, err
}

// PingBody is the text of ptm_team ping's test message.
const PingBody = "Ping: this is the test message you asked for with ptm_team ping. Nothing to do."

// PingHold is how long a ping's test message stays out of ptm replies, so that only ptm-link's
// push delivery can bring it in that time (feedback #19: a parallel ptm call picked it up and
// the ping proved nothing).
const PingHold = 60 * time.Second

// IsFreshPing reports whether m is a ping test message younger than PingHold.
func IsFreshPing(m model.TeamMessage, now time.Time) bool {
	if m.FromRole != "ptm" || m.Body != PingBody {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, m.CreatedAt)
	return err == nil && now.Sub(at) < PingHold
}

// TakeUnread returns the agent's unread messages and marks them read. It stops before a fresh
// ping test message (IsFreshPing), which stays unread for push delivery.
func (s *Store) TakeUnread(ctx context.Context, name string, limit int) ([]model.TeamMessage, error) {
	out, err := s.takeableUnread(ctx, name, limit)
	if err != nil || len(out) == 0 {
		return nil, err // most calls: nothing to deliver, so no write lock
	}
	// Read again under the write lock: another call may have taken them in between (PTM-850).
	err = s.RunInTx(ctx, func(ctx context.Context) error {
		var err error
		if out, err = s.takeableUnread(ctx, name, limit); err != nil || len(out) == 0 {
			return err
		}
		_, err = s.ReportAgent(ctx, model.TeamEvent{Agent: name, ReadTo: out[len(out)-1].ID})
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// takeableUnread returns the agent's unread messages before the first fresh ping.
func (s *Store) takeableUnread(ctx context.Context, name string, limit int) ([]model.TeamMessage, error) {
	out, err := s.UnreadMessages(ctx, name, 0, limit)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if i := slices.IndexFunc(out, func(m model.TeamMessage) bool { return IsFreshPing(m, now) }); i >= 0 {
		out = out[:i]
	}
	return out, nil
}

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
			if r := []rune(body); len(r) > maxMessageRunes {
				body = string(r[:maxMessageRunes])
			}
			if _, err := addMessageTx(ctx, tx, message{projectID: pid, kind: "event", role: "ptm", fromID: a.ID, task: in.Task, body: body}); err != nil {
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

// TeamHead returns a number that changes when any team message is added. It is cheap enough
// to check several times a second.
func (s *Store) TeamHead(ctx context.Context) (int64, error) {
	var head int64
	err := s.withReadTx(ctx, func(tx *Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM team_messages`).Scan(&head)
	})
	return head, err
}

// BindAgentSession attaches an agent session (SessionKey "t3:<threadId>", say) to a live agent
// that was joined ahead of it by name, such as a dispatch run's pre-claimed agent. From then on
// the session's hooks join as that agent. If the session's first hook already joined it under a
// name of its own, that stray agent leaves, unless it holds a task.
func (s *Store) BindAgentSession(ctx context.Context, in model.BindSessionRequest) (model.Agent, error) {
	var out model.Agent
	key := strings.TrimSpace(in.SessionKey)
	if strings.TrimSpace(in.Agent) == "" || key == "" {
		return out, model.NewAppError(model.ErrCodeValidation, "agent and session_key are required", "")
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
