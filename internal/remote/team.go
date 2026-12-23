package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"ptm/internal/httpcore"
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
		err := decodeLinkBody(w, r, &in)
		var out any
		if err == nil {
			out, err = f(r.Context(), store.ForUser(a.conn, principal(r.Context()).ID), in)
		}
		if err != nil {
			a.writeErr(w, err)
			return
		}
		httpcore.WriteData(w, http.StatusOK, out)
	}
}

func teamJoin(ctx context.Context, st *store.Store, in model.JoinRequest) (any, error) {
	a, err := st.JoinTeam(ctx, in)
	if err != nil {
		return nil, err
	}
	// A dispatched session joins as its pre-claimed agent; tell ptm-link what it was given.
	if d, err := st.AgentDispatch(ctx, a.Name); err == nil {
		a.Dispatch = d
	}
	return a, nil
}

// addDispatch says which run each of machine's agents works for, as teamJoin does: a session
// that ptm-link learns from the agent list never joins (PTM-525).
func addDispatch(ctx context.Context, st *store.Store, machine string, agents []model.Agent) error {
	if machine == "" || !slices.ContainsFunc(agents, func(a model.Agent) bool { return a.Machine == machine }) {
		return nil
	}
	runs, err := st.ListDispatchRuns(ctx, store.DispatchRunFilter{Machine: machine, ActiveOnly: true, Limit: 1000})
	if err != nil {
		return err
	}
	for i := range agents {
		if agents[i].Machine != machine {
			continue
		}
		if j := slices.IndexFunc(runs, func(r model.DispatchRun) bool { return strings.EqualFold(r.AgentName, agents[i].Name) }); j >= 0 {
			r := runs[j]
			agents[i].Dispatch = &model.AgentDispatch{RunID: r.ID, TaskKey: r.TaskKey, TaskBranch: r.TaskBranch, ParentBranch: r.ParentBranch}
		}
	}
	return nil
}

// teamEvent records what ptm-link reports about an agent, and passes a dispatched session's
// rate limit or turn end to the orchestrator.
func (a *App) teamEvent(ctx context.Context, st *store.Store, in model.TeamEvent) (any, error) {
	ag, err := st.ReportAgent(ctx, in)
	if err != nil {
		return nil, err
	}
	in.Agent = ag.Name
	a.agentEvent(ctx, principal(ctx).ID, st, in)
	return ag, nil
}

// teamVerifySpec hands ptm-link a task's verify_cmds, file_refs and file_scope_policy.
func teamVerifySpec(ctx context.Context, st *store.Store, in model.VerifyRequest) (any, error) {
	d, err := st.GetTask(ctx, "", strings.TrimSpace(in.Task))
	if err != nil {
		return nil, err
	}
	t := d.Task
	if len(d.Children) > 0 {
		// A parent task's branch is verified when it lands (PTM-533): with its own checks
		// and every descendant's, and no diff-scope check, since it carries all their work.
		desc, err := st.DescendantTasks(ctx, "", t.Key)
		if err != nil {
			return nil, err
		}
		return model.VerifySpec{Key: t.Key, Title: t.Title, Status: t.Status, VerifyCmds: model.CompositeVerifyCmds(t, desc),
			FileScopePolicy: model.FileScopeOff}, nil
	}
	return model.VerifySpec{Key: t.Key, Title: t.Title, Status: t.Status, VerifyCmds: t.VerifyCmds,
		FileRefs: t.FileRefs, FileScopePolicy: t.FileScopePolicy}, nil
}

// teamVerifyReport records a ptm-link verification run in the task's telemetry.
func teamVerifyReport(ctx context.Context, st *store.Store, in model.VerifyReport) (any, error) {
	if in.Recheck {
		return st.RecordVerifyRecheck(ctx, "", strings.TrimSpace(in.Task), in.Passed)
	}
	return st.RecordVerifyRun(ctx, "", strings.TrimSpace(in.Task), in.Passed)
}

func teamMergeStart(ctx context.Context, st *store.Store, in model.MergeStartRequest) (any, error) {
	agent := strings.TrimSpace(in.Agent)
	if agent == "" {
		return nil, model.NewAppError(model.ErrCodeValidation, "agent is required", "")
	}
	branch := strings.TrimSpace(in.Branch)
	if branch == "" {
		branch = "main"
	}
	ahead, expired, err := st.MergeStart(ctx, agent, branch)
	if err != nil {
		return nil, err
	}
	return model.MergeStartReply{
		YourTurn: len(ahead) == 0,
		Branch:   branch,
		Ahead:    ahead,
		Expired:  expired,
	}, nil
}

