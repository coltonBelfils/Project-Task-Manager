package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ptm/internal/model"
)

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
		_, err = addMessageTx(ctx, tx, message{projectID: pid, kind: "event", role: "ptm", from: "ptm", task: task, body: clipRunes(strings.TrimSpace(body), maxMessageRunes)})
		return err
	})
}

// NotifyAgent delivers a ptm system message directly to one live team agent (for example when
// a dispatched run it spawned finishes or fails). When wake is true, answer is set so ptm-link
// wakes an idle agent without requesting a reply back to ptm. Returns (false, nil) if the
// agent has already left the team.
func (s *Store) NotifyAgent(ctx context.Context, project, toAgent, taskKey, body string, wake bool) (bool, error) {
	if strings.TrimSpace(toAgent) == "" || strings.TrimSpace(body) == "" {
		return false, nil
	}
	var sent bool
	err := s.withTx(ctx, func(tx *Tx) error {
		pid, err := projectIDTx(ctx, tx, project)
		if err != nil {
			return err
		}
		b, err := agentByNameTx(ctx, tx, toAgent)
		var appErr *model.AppError
		if errors.As(err, &appErr) && appErr.Code == model.ErrCodeNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = addMessageTx(ctx, tx, message{
			projectID: pid,
			kind:      "message",
			role:      "ptm",
			from:      "ptm",
			toID:      b.ID,
			to:        b.Name,
			task:      strings.TrimSpace(taskKey),
			body:      clipRunes(strings.TrimSpace(body), maxMessageRunes),
			answer:    wake,
		})
		if err != nil {
			return err
		}
		sent = true
		return nil
	})
	return sent, err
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
			return validationErr("message is required")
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
				return validationErr("that is you")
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

// TeamHead returns a number that changes when any team message is added. It is cheap enough
// to check several times a second.
func (s *Store) TeamHead(ctx context.Context) (int64, error) {
	var head int64
	err := s.withReadTx(ctx, func(tx *Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM team_messages`).Scan(&head)
	})
	return head, err
}
