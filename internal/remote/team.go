package remote

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

// The team stream and the calls ptm-link makes. See docs/superpowers/specs/2026-12-09-agent-team-design.md.

const (
	teamTick      = 400 * time.Millisecond // new messages
	teamAgents    = 2 * time.Second        // changes to agents, claims and files
	teamPing      = 15 * time.Second       // keep-alive, and check the token again
	teamSweep     = 30 * time.Second       // expired merge turns
	teamWriteTime = 20 * time.Second
	teamBatch     = 100
)

// teamCall handles one JSON call as the authenticated user.
func teamCall[In any](a *App, f func(ctx context.Context, st *store.Store, in In) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in In
		err := decodeBody(w, r, &in)
		var out any
		if err == nil {
			out, err = f(r.Context(), store.ForUser(a.conn, principal(r.Context()).ID), in)
		}
		if err != nil {
			a.writeErr(w, err)
			return
		}
		writeData(w, http.StatusOK, out)
	}
}

func teamJoin(ctx context.Context, st *store.Store, in model.JoinRequest) (any, error) {
	return st.JoinTeam(ctx, in)
}

func teamEvent(ctx context.Context, st *store.Store, in model.TeamEvent) (any, error) {
	return st.ReportAgent(ctx, in)
}

func teamWake(ctx context.Context, st *store.Store, in model.WakeRequest) (any, error) {
	ok, err := st.AllowWake(ctx, in.Agent, in.FromRole)
	return model.WakeReply{Allowed: ok}, err
}

// stoppingKey carries a channel that is closed when the server starts to shut down.
type stoppingKey struct{}

// serveTeamStream pushes the user's agents, and the messages for those on one machine, as
// newline-delimited JSON (model.StreamLine). It registers with guard(true), so it does not
// hold the database lock while it waits.
func (a *App) serveTeamStream(w http.ResponseWriter, r *http.Request) {
	machine := r.URL.Query().Get("machine")
	if machine == "" {
		writeError(w, model.NewAppError(model.ErrCodeValidation, "machine is required", ""))
		return
	}
	ctx := r.Context()
	// Agents calling from these addresses need no word about installing ptm-link.
	addrs := append([]string{clientAddr(r)}, r.URL.Query()["addr"]...)
	a.mu.RLock()
	err := store.ForUser(a.conn, principal(ctx).ID).LinkSeen(ctx, addrs)
	a.mu.RUnlock()
	if err != nil {
		a.writeErr(w, err)
		return
	}
	stopping, _ := ctx.Value(stoppingKey{}).(<-chan struct{})
	rc := http.NewResponseController(w)
	enc := json.NewEncoder(w)
	send := func(line model.StreamLine) error {
		// Replaces the server's write timeout. Not every ResponseWriter has deadlines.
		_ = rc.SetWriteDeadline(time.Now().Add(teamWriteTime))
		if err := enc.Encode(line); err != nil {
			return err
		}
		return rc.Flush()
	}

	s := &teamStream{app: a, req: r, user: principal(ctx).ID, machine: machine, send: send, sent: map[int64]int64{}, head: -1}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	tick := time.NewTicker(teamTick)
	defer tick.Stop()
	for {
		if err := s.step(ctx); err != nil {
			if ctx.Err() == nil {
				a.logf("team stream for %s ended: %v", machine, err)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-stopping:
			return
		case <-tick.C:
		}
	}
}

type teamStream struct {
	app     *App
	req     *http.Request
	user    int64
	machine string
	send    func(model.StreamLine) error

	conn                  *sql.DB
	head                  int64
	last                  []model.Agent
	started               bool
	sent                  map[int64]int64 // agent ID -> newest message sent on this connection
	agentsAt, pingAt, swp time.Time
}

// step reads what changed under the lock, then sends it without the lock.
func (s *teamStream) step(ctx context.Context) error {
	lines, err := s.collect(ctx)
	if err != nil {
		return err
	}
	for _, l := range lines {
		if err := s.send(l); err != nil {
			return err
		}
	}
	return nil
}

func (s *teamStream) collect(ctx context.Context) ([]model.StreamLine, error) {
	a := s.app
	a.mu.RLock()
	defer a.mu.RUnlock()
	if s.conn == nil {
		s.conn = a.conn
	}
	if a.conn == nil || a.conn != s.conn {
		return nil, fmt.Errorf("the database was replaced")
	}
	now := time.Now()
	var lines []model.StreamLine
	if now.Sub(s.pingAt) >= teamPing {
		if u, err := a.authenticate(s.req); err != nil {
			return nil, err
		} else if u.ID != s.user {
			return nil, fmt.Errorf("the token changed hands")
		}
		s.pingAt = now
		lines = append(lines, model.StreamLine{Type: "ping"})
	}
	st := store.ForUser(a.conn, s.user)
	if now.Sub(s.swp) >= teamSweep {
		s.swp = now
		if err := st.SweepMergeTurns(ctx); err != nil {
			return nil, err
		}
	}
	head, err := st.TeamHead(ctx)
	if err != nil {
		return nil, err
	}
	if head == s.head && now.Sub(s.agentsAt) < teamAgents {
		return lines, nil
	}
	s.head, s.agentsAt = head, now

	agents, err := st.ListAgents(ctx, "")
	if err != nil {
		return nil, err
	}
	for i := range agents {
		agents[i].LastActiveAt = "" // changes with every step of every agent
	}
	if !s.started || !reflect.DeepEqual(agents, s.last) {
		s.started, s.last = true, agents
		lines = append(lines, model.StreamLine{Type: "agents", Agents: agents})
	}
	for _, ag := range agents {
		if ag.Machine != s.machine {
			continue
		}
		for {
			msgs, err := st.UnreadMessages(ctx, ag.Name, s.sent[ag.ID], teamBatch)
			if err != nil {
				return nil, err
			}
			for _, m := range msgs {
				lines = append(lines, model.StreamLine{Type: "message", Agent: ag.Name, Message: &m})
				s.sent[ag.ID] = m.ID
			}
			if len(msgs) < teamBatch {
				break
			}
		}
	}
	return lines, nil
}