func teamMergeDone(ctx context.Context, st *store.Store, in model.MergeDoneRequest) (any, error) {
	agent := strings.TrimSpace(in.Agent)
	if agent == "" {
		return nil, model.NewAppError(model.ErrCodeValidation, "agent is required", "")
	}
	commit := strings.TrimSpace(in.Commit)
	if (commit == "") != in.GaveUp {
		return nil, model.NewAppError(model.ErrCodeValidation, "pass commit if you merged, or gave_up: true if you did not", "")
	}
	if err := st.MergeDone(ctx, store.MergeDoneInput{
		Agent:  agent,
		Branch: strings.TrimSpace(in.Branch),
		Commit: commit,
		Task:   strings.TrimSpace(in.Task),
		Files:  in.Files,
	}); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

const (
	maxTaskResolutionKeys  = 20
	maxTaskResolutionRunes = 600
)

func teamTaskResolutions(ctx context.Context, st *store.Store, in model.TaskResolutionsRequest) (any, error) {
	seen := make(map[string]bool, len(in.Tasks))
	var out []model.TaskResolution
	for _, raw := range in.Tasks {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		norm := strings.ToUpper(key)
		if seen[norm] {
			continue
		}
		if len(seen) >= maxTaskResolutionKeys {
			break
		}
		seen[norm] = true
		d, err := st.GetTask(ctx, "", key)
		if err != nil {
			if isCode(err, model.ErrCodeNotFound) {
				continue
			}
			return nil, err
		}
		t := d.Task
		out = append(out, model.TaskResolution{
			Key:        t.Key,
			Title:      t.Title,
			Status:     t.Status,
			Resolution: truncateRunes(t.Resolution, maxTaskResolutionRunes),
		})
	}
	return model.TaskResolutionsReply{Tasks: out}, nil
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxRunes-1 {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

func teamWake(ctx context.Context, st *store.Store, in model.WakeRequest) (any, error) {
	ok, err := st.AllowWake(ctx, in.Agent, in.FromRole)
	return model.WakeReply{Allowed: ok}, err
}

// serveTeamStream pushes the user's agents, and the messages for those on one machine, as
// newline-delimited JSON (model.StreamLine).
func (a *App) serveTeamStream(w http.ResponseWriter, r *http.Request) {
	machine := r.URL.Query().Get("machine")
	if machine == "" {
		a.writeErr(w, model.NewAppError(model.ErrCodeValidation, "machine is required", ""))
		return
	}
	ctx := r.Context()
	// Agents calling from these addresses need no word about installing ptm-link.
	addrs := append([]string{a.proxy().ClientAddr(r)}, r.URL.Query()["addr"]...)
	if err := store.ForUser(a.conn, principal(ctx).ID).LinkSeen(ctx, addrs); err != nil {
		a.writeErr(w, err)
		return
	}
	goos, arch := r.URL.Query().Get("os"), r.URL.Query().Get("arch")
	// A ptm-link that does not say what it runs on predates self-update.
	defer a.linkOpen(principal(ctx).ID, machine, addrs, goos == "")()
	wakeCh, unregisterWake := a.registerLinkWake(principal(ctx).ID, machine)
	defer unregisterWake()
	stopping := httpcore.Stopping(ctx)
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

	s := &teamStream{app: a, req: r, user: principal(ctx).ID, machine: machine, send: send, wakeCh: wakeCh, sent: map[int64]int64{}, stops: -1, stopped: map[string]bool{}, head: -1}
	if goos != "" {
		s.build = "ptm-link-" + goos + "-" + arch
	}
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
		case <-wakeCh:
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
	wakeCh  chan struct{}

	head                  int64
	last                  []model.Agent
	started               bool
	sent                  map[int64]int64 // agent ID -> newest message sent on this connection
	stops                 int64           // App.cmdStops when stopped commands were last read
	stopped               map[string]bool // commands ptm-link was told to stop on this connection
	build, offered        string          // the ptm-link program for this client, and the hash last offered
	agentsAt, pingAt, swp time.Time
}

// step reads what changed, then sends it.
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
	now := time.Now()
	var lines []model.StreamLine
	if now.Sub(s.pingAt) >= teamPing {
		if p, err := a.auth().Authenticate(s.req); err != nil {
			return nil, err
		} else if p.User.ID != s.user || p.Worker != nil {
			return nil, fmt.Errorf("the token changed hands")
		}
		s.pingAt = now
		lines = append(lines, model.StreamLine{Type: "ping"})
		// On connect, and whenever a new build is published.
		if b, ok := a.linkBuild(s.build); ok && b.SHA256 != s.offered {
			s.offered = b.SHA256
			lines = append(lines, model.StreamLine{Type: "update", Update: &b})
		}
	}
	st := store.ForUser(a.conn, s.user)
	if s.machine != "" {
		cmds, err := st.ClaimLinkCommands(ctx, s.machine, a.redeliverAfter(), teamBatch)
		if err != nil {
			return nil, err
		}
		for i := range cmds {
			c := cmds[i]
			lines = append(lines, model.StreamLine{Type: "command", Command: &c})
		}
		// After the commands: one can end while it is being sent.
		if n := a.cmdStops.Load(); n != s.stops {
			ids, err := st.StoppedLinkCommands(ctx, s.machine, now.Add(-linkCmdStopWindow))
			if err != nil {
				return nil, err
			}
			s.stops = n
			for _, id := range ids {
				if !s.stopped[id] {
					s.stopped[id] = true
					lines = append(lines, model.StreamLine{Type: "command_stop", Command: &model.LinkCommand{ID: id}})
				}
			}
		}
		if len(cmds) == teamBatch && s.wakeCh != nil {
			select {
			case s.wakeCh <- struct{}{}:
			default:
			}
		}
	}
	if now.Sub(s.swp) >= teamSweep {
		s.swp = now
		if err := st.SweepMergeTurns(ctx); err != nil {
			return nil, err
		}
		if err := st.SweepIdleAgents(ctx); err != nil {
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

	head, agents, unread, err := st.TeamStreamSnapshot(ctx, s.machine, s.sent, teamBatch)
	if err != nil {
		return nil, err
	}
	if err := addDispatch(ctx, st, s.machine, agents); err != nil {
		return nil, err
	}
	s.head, s.agentsAt = head, now
	for i := range agents {
		agents[i].LastActiveAt = "" // changes with every step of every agent
		agents[i].WakeErrorAt = ""
	}
	if !s.started || !reflect.DeepEqual(agents, s.last) {
		s.started, s.last = true, agents
		lines = append(lines, model.StreamLine{Type: "agents", Agents: agents})
	}
	for _, u := range unread {
		for i := range u.Messages {
			m := u.Messages[i]
			lines = append(lines, model.StreamLine{Type: "message", Agent: u.AgentName, Message: &m})
			s.sent[u.AgentID] = m.ID
		}
	}
	return lines, nil
}

// linkOpen records that a ptm-link stream from these addresses and machine is open, and returns the
// function that records it closed. outdated: that ptm-link cannot update itself.
func (a *App) linkOpen(user int64, machine string, addrs []string, outdated bool) func() {
	a.linksMu.Lock()
	defer a.linksMu.Unlock()
	machine = strings.TrimSpace(machine)
	if machine != "" && a.linkMachines[linkMachine{user, machine}] == 0 {
		defer a.linkChanged(user, machine, true) // the first stream from machine: reconcile its runs
	}
	if a.links == nil {
		a.links = map[linkAddr]*linkCount{}
	}
	if a.linkMachines == nil {
		a.linkMachines = map[linkMachine]int{}
	}
	if machine != "" {
		a.linkMachines[linkMachine{user, machine}]++
	}
	for _, ad := range addrs {
		k := linkAddr{user, strings.TrimSpace(ad)}
		if a.links[k] == nil {
			a.links[k] = &linkCount{}
		}
		a.links[k].open++
		if outdated {
			a.links[k].outdated++
		}
	}
	return func() {
		a.linksMu.Lock()
		defer a.linksMu.Unlock()
		if machine != "" {
			mk := linkMachine{user, machine}
			if a.linkMachines[mk] <= 1 {
				delete(a.linkMachines, mk)
				defer a.linkChanged(user, machine, false)
			} else {
				a.linkMachines[mk]--
			}
		}
		for _, ad := range addrs {
			k := linkAddr{user, strings.TrimSpace(ad)}
			c := a.links[k]
			if c == nil {
				continue
			}
			c.open--
			if outdated {
				c.outdated--
			}
			if c.open <= 0 {
				delete(a.links, k)
			}
		}
	}
}

// machineLinked reports whether a ptm-link stream of the user's is open from machine.
func (a *App) machineLinked(user int64, machine string) bool {
	if strings.TrimSpace(machine) == "" {
		return false
	}
	a.linksMu.Lock()
	defer a.linksMu.Unlock()
	return a.linkMachines[linkMachine{user, strings.TrimSpace(machine)}] > 0
}

// linkState reports whether a ptm-link stream of the user's is open from addr, and whether
// one of those is a ptm-link too old to update itself.
func (a *App) linkState(user int64, addr string) (connected, outdated bool) {
	a.linksMu.Lock()
	defer a.linksMu.Unlock()
	c := a.links[linkAddr{user, strings.TrimSpace(addr)}]
	return c != nil && c.open > 0, c != nil && c.outdated > 0
}

type linkAddr struct {
	user int64
	addr string
}

type linkMachine struct {
	user    int64
	machine string
}

type linkCount struct{ open, outdated int }
