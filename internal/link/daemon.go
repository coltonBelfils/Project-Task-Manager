package link

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	linkgit "ptm/internal/link/git"
	"ptm/internal/link/runner"
	linkverify "ptm/internal/link/verify"
	"ptm/internal/model"
)

const (
	quietAfter    = 2 * time.Minute  // then ask the connector what a busy agent is really doing
	goneCheck     = 5 * time.Minute  // how often to ask whether an idle agent's thread still exists
	reportEvery   = time.Minute      // tell the server an agent is still active
	recentEdit    = 15 * time.Second // until the server's snapshot surely includes an edit
	wakeRetry     = 30 * time.Second
	settling      = 15 * time.Second // a stopped agent may still look busy for a moment
	wakeTick      = 500 * time.Millisecond
	readPosBudget = 200 * time.Millisecond
	// noProjectRetry is how long a session in a repository without a ptm project waits
	// before it asks again.
	noProjectRetry = 10 * time.Minute
)

// Daemon is the running ptm-link.
type Daemon struct {
	Client  Client
	Machine string
	T3      Connector
	Agy     Connector
	Logf    func(string, ...any)
	// Update replaces ptm-link with the build the server offers. nil: never.
	Update *Updater
	// Git runs local repository, worktree, and checkpoint commit operations.
	Git *linkgit.Engine
	// Runners launch dispatched work, by adapter (runner.AdapterT3, ...). A script runner is
	// added when missing.
	Runners map[string]runner.Runner
	// NoDispatch refuses script.run and runner.* commands, except those that inspect or
	// cancel a run, and reports dispatch_enabled: false
	// (~/.config/ptm/link-no-dispatch or $PTM_LINK_NO_DISPATCH). Messaging and hooks still work.
	NoDispatch bool
	// NoProviderProbe stops the OpenAI-compatible runner from checking provider keys with
	// GET /models; it then offers every provider whose key is present (tests, offline use).
	NoProviderProbe bool
	// RunStateDir keeps in-flight OpenAI-compatible runs on disk so a restart can report and
	// resume them (runner.DefaultRunStateDir in ptm-link; "" keeps them in memory only).
	RunStateDir string
	// DrainCap and DrainSettle tune how an update waits for running work (see Drain).
	DrainCap, DrainSettle time.Duration
	// RunGH runs `gh` for wait.gh (tests); nil runs the gh on PATH.
	RunGH func(ctx context.Context, args ...string) ([]byte, error)

	mu       sync.Mutex
	sessions map[string]*session
	agents   []model.Agent // every agent of the user, from the server
	edits    []localEdit
	online   bool

	cmdMu sync.Mutex
	// inflight and draining are guarded by cmdMu (see drain.go).
	inflight    map[string]inflightCommand
	draining    bool
	cmdSem      chan struct{}
	dispatchSem chan struct{}
	cmdCache    map[string]cachedCommandResult
	cmdOrder    []string
	runners     map[string]runner.Runner
	projects    []model.LinkProject // the user's project roots, from the last capabilities reply
	capsKick    chan struct{}
	// UsageState keeps how far token usage has been counted, across restarts.
	UsageState string
	usage      usageTracker
	// reportRetry is the first wait before a failed report is sent again (0: 2 seconds).
	reportRetry time.Duration
	// Token counts kept over a restart (waiting.go). mu guards restored (by session key: what
	// waits for that session) and resending (stand-ins that send an earlier ptm-link's reports);
	// waitingMu, taken before mu, guards waitingText, what the file holds.
	waitingMu   sync.Mutex
	waitingText []byte
	waitingKept atomic.Bool
	restored    map[string][]waitingCounts
	resending   []*session
}

// session is one agent on this machine.
type session struct {
	key, provider, project string
	model, reportedModel   string
	target                 Target
	name                   string // "" until the server has registered it, and after it went dormant
	prevName               string // the name it had before it went dormant
	threadURL              string
	root                   string
	repo                   string // the main checkout of root's repository
	state                  string
	intro                  bool // tell the agent its name at the next chance
	inbox                  []model.TeamMessage
	readTo                 int64
	warned                 map[string]bool
	warnings               []string
	active, reported       time.Time
	checked, retryJoin     time.Time
	nextWake               time.Time
	lastWakeErr            string
	statusNote             string
	resumeAt               time.Time
	seenIn, seenOut        int64
	seenCached, seenDur    int64
	pendingIn, pendingOut  int64
	pendingCached          int64
	pendingDur             int64
	pendingUsage           []model.UsageDelta // counted before the server knew the agent
	synced                 bool
	out                    outbox // reports on their way to the server
	waking                 bool
	joining                chan struct{}        // closed when the running join ends
	ended                  *Request             // the stop of a turn that ended before the session had joined
	dispatch               *model.AgentDispatch // the dispatch run this session was launched for
	edited                 map[string]map[string]struct{}
}

type localEdit struct {
	agent string
	file  FileRef
	at    time.Time
}

func (s *session) connector(d *Daemon) Connector {
	switch {
	case s.target.Thread != "":
		return d.T3
	case s.provider == "antigravity":
		return d.Agy
	}
	return nil
}

func sessionKey(r Request) string {
	if r.Thread != "" {
		return "t3:" + r.Thread
	}
	return r.Provider + ":" + r.Session
}

// Run serves hooks on socket and follows the server until ctx ends.
func (d *Daemon) Run(ctx context.Context, socket string) error {
	d.sessions = map[string]*session{}
	d.usage.path = d.UsageState
	d.capsKick = make(chan struct{}, 1)
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Dir(socket), 0o700); err != nil {
		return err
	}
	if c, err := net.DialTimeout("unix", socket, time.Second); err == nil {
		_ = c.Close()
		return errors.New("ptm-link is already running")
	}
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer ln.Close()
	go func() { <-ctx.Done(); _ = ln.Close() }()
	d.loadWaiting(ctx)
	defer d.saveWaiting()
	go d.follow(ctx)
	go d.tick(ctx)
	go d.reportCapabilitiesLoop(ctx)
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go d.serve(ctx, c)
	}
}

func (d *Daemon) follow(ctx context.Context) {
	wait := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := d.Client.stream(ctx, d.Machine, func(l model.StreamLine) { d.handleLine(ctx, l) })
		d.mu.Lock()
		d.online = false
		d.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			wait = time.Second
		}
		d.Logf("stream ended: %v; reconnecting in %s", err, wait)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(2*wait, 30*time.Second)
	}
}

func (d *Daemon) handleLine(ctx context.Context, l model.StreamLine) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.online {
		d.online = true
		d.Logf("connected to %s as machine %s", d.Client.Server, d.Machine)
		d.kickCapabilities()
	}
	switch l.Type {
	case "agents":
		d.agents = l.Agents
		for _, a := range l.Agents {
			if a.Machine != d.Machine || a.SessionKey == "" {
				continue
			}
			s := d.sessions[a.SessionKey]
			if s == nil { // ptm-link was restarted
				s = &session{key: a.SessionKey, provider: a.Provider, model: a.Model, reportedModel: a.Model,
					project: a.ProjectKey, root: a.Worktree, name: a.Name, threadURL: a.ThreadURL, state: a.State,
					statusNote: a.StatusNote, synced: true,
					target: Target{Thread: a.Thread, Dir: a.Worktree}, warned: map[string]bool{}, active: time.Now()}
				if a.ResumeAt != "" {
					if t, err := time.Parse(time.RFC3339Nano, a.ResumeAt); err == nil {
						s.resumeAt = t
					}
				}
				if a.State == model.AgentRateLimited && !s.resumeAt.IsZero() {
					s.nextWake = s.resumeAt
				}
				if rest, ok := strings.CutPrefix(a.SessionKey, a.Provider+":"); ok {
					s.target.Session = rest
				}
				d.sessions[a.SessionKey] = s
				d.adoptWaitingLocked(ctx, s)
			}
			if a.ThreadURL != "" && s.threadURL == "" {
				s.threadURL = a.ThreadURL
			}
			switch {
			case s.name == "" && s.joining == nil:
				// The user's message brought this dormant session back, or a restart synced it.
				// Wait for any running join to finish so it keeps prevName and finishes setup first.
				s.name, s.prevName = a.Name, ""
				s.inbox = slices.DeleteFunc(s.inbox, func(m model.TeamMessage) bool { return m.To != "" && m.To != a.Name })
			case s.name != a.Name && s.joining == nil:
				// The Pi bound this session to the agent pre-claimed for a dispatch run (its first
				// hook may have joined it under a name of its own). Join again as that agent, to
				// learn its run, and tell the agent its name at the next step.
				d.Logf("%s is now %s", s.key, a.Name)
				s.name, s.intro = a.Name, true
				s.joining = make(chan struct{})
				go d.join(ctx, s, s.joining)
			}
			if a.Dispatch != nil && s.name == a.Name {
				s.dispatch = a.Dispatch // a session known from this list never joins to learn it
			}
			s.dropRead(a.ReadPos)
			switch {
			case a.State == s.state:
				s.synced = true
			case s.synced && s.state == model.AgentRateLimited && a.State != model.AgentRateLimited:
				// The user (or external recovery) cleared the rate limit on the server; adopt it.
				s.state = a.State
				s.statusNote = a.StatusNote
				s.resumeAt = time.Time{}
				if a.ResumeAt != "" {
					if t, err := time.Parse(time.RFC3339Nano, a.ResumeAt); err == nil {
						s.resumeAt = t
					}
				}
				s.nextWake = time.Time{}
			case !s.synced && time.Since(s.reported) > 10*time.Second: // a report was lost
				s.reported = time.Now()
				ev := model.TeamEvent{Agent: s.name, State: s.state, Quiet: true}
				if s.state == model.AgentRateLimited {
					ev.StatusNote = s.statusNote
					if !s.resumeAt.IsZero() {
						ev.ResumeAt = s.resumeAt.UTC().Format(time.RFC3339)
					}
				}
				d.report(ctx, s, ev)
			}
		}
		// An agent the server no longer knows (it finished its work, or left) joins again at its
		// next hook. An idle one went dormant at the end of its turn; a busy one may only be
		// waiting for its join to show up, so it gets a minute.
		for k, s := range d.sessions {
			if slices.ContainsFunc(l.Agents, func(a model.Agent) bool { return a.SessionKey == k }) {
				continue
			}
			idle := s.state != model.AgentBusy && time.Since(s.reported) > 10*time.Second
			switch {
			case s.name != "" && s.joining == nil && (idle || time.Since(s.active) > time.Minute):
				s.dormantLocked()
			case s.name == "" && s.joining == nil && time.Since(s.active) > 24*time.Hour:
				delete(d.sessions, k)
			}
		}
	case "update":
		if d.Update != nil && l.Update != nil {
			d.Update.Offer(ctx, d.Client, *l.Update)
		}
	case "message":
		for _, s := range d.sessions {
			// A dormant session keeps a message for its old name: the user's message brings it back.
			mine := s.name == l.Agent || (s.name == "" && s.prevName != "" && s.prevName == l.Agent)
			if mine && l.Message != nil && l.Message.ID > s.readTo &&
				!slices.ContainsFunc(s.inbox, func(m model.TeamMessage) bool { return m.ID == l.Message.ID }) {
				s.inbox = append(s.inbox, *l.Message)
			}
		}
	case "command":
		if l.Command != nil {
			d.dispatchCommandLocked(ctx, *l.Command)
		}
	}
}

// dormantLocked forgets the session's agent after the server ended it: its next hook joins
// again, as the same agent if its name is still free.
func (s *session) dormantLocked() {
	if s.name != "" {
		s.prevName = s.name
	}
	s.name, s.inbox, s.synced = "", nil, true
}

func (s *session) dropRead(pos int64) {
	s.readTo = max(s.readTo, pos)
	s.inbox = slices.DeleteFunc(s.inbox, func(m model.TeamMessage) bool { return m.ID <= s.readTo })
}

func (d *Daemon) serve(ctx context.Context, c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return
	}
	var req Request
	if json.Unmarshal(line, &req) != nil {
		return
	}
	if req.Event == "status" {
		_ = json.NewEncoder(c).Encode(Reply{Status: d.status()})
		return
	}
	reply, undo := d.hook(ctx, req)
	err = json.NewEncoder(c).Encode(reply)
	if err == nil {
		err = readAck(c)
	}
	if undo != nil {
		undo(err == nil)
	}
}

// hook handles one moment in an agent's work. The returned function, if any, must be told
// whether the agent got the reply.
func (d *Daemon) hook(ctx context.Context, req Request) (Reply, func(ok bool)) {
	key := sessionKey(req)
	d.mu.Lock()
	s := d.sessions[key]
	if s == nil {
		s = &session{key: key, state: model.AgentBusy, warned: map[string]bool{}, intro: true}
		d.sessions[key] = s
		d.adoptWaitingLocked(ctx, s)
	}
	if s.root == "" || req.Event == evStart {
		s.root = req.Root
	}
	s.provider, s.active = req.Provider, time.Now()
	if req.Project != "" {
		s.project = req.Project
	}
	if req.Repo != "" {
		s.repo = req.Repo
	}
	s.target.Thread, s.target.T3Home, s.target.Session, s.target.Dir = req.Thread, req.T3Home, req.Session, s.root
	if req.Event == evStart {
		s.intro = true
	}
	var modelChanged string
	var telDelta *model.TelemetryDelta
	if !req.Subagent && req.Telemetry != nil {
		modelChanged, telDelta = ingestTelemetryLocked(s, req.Telemetry)
	}
	d.mu.Unlock()
	d.reportUsage(ctx, s, req)
	d.mu.Lock()
	joined := s.name != ""
	if !joined && s.joining == nil && time.Now().After(s.retryJoin) {
		if req.Event != evStop && req.Event != evAbort && req.Event != evFail {
			s.state = model.AgentBusy
		}
		s.joining = make(chan struct{})
		go d.join(ctx, s, s.joining)
	}
	name := s.name
	joining := s.joining
	d.mu.Unlock()
	if req.Event != evFail && name != "" && (modelChanged != "" || telDelta != nil) {
		d.report(ctx, s, model.TeamEvent{Agent: name, Model: modelChanged, Telemetry: telDelta, Quiet: true})
	}
	if (req.Event == evStart || req.Event == evPrompt) && !joined && joining != nil {
		select {
		case <-joining:
		case <-time.After(1800 * time.Millisecond):
		}
	}

	switch req.Event {
	case evEdit:
		return d.edit(ctx, s, req.Files), nil
	case evStart:
		if req.Provider == "antigravity" {
			return Reply{}, nil // told before its first model call
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.introLocked(s)
	case evAbort:
		d.setState(ctx, s, model.AgentInterrupted)
		return Reply{}, nil
	}
	if req.Subagent {
		return Reply{}, nil // messages are for the agent itself, not its helpers
	}
	if req.Event == evFail {
		state := model.AgentIdle
		if req.RateLimited {
			state = model.AgentRateLimited
		}
		var resumeAt time.Time
		if req.ResumeAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, req.ResumeAt); err == nil {
				resumeAt = t
			}
		}
		d.mu.Lock()
		s.state = state
		s.statusNote = req.StatusNote
		s.resumeAt = resumeAt
		s.reported = time.Now()
		s.synced = false
		if state == model.AgentRateLimited && !resumeAt.IsZero() && resumeAt.After(s.nextWake) {
			s.nextWake = resumeAt
		}
		if s.name != "" {
			d.report(ctx, s, model.TeamEvent{
				Agent:      s.name,
				State:      state,
				Model:      modelChanged,
				StatusNote: req.StatusNote,
				ResumeAt:   req.ResumeAt,
				Telemetry:  telDelta,
			})
		}
		d.mu.Unlock()
		return Reply{}, nil
	}
	if req.Event == evStop {
		if req.Provider == "antigravity" && req.Thread == "" {
			pid := agentPID(req.PID, "agy")
			d.mu.Lock()
			s.target.PID = pid
			d.mu.Unlock()
		}
		return d.stop(ctx, s, req)
	}
	d.setState(ctx, s, model.AgentBusy)
	d.syncRead(ctx, s, readPosBudget)
	d.mu.Lock()
	defer d.mu.Unlock()
	intro, undoIntro := d.introLocked(s)
	var msgs string
	var undoMsgs func(bool)
	if !onlyFreshBroadcasts(s.inbox, time.Now()) {
		msgs, undoMsgs = d.takeLocked(ctx, s)
	}
	parts := slices.DeleteFunc([]string{intro.Text, msgs}, func(p string) bool { return p == "" })
	if len(parts) == 0 {
		return Reply{}, nil
	}
	return Reply{Text: strings.Join(parts, "\n\n")}, func(ok bool) {
		for _, f := range []func(bool){undoIntro, undoMsgs} {
			if f != nil {
				f(ok)
			}
		}
	}
}

// usageLag is how long after a turn ends its last message can take to reach the record.
const usageLag = 3 * time.Second

// reportUsage sends what the session's model calls used since the last hook.
func (d *Daemon) reportUsage(ctx context.Context, s *session, req Request) {
	read := func() {
		if ctx.Err() != nil {
			return
		}
		usage := d.usage.collect(req.Provider, req.Transcript, req.Session)
		if len(usage) == 0 {
			return
		}
		d.mu.Lock()
		name := s.name
		if name == "" {
			s.pendingUsage = addUsage(s.pendingUsage, usage)
		}
		d.mu.Unlock()
		if name != "" {
			d.report(ctx, s, model.TeamEvent{Agent: name, Usage: usage, Quiet: true})
		}
	}
	read()
	if req.Event == evStop || req.Event == evFail {
		time.AfterFunc(usageLag, read)
	}
}

func stepTelemetryDelta(val int64, seen *int64, cumulative bool) int64 {
	if val < 0 {
		val = 0
	}
	if !cumulative {
		return val
	}
	if val >= *seen {
		d := val - *seen
		*seen = val
		return d
	}
	// Cumulative counter dropped (session reset or compacted); start from the new value.
	*seen = val
	return val
}

func ingestTelemetryLocked(s *session, t *HookTelemetry) (modelChanged string, delta *model.TelemetryDelta) {
	if t == nil {
		return "", nil
	}
	if t.Model != "" {
		s.model = t.Model
	}
	s.pendingIn += stepTelemetryDelta(t.InputTokens, &s.seenIn, t.Cumulative)
	s.pendingOut += stepTelemetryDelta(t.OutputTokens, &s.seenOut, t.Cumulative)
	s.pendingCached += stepTelemetryDelta(t.CachedTokens, &s.seenCached, t.Cumulative)
	s.pendingDur += stepTelemetryDelta(t.DurationMs, &s.seenDur, t.Cumulative)

	if s.name == "" {
		return "", nil
	}
	if s.model != "" && s.model != s.reportedModel {
		modelChanged = s.model
		s.reportedModel = s.model
	}
	if s.pendingIn > 0 || s.pendingOut > 0 || s.pendingCached > 0 || s.pendingDur > 0 {
		delta = &model.TelemetryDelta{
			DurationMs:   s.pendingDur,
			InputTokens:  s.pendingIn,
			OutputTokens: s.pendingOut,
			CachedTokens: s.pendingCached,
		}
		s.pendingIn, s.pendingOut, s.pendingCached, s.pendingDur = 0, 0, 0, 0
	}
	return modelChanged, delta
}

func (d *Daemon) join(ctx context.Context, s *session, done chan struct{}) {
	d.mu.Lock()
	in := model.JoinRequest{Project: s.project, SessionKey: s.key, Provider: s.provider, Model: s.model, Machine: d.Machine, Worktree: s.root, Thread: s.target.Thread, ThreadURL: s.threadURL}
	if in.Project == "" {
		in.Paths = slices.DeleteFunc([]string{s.root, s.repo}, func(p string) bool { return p == "" })
	}
	conn, target := s.connector(d), s.target
	d.mu.Unlock()
	var a model.Agent
	err := d.Client.call(ctx, "/v1/team/join", 10*time.Second, in, &a)
	d.mu.Lock()
	s.joining = nil
	var app *model.AppError
	var flushEv *model.TeamEvent
	var needURL bool
	switch {
	case err != nil && in.Project == "" && errors.As(err, &app) && app.Code == model.ErrCodeNotFound:
		s.retryJoin = time.Now().Add(noProjectRetry) // a repository that does not use ptm
	case err != nil:
		s.retryJoin = time.Now().Add(time.Minute)
		if ctx.Err() == nil {
			d.Logf("join %s as %s: %v", in.Project, s.key, err)
		}
	default:
		s.project = a.ProjectKey
		if s.prevName != "" && s.prevName != a.Name {
			s.intro = true // it came back under another name
		}
		s.name, s.prevName, s.reported = a.Name, "", time.Now()
		s.dispatch = a.Dispatch
		if a.ThreadURL != "" {
			s.threadURL = a.ThreadURL
		}
		s.synced = a.State == s.state
		if a.Model != "" {
			s.reportedModel = a.Model
		} else if in.Model != "" {
			s.reportedModel = in.Model
		}
		s.dropRead(a.ReadPos)
		if s.state == model.AgentRateLimited {
			ev := model.TeamEvent{Agent: a.Name, State: model.AgentRateLimited, StatusNote: s.statusNote}
			if !s.resumeAt.IsZero() {
				ev.ResumeAt = s.resumeAt.UTC().Format(time.RFC3339)
			}
			flushEv = &ev
		} else if s.state != "" && s.state != model.AgentBusy {
			flushEv = &model.TeamEvent{Agent: a.Name, State: s.state}
		}
		if s.model != "" && s.model != s.reportedModel {
			if flushEv == nil {
				flushEv = &model.TeamEvent{Agent: a.Name, Quiet: true}
			}
			flushEv.Model = s.model
			s.reportedModel = s.model
		}
		if s.pendingIn > 0 || s.pendingOut > 0 || s.pendingCached > 0 || s.pendingDur > 0 {
			if flushEv == nil {
				flushEv = &model.TeamEvent{Agent: a.Name, Quiet: true}
			}
			flushEv.Telemetry = &model.TelemetryDelta{
				DurationMs:   s.pendingDur,
				InputTokens:  s.pendingIn,
				OutputTokens: s.pendingOut,
				CachedTokens: s.pendingCached,
			}
			s.pendingIn, s.pendingOut, s.pendingCached, s.pendingDur = 0, 0, 0, 0
		}
		if len(s.pendingUsage) > 0 {
			if flushEv == nil {
				flushEv = &model.TeamEvent{Agent: a.Name, Quiet: true}
			}
			flushEv.Usage, s.pendingUsage = s.pendingUsage, nil
		}
		needURL = conn != nil && a.ThreadURL == "" && s.threadURL == ""
		if ctx.Err() == nil {
			d.Logf("%s is %s in %s", s.key, a.Name, a.ProjectKey)
		}
	}
	ended := s.ended
	if err == nil {
		s.ended = nil
	}
	d.mu.Unlock()
	if flushEv != nil {
		last := ""
		if ended != nil && flushEv.State == model.AgentIdle {
			last = d.lastMessage(s, *ended) // may wait for the transcript
		}
		d.mu.Lock()
		if last != "" && s.state == model.AgentIdle { // no new turn began meanwhile
			flushEv.LastMessage = last
		}
		d.report(ctx, s, *flushEv)
		d.mu.Unlock()
	}
	close(done)
	if needURL && ctx.Err() == nil {
		if url := conn.Open(ctx, target); url != "" {
			d.mu.Lock()
			s.threadURL = url
			name := s.name
			d.mu.Unlock()
			if name != "" {
				// Use a quiet event rather than /v1/team/join: if the session already went
				// dormant, a second join would revive it back to busy (PTM-390).
				var out model.Agent
				_ = d.Client.call(ctx, "/v1/team/event", 10*time.Second, model.TeamEvent{
					Agent:      name,
					SessionKey: s.key,
					ThreadURL:  url,
					Quiet:      true,
				}, &out)
			}
		}
	}
}

// introLocked tells the agent its name and who else is here.
func (d *Daemon) introLocked(s *session) (Reply, func(bool)) {
	if s.name == "" || !s.intro {
		return Reply{}, nil
	}
	s.intro = false
	var b strings.Builder
	fmt.Fprintf(&b, "You are agent %q on the team of ptm project %s. Pass agent: %q on every ptm tool call.", s.name, s.project, s.name)
	b.WriteString(" If your ptm tools have no agent parameter, or ptm_guide has no team topic, this session loaded its ptm tools before the ptm server was updated:" +
		" tell the user to restart the session (or reconnect the ptm MCP server), and work without agent until then.")
	var others []string
	for _, a := range d.agents {
		if !strings.EqualFold(a.ProjectKey, s.project) || a.Name == s.name || a.Stale {
			continue
		}
		what := a.State
		for _, t := range a.Tasks {
			what += ", " + t.Key
		}
		others = append(others, fmt.Sprintf("%s (%s)", a.Name, what))
	}
	if len(others) > 0 {
		fmt.Fprintf(&b, " Also here: %s. Read ptm_guide {topic: \"team\"} before you change code.", strings.Join(others, ", "))
	}
	if r := s.dispatch; r != nil && r.TaskKey != "" {
		fmt.Fprintf(&b, " Assigned %s", r.TaskKey)
		if r.TaskBranch != "" {
			fmt.Fprintf(&b, " on branch %s", r.TaskBranch)
			if r.ParentBranch != "" {
				fmt.Fprintf(&b, " (parent: %s)", r.ParentBranch)
			}
		}
		b.WriteString("; follow your prompt packet.")
	}
	if f := outdatedAgentsFile(s.root); f != "" {
		fmt.Fprintf(&b, " This repository's %s has ptm instructions from before ptm supported agent teams: offer the user to refresh them with ptm_guide {topic: \"setup\", project: %q}.", f, s.project)
	}
	return Reply{Text: b.String()}, func(ok bool) {
		if !ok {
			d.mu.Lock()
			s.intro = true
			d.mu.Unlock()
		}
	}
}

// broadcastHold is how long agents' plain broadcasts wait before a step injects them on their
// own. Until then they come with the agent's next ptm reply or with the next message that is
// addressed to it, so several agents' broadcasts don't each interrupt it (feedback #19).
const broadcastHold = 5 * time.Minute

// onlyFreshBroadcasts reports whether the inbox holds nothing but agent broadcasts that need
// no reply and arrived less than broadcastHold ago. Holding the whole inbox (rather than
// skipping broadcasts) keeps messages in order, so the read position can never pass one.
func onlyFreshBroadcasts(inbox []model.TeamMessage, now time.Time) bool {
	if len(inbox) == 0 {
		return false
	}
	for _, m := range inbox {
		if m.To != "" || m.NeedsReply || m.FromRole != "agent" {
			return false
		}
		if at, err := time.Parse(time.RFC3339Nano, m.CreatedAt); err != nil || now.Sub(at) >= broadcastHold {
			return false
		}
	}
	return true
}

// takeLocked empties the inbox into one text. Messages count as read once the agent has them.
func (d *Daemon) takeLocked(ctx context.Context, s *session) (string, func(bool)) {
	if len(s.inbox) == 0 && len(s.warnings) == 0 {
		return "", nil
	}
	msgs, warnings := s.inbox, s.warnings
	s.inbox, s.warnings = nil, nil
	parts := slices.Clone(warnings)
	if len(msgs) > 0 {
		parts = append(parts, "[Delivered by ptm-link after your last step.]")
		for _, m := range msgs {
			parts = append(parts, m.Format())
		}
		parts = append(parts, "(Mention these briefly in your next update; keep working.)")
	}
	return strings.Join(parts, "\n"), func(ok bool) {
		d.mu.Lock()
		if !ok {
			s.warnings = append(warnings, s.warnings...)
			for _, m := range slices.Backward(msgs) {
				if m.ID > s.readTo && !slices.ContainsFunc(s.inbox, func(n model.TeamMessage) bool { return n.ID == m.ID }) {
					s.inbox = slices.Insert(s.inbox, 0, m)
				}
			}
			d.mu.Unlock()
			return
		}
		ev := model.TeamEvent{Agent: s.name}
		if len(msgs) > 0 {
			ev.ReadTo = msgs[len(msgs)-1].ID
			s.readTo = max(s.readTo, ev.ReadTo)
		}
		d.mu.Unlock()
		if ev.ReadTo > 0 {
			d.report(ctx, s, ev)
		}
	}
}

// setState records what the agent is doing, and tells the server when that changed or it has
// not heard for a while.
func (d *Daemon) setState(ctx context.Context, s *session, state string) {
	d.mu.Lock()
	tell := s.name != "" && (s.state != state || time.Since(s.reported) > reportEvery)
	s.state = state
	if state != model.AgentRateLimited {
		s.statusNote = ""
		s.resumeAt = time.Time{}
	}
	if tell {
		s.reported = time.Now()
		s.synced = false
	}
	if tell {
		d.report(ctx, s, model.TeamEvent{Agent: s.name, State: state})
	}
	d.mu.Unlock()
}

// syncRead drops messages the agent has already read in a ptm reply. It asks the server only
// when there is something to deliver.
func (d *Daemon) syncRead(ctx context.Context, s *session, budget time.Duration) {
	d.mu.Lock()
	name, n := s.name, len(s.inbox)
	d.mu.Unlock()
	if name == "" || n == 0 {
		return
	}
	var a model.Agent
	if d.Client.call(ctx, "/v1/team/event", budget, model.TeamEvent{Agent: name, Quiet: true}, &a) == nil {
		d.mu.Lock()
		s.dropRead(a.ReadPos)
		d.mu.Unlock()
	}
}

// wakeRole says on whose behalf the waiting messages would start or prolong a turn, or "".
func wakeRole(msgs []model.TeamMessage, counts func(model.TeamMessage) bool) string {
	role := ""
	for _, m := range msgs {
		if counts(m) && (role == "" || m.FromRole == "user" || role == "ptm") {
			role = m.FromRole
		}
		if role == "user" {
			break
		}
	}
	return role
}

func (d *Daemon) allowWake(ctx context.Context, name, role string, budget time.Duration) bool {
	var r model.WakeReply
	err := d.Client.call(ctx, "/v1/team/wake", budget, model.WakeRequest{Agent: name, FromRole: role}, &r)
	return err == nil && r.Allowed
}

// stop lets the agent end its turn unless someone wrote to it directly. These continuations
// count as wakes, so two agents cannot keep each other running past the runaway guard.
func (d *Daemon) stop(ctx context.Context, s *session, req Request) (Reply, func(bool)) {
	d.syncRead(ctx, s, 700*time.Millisecond)
	d.mu.Lock()
	role, name := wakeRole(s.inbox, func(m model.TeamMessage) bool { return m.To != "" }), s.name
	d.mu.Unlock()
	if role != "" && d.allowWake(ctx, name, role, 700*time.Millisecond) {
		d.mu.Lock()
		text, undo := d.takeLocked(ctx, s)
		d.mu.Unlock()
		if text != "" {
			return Reply{Text: text, Continue: true}, undo
		}
	}
	d.mu.Lock()
	if s.name == "" {
		// Only the join will tell whether a dispatch run launched this session; it reports the end.
		s.state, s.statusNote, s.resumeAt = model.AgentIdle, "", time.Time{}
		s.ended = &req
		d.mu.Unlock()
		return Reply{}, nil
	}
	d.mu.Unlock()
	last := d.lastMessage(s, req)
	if last == "" {
		d.setState(ctx, s, model.AgentIdle)
		return Reply{}, nil
	}
	// Always report a dispatched turn's end with its message, even if the state is unchanged.
	d.mu.Lock()
	s.state, s.statusNote, s.resumeAt = model.AgentIdle, "", time.Time{}
	s.reported, s.synced = time.Now(), false
	if s.name != "" {
		d.report(ctx, s, model.TeamEvent{Agent: s.name, State: model.AgentIdle, LastMessage: last})
	}
	d.mu.Unlock()
	return Reply{}, nil
}

// maxLastMessage caps the final message a dispatched session reports at its turn end.
const maxLastMessage = 16 << 10

// lastMessage is the final message of a dispatched session's turn, redacted and cut to its
// tail, or "" for a session no dispatch run launched. It comes from the hook input, or else
// from the agent's transcript.
func (d *Daemon) lastMessage(s *session, req Request) string {
	d.mu.Lock()
	dispatched := s.dispatch != nil
	d.mu.Unlock()
	if !dispatched || req.Subagent {
		return ""
	}
	last := req.LastMessage
	if strings.TrimSpace(last) == "" {
		switch req.Provider {
		case "claude":
			last = lastClaudeText(req.Transcript)
		case "antigravity":
			last = awaitAgyText(req.Transcript)
		}
	}
	if strings.TrimSpace(last) == "" {
		return ""
	}
	return runner.TailExcerpt(last, maxLastMessage)
}

// transcriptTail is how much of a transcript's end is read for the last message.
const transcriptTail = 2 << 20

// agyReplyWait bounds the wait for Antigravity to write a finished turn's reply; the hook
// gives up on ptm-link after 2 seconds.
const agyReplyWait = time.Second

// awaitAgyText is lastAgyText, read again while the turn's final reply is not on disk yet.
func awaitAgyText(path string) string {
	for deadline := time.Now().Add(agyReplyWait); ; time.Sleep(100 * time.Millisecond) {
		text, done := lastAgyText(path)
		if done || path == "" || time.Now().After(deadline) {
			return text
		}
	}
}

// openTail opens a .jsonl transcript at its last transcriptTail bytes and scans its lines.
func openTail(path string) (*bufio.Scanner, func() error, bool) {
	if filepath.Ext(path) != ".jsonl" {
		return nil, nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, false
	}
	if info, err := f.Stat(); err == nil && info.Size() > transcriptTail {
		if _, err := f.Seek(info.Size()-transcriptTail, 0); err != nil {
			f.Close()
			return nil, nil, false
		}
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), transcriptTail)
	return sc, f.Close, true
}

// lastAgyText returns the text of the last reply in an Antigravity transcript's current turn
// (JSONL, the hook's transcriptPath), or "". done reports that the turn's last model response
// is that reply: text with no tool calls still to run.
func lastAgyText(path string) (text string, done bool) {
	sc, closeFile, ok := openTail(path)
	if !ok {
		return "", false
	}
	defer closeFile()
	for sc.Scan() {
		var e struct {
			Type      string            `json:"type"`
			Content   string            `json:"content"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		switch e.Type {
		case "USER_INPUT":
			text, done = "", false
		case "PLANNER_RESPONSE":
			said := strings.TrimSpace(e.Content) != ""
			if said {
				text = e.Content
			}
			done = said && len(e.ToolCalls) == 0
		}
	}
	return text, done
}

// lastClaudeText returns the text of the last assistant message in a Claude transcript
// (JSONL; one message's content blocks may span several lines sharing its id), or "".
func lastClaudeText(path string) string {
	sc, closeFile, ok := openTail(path)
	if !ok {
		return ""
	}
	defer closeFile()
	var id string
	var parts []string
	for sc.Scan() {
		line := sc.Bytes()
		if !strings.Contains(string(line), `"assistant"`) {
			continue
		}
		var e struct {
			Type        string `json:"type"`
			IsSidechain bool   `json:"isSidechain"`
			Message     struct {
				ID      string `json:"id"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.IsSidechain {
			continue
		}
		var text []string
		for _, c := range e.Message.Content {
			if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
				text = append(text, c.Text)
			}
		}
		if len(text) == 0 {
			continue
		}
		if e.Message.ID == "" || e.Message.ID != id {
			id, parts = e.Message.ID, nil
		}
		parts = append(parts, text...)
	}
	return strings.Join(parts, "\n\n")
}

// edit records the files and checks them against what other agents hold.
func (d *Daemon) edit(ctx context.Context, s *session, files []FileRef) Reply {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.name == "" {
		return Reply{}
	}
	for _, f := range files {
		deny, warn := d.checkLocked(s, f)
		if deny != "" {
			return Reply{Deny: deny}
		}
		s.warnings = append(s.warnings, warn...)
	}
	now := time.Now()
	d.edits = slices.DeleteFunc(d.edits, func(e localEdit) bool { return now.Sub(e.at) > recentEdit })
	s.reported = now
	for _, f := range files {
		d.edits = append(d.edits, localEdit{s.name, f, now})
		if f.Path != "" {
			root := canonicalRoot(f.Root)
			if root == "" {
				root = canonicalRoot(s.root)
			}
			if root != "" {
				if s.edited == nil {
					s.edited = map[string]map[string]struct{}{}
				}
				if s.edited[root] == nil {
					s.edited[root] = map[string]struct{}{}
				}
				s.edited[root][f.Path] = struct{}{}
			}
		}
		ev := model.TeamEvent{Agent: s.name, State: model.AgentBusy, Edited: f.Path}
		if f.Root == s.root {
			d.report(ctx, s, ev)
			continue
		}
		// The agent moved to another worktree.
		s.root = f.Root
		in := model.JoinRequest{Project: s.project, SessionKey: s.key, Worktree: f.Root}
		go func() {
			_ = d.Client.call(ctx, "/v1/team/join", 10*time.Second, in, &model.Agent{})
			d.report(ctx, s, ev)
		}()
	}
	s.state = model.AgentBusy
	s.statusNote = ""
	s.resumeAt = time.Time{}
	s.synced = false
	return Reply{}
}

// refPath reduces a file ref such as "a/b.go:10" or "a/b.go#Name" to its path.
func refPath(ref string) string {
	if i := strings.IndexAny(ref, ":# "); i > 0 {
		ref = ref[:i]
	}
	return model.CleanPath(ref)
}

func (d *Daemon) checkLocked(s *session, f FileRef) (deny string, warn []string) {
	ask := func(name string) string {
		return fmt.Sprintf(`Work it out with them: ptm_team {action: "send", agent: %q, to: %q, needs_reply: true, message: "..."}.`, s.name, name)
	}
	for _, e := range d.edits {
		if e.agent != s.name && e.file == f && time.Since(e.at) <= recentEdit {
			return fmt.Sprintf("Agent %s is editing %s in this same checkout. %s", e.agent, f.Path, ask(e.agent)), nil
		}
	}
	for _, a := range d.agents {
		if a.Name == s.name || a.Stale || !strings.EqualFold(a.ProjectKey, s.project) {
			continue
		}
		same := a.Machine == d.Machine && a.Worktree == f.Root
		overlap, why := false, "is also working in"
		for _, h := range a.Files {
			if !model.PathsOverlap(h.Path, f.Path) {
				continue
			}
			if h.Exclusive {
				return fmt.Sprintf("Agent %s has claimed %s, so nobody else may edit it. %s", a.Name, h.Path, ask(a.Name)), nil
			}
			if same && (a.State == model.AgentBusy || len(a.Tasks) > 0) {
				return fmt.Sprintf("Agent %s has edited %s in this same checkout. %s Or work in your own git worktree.", a.Name, h.Path, ask(a.Name)), nil
			}
			overlap, why = true, "has also edited"
		}
		for _, t := range a.Tasks {
			for _, r := range t.FileRefs {
				if p := refPath(r); p != "" && model.PathsOverlap(p, f.Path) {
					overlap = true
				}
			}
		}
		if key := a.Name + "\x00" + f.Path; overlap && !s.warned[key] {
			s.warned[key] = true
			warn = append(warn, fmt.Sprintf("[ptm] Agent %s %s %s. If your changes could clash, agree who does what.", a.Name, why, f.Path))
		}
	}
	return "", warn
}

// tick wakes idle agents that have a message, and checks on agents that went quiet.
func (d *Daemon) tick(ctx context.Context) {
	t := time.NewTicker(wakeTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		d.mu.Lock()
		now := time.Now()
		for _, s := range d.sessions {
			if s.name == "" || s.waking || s.connector(d) == nil {
				continue
			}
			switch {
			case s.state == model.AgentBusy:
				if now.Sub(s.active) > quietAfter && now.Sub(s.checked) > quietAfter {
					s.checked, s.waking = now, true
					go d.check(ctx, s)
				}
			case s.state == model.AgentRateLimited:
				role := wakeRole(s.inbox, model.TeamMessage.Wakes)
				if d.online && role != "" && now.After(s.nextWake) && (role == "user" || (!s.resumeAt.IsZero() && !now.Before(s.resumeAt))) {
					s.waking = true
					go d.wake(ctx, s)
				}
			case d.online && now.After(s.nextWake) && wakeRole(s.inbox, model.TeamMessage.Wakes) != "":
				s.waking = true
				go d.wake(ctx, s)
			case now.Sub(s.checked) > goneCheck && now.Sub(s.active) > goneCheck:
				// An idle agent still holds work; end it if its thread was archived or deleted.
				s.checked, s.waking = now, true
				go d.checkGone(ctx, s)
			}
		}
		d.mu.Unlock()
	}
}

// check asks what a quiet agent is really doing: an interrupt does not run the stop hook, and
// a long command looks like silence.
func (d *Daemon) check(ctx context.Context, s *session) {
	d.mu.Lock()
	conn, target, was := s.connector(d), s.target, s.active
	d.mu.Unlock()
	state, err := conn.State(ctx, target)
	d.mu.Lock()
	s.waking = false
	stale := s.active != was // a hook ran meanwhile and knows better
	d.mu.Unlock()
	switch {
	case errors.Is(err, ErrGone) && !stale:
		d.gone(ctx, s, err)
	case err == nil && !stale:
		d.setState(ctx, s, state)
	}
}

// checkGone asks only whether an idle agent's session still exists. It does not report the
// state, so an idle agent's last activity stays as it was.
func (d *Daemon) checkGone(ctx context.Context, s *session) {
	d.mu.Lock()
	conn, target, was := s.connector(d), s.target, s.active
	d.mu.Unlock()
	_, err := conn.State(ctx, target)
	d.mu.Lock()
	s.waking = false
	stale := s.active != was
	d.mu.Unlock()
	if errors.Is(err, ErrGone) && !stale {
		d.gone(ctx, s, err)
	}
}

// gone ends an agent whose session no longer exists: the server puts its tasks back to todo
// and takes it off the team.
func (d *Daemon) gone(ctx context.Context, s *session, why error) {
	d.mu.Lock()
	name := s.name
	if name != "" {
		s.dormantLocked()
		s.prevName = "" // nothing can reach it any more
	}
	d.mu.Unlock()
	if name != "" {
		d.Logf("%s ended: %v", name, why)
		d.report(ctx, s, model.TeamEvent{Agent: name, Gone: why.Error(), Quiet: true})
	}
}

var (
	errSettling  = errors.New("the turn is still ending")
	errAgentBusy = errors.New("the agent is busy")
)

// wake starts a new turn for an idle agent with everything waiting for it.
func (d *Daemon) wake(ctx context.Context, s *session) {
	err := d.tryWake(ctx, s)
	d.mu.Lock()
	s.waking = false
	s.nextWake = time.Now()
	var wakeErr, name string
	switch {
	case err == nil:
		s.lastWakeErr = ""
	case errors.Is(err, errSettling):
		s.nextWake = time.Now().Add(2 * time.Second)
	case errors.Is(err, errAgentBusy):
	case errors.Is(err, ErrGone):
		d.mu.Unlock()
		d.gone(ctx, s, err)
		return
	default:
		if ctx.Err() == nil {
			s.nextWake = time.Now().Add(wakeRetry)
			d.Logf("cannot wake %s: %v", s.name, err)
			if msg := err.Error(); msg != s.lastWakeErr {
				s.lastWakeErr = msg
				wakeErr, name = msg, s.name
			}
		}
	}
	d.mu.Unlock()
	if wakeErr != "" && name != "" {
		d.report(ctx, s, model.TeamEvent{Agent: name, WakeError: wakeErr, Quiet: true})
	}
}

func (d *Daemon) tryWake(ctx context.Context, s *session) error {
	d.syncRead(ctx, s, 5*time.Second)
	d.mu.Lock()
	conn, target, name, was := s.connector(d), s.target, s.name, s.active
	role := wakeRole(s.inbox, model.TeamMessage.Wakes)
	d.mu.Unlock()
	if role == "" {
		return nil
	}
	state, err := conn.State(ctx, target)
	if err != nil {
		return err
	}
	if state == model.AgentBusy && time.Since(was) < settling {
		return errSettling
	}
	if state != model.AgentIdle {
		d.setState(ctx, s, state)
		if state == model.AgentBusy {
			return errAgentBusy
		}
		if role != "user" {
			return fmt.Errorf("it is %s", state)
		}
	}
	if !d.allowWake(ctx, name, role, 10*time.Second) {
		return errors.New("waking is paused, or the agent is interrupted or rate limited")
	}
	d.mu.Lock()
	if s.active != was {
		d.mu.Unlock()
		return nil // it started by itself, so its hooks deliver the messages
	}
	text, undo := d.takeLocked(ctx, s)
	d.mu.Unlock()
	if text == "" {
		return nil
	}
	err = conn.Deliver(ctx, target, fmt.Sprintf("Sent by ptm-link to wake agent %s. The user did not write this, except where a message says it is from the user.\n\n%s", name, text))
	undo(err == nil)
	if err != nil {
		return err
	}
	d.Logf("woke %s", name)
	d.mu.Lock()
	s.active = time.Now()
	d.mu.Unlock()
	d.setState(ctx, s, model.AgentBusy)
	return nil
}

func (d *Daemon) status() any {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := []string{}
	for k, s := range d.sessions {
		out = append(out, fmt.Sprintf("%s %s %s %s (%d waiting)", s.project, s.name, s.state, k, len(s.inbox)))
	}
	slices.Sort(out)
	st := map[string]any{"connected": d.online, "server": d.Client.Server, "machine": d.Machine, "agents": out, "updates": d.Update != nil, "dispatch": !d.NoDispatch}
	if d.Update != nil {
		st["build"] = short(d.Update.Build())
	}
	return st
}

// agentPID finds the ancestor of pid whose program is named name, or 0.
func agentPID(pid int, name string) int {
	out, err := exec.Command("ps", "-axo", "pid=,ppid=,comm=").Output()
	if err != nil {
		return 0
	}
	parent, comm := map[int]int{}, map[int]string{}
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.Fields(l); len(f) >= 3 {
			p, _ := strconv.Atoi(f[0])
			parent[p], _ = strconv.Atoi(f[1])
			comm[p] = filepath.Base(strings.Join(f[2:], " "))
		}
	}
	for ; pid > 1; pid = parent[pid] {
		if comm[pid] == name {
			return pid
		}
	}
	return 0
}

// outdatedAgentsFile names the agent instructions file in root whose ptm section predates
// agent teams (it never mentions the team guide), or "".
func outdatedAgentsFile(root string) string {
	if root == "" {
		return ""
	}
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || len(b) > 1<<20 {
			continue
		}
		if text := string(b); strings.Contains(text, "## Project Task Tracking (ptm)") {
			if !strings.Contains(text, `topic: "team"`) {
				return name
			}
			return ""
		}
	}
	return ""
}

func (d *Daemon) gitEngine() *linkgit.Engine {
	if d != nil && d.Git != nil {
		return d.Git
	}
	return linkgit.New()
}

func canonicalRoot(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

func (d *Daemon) sessionByAgentLocked(agent string) *session {
	if agent == "" {
		return nil
	}
	for _, s := range d.sessions {
		if s.name == agent {
			return s
		}
	}
	return nil
}

// SessionEditedFiles returns the repo-relative paths edited by agent in worktree
// during this session, falling back to non-exclusive files synced from the server.
func (d *Daemon) SessionEditedFiles(agent, worktree string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.sessionByAgentLocked(agent)
	key := canonicalRoot(worktree)
	if key == "" && s != nil {
		key = canonicalRoot(s.root)
	}
	if s != nil && key != "" && len(s.edited[key]) > 0 {
		out := make([]string, 0, len(s.edited[key]))
		for p := range s.edited[key] {
			out = append(out, p)
		}
		sort.Strings(out)
		return out
	}
	if agent == "" {
		return nil
	}
	seen := map[string]struct{}{}
	for _, a := range d.agents {
		if a.Name != agent {
			continue
		}
		if key != "" && a.Worktree != "" && canonicalRoot(a.Worktree) != key {
			continue
		}
		for _, f := range a.Files {
			// Skip exclusive holds so directory claims cannot broaden commit scope.
			if f.Exclusive || f.Path == "" {
				continue
			}
			seen[f.Path] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// ClearEditedFiles clears recorded session edits for agent in worktree.
// An empty paths slice clears all recorded edits for that worktree.
func (d *Daemon) ClearEditedFiles(agent, worktree string, paths []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.sessionByAgentLocked(agent)
	if s == nil || s.edited == nil {
		return
	}
	key := canonicalRoot(worktree)
	if key == "" {
		key = canonicalRoot(s.root)
	}
	if key == "" {
		return
	}
	if len(paths) == 0 {
		delete(s.edited, key)
		return
	}
	m := s.edited[key]
	if m == nil {
		return
	}
	for _, p := range paths {
		delete(m, p)
		if cleaned := model.CleanPath(p); cleaned != "" {
			delete(m, cleaned)
		}
	}
	if len(m) == 0 {
		delete(s.edited, key)
	}
}

// GitPrepareWorktree prepares or binds a task worktree for agent and updates its tracked checkout.
func (d *Daemon) GitPrepareWorktree(ctx context.Context, agent string, opts linkgit.PrepareWorktreeOptions) (*linkgit.WorktreeResult, error) {
	d.mu.Lock()
	s := d.sessionByAgentLocked(agent)
	if opts.RepoDir == "" && s != nil {
		if s.root != "" {
			opts.RepoDir = s.root
		} else {
			opts.RepoDir = s.repo
		}
	}
	d.mu.Unlock()

	res, err := d.gitEngine().PrepareWorktree(ctx, opts)
	if err != nil {
		return nil, err
	}

	var joinReq *model.JoinRequest
	d.mu.Lock()
	if s := d.sessionByAgentLocked(agent); s != nil {
		s.root = res.WorktreePath
		s.repo = res.MainRoot
		s.target.Dir = res.WorktreePath
		if strings.TrimSpace(d.Client.Server) != "" && s.key != "" {
			joinReq = &model.JoinRequest{Project: s.project, SessionKey: s.key, Worktree: res.WorktreePath}
		}
	}
	d.mu.Unlock()
	if joinReq != nil {
		_ = d.Client.call(ctx, "/v1/team/join", 10*time.Second, *joinReq, &model.Agent{})
	}
	return res, nil
}

// GitCommit makes a safe checkpoint commit for agent, defaulting AgentFiles to session-edited files.
func (d *Daemon) GitCommit(ctx context.Context, agent string, opts linkgit.CommitOptions) (*linkgit.CommitResult, error) {
	d.mu.Lock()
	if s := d.sessionByAgentLocked(agent); s != nil && opts.WorktreeDir == "" {
		opts.WorktreeDir = s.root
	}
	d.mu.Unlock()

	if len(opts.Files) == 0 && len(opts.AgentFiles) == 0 && agent != "" {
		opts.AgentFiles = d.SessionEditedFiles(agent, opts.WorktreeDir)
	}

	res, err := d.gitEngine().Commit(ctx, opts)
	if err != nil {
		return nil, err
	}
	if agent != "" {
		d.ClearEditedFiles(agent, res.WorktreePath, res.Files)
	}
	return res, nil
}

// GitStatus returns working-tree status for dir or the agent's current worktree.
func (d *Daemon) GitStatus(ctx context.Context, agent, dir string) (*linkgit.TreeStatus, error) {
	if strings.TrimSpace(dir) == "" && agent != "" {
		d.mu.Lock()
		if s := d.sessionByAgentLocked(agent); s != nil {
			dir = s.root
		}
		d.mu.Unlock()
	}
	return d.gitEngine().Status(ctx, dir)
}

// GitTeardown removes a task worktree/branch for agent and resets session tracking if its checkout moved.
func (d *Daemon) GitTeardown(ctx context.Context, agent string, opts linkgit.TeardownOptions) (*linkgit.TeardownResult, error) {
	d.mu.Lock()
	if s := d.sessionByAgentLocked(agent); s != nil {
		if opts.RepoDir == "" {
			if s.repo != "" {
				opts.RepoDir = s.repo
			} else {
				opts.RepoDir = s.root
			}
		}
		if opts.WorktreePath == "" && opts.Branch == "" && s.root != "" && s.repo != "" && canonicalRoot(s.root) != canonicalRoot(s.repo) {
			opts.WorktreePath = s.root
		}
	}
	d.mu.Unlock()

	res, err := d.gitEngine().Teardown(ctx, opts)
	if err != nil {
		return nil, err
	}

	if !res.UnmanagedSkipped && res.WorktreeRemoved {
		d.afterWorktreeRemoved(ctx, agent, res)
	}
	return res, nil
}

func (d *Daemon) prepareMergeOptions(
	ctx context.Context,
	agent string,
	branch string,
	skipVerify bool,
	optAgent *string,
	worktreeDir *string,
	taskKey *string,
	turnClient *linkgit.MergeTurnClient,
	taskLookup *linkgit.TaskContextClient,
	verifyFn *linkgit.VerifyFunc,
) {
	if strings.TrimSpace(*optAgent) == "" {
		*optAgent = agent
	}
	d.mu.Lock()
	if s := d.sessionByAgentLocked(agent); s != nil && *worktreeDir == "" {
		if s.root != "" {
			*worktreeDir = s.root
		} else {
			*worktreeDir = s.repo
		}
	}
	d.mu.Unlock()

	*taskKey = d.resolveTaskKeyForMerge(ctx, agent, *worktreeDir, branch, *taskKey)
	if strings.TrimSpace(d.Client.Server) != "" {
		if *turnClient == nil && strings.TrimSpace(*optAgent) != "" {
			*turnClient = daemonTurnClient{client: d.Client}
		}
		if *taskLookup == nil {
			*taskLookup = daemonTaskLookup{client: d.Client}
		}
		if !skipVerify && *verifyFn == nil {
			tk := *taskKey
			*verifyFn = func(vCtx context.Context, dir, baseSHA string) (*linkgit.VerifyOutcome, error) {
				return d.verifyForMerge(vCtx, tk, dir, baseSHA)
			}
		}
	}
}

// GitMerge merges agent's task branch into its recorded parent branch, runs verify,
// non-force pushes with retry, fast-forwards parent, reports merge_done, and cleans up.
func (d *Daemon) GitMerge(ctx context.Context, agent string, opts linkgit.MergeOptions) (*linkgit.MergeResult, error) {
	d.prepareMergeOptions(ctx, agent, opts.Branch, opts.SkipVerify,
		&opts.Agent, &opts.WorktreeDir, &opts.TaskKey, &opts.TurnClient, &opts.TaskLookup, &opts.Verify)

	res, err := d.gitEngine().Merge(ctx, opts)
	if err != nil {
		return nil, err
	}
	if res.Status == linkgit.MergeStatusMerged && res.Teardown != nil && !res.Teardown.UnmanagedSkipped && res.Teardown.WorktreeRemoved {
		d.afterWorktreeRemoved(ctx, agent, res.Teardown)
	}
	return res, nil
}

// GitLand lands a done parent task's integration branch in its own parent branch (PTM-533).
// It takes no merge turn: the agent that finished the last child may already have left the
// team, and the non-force push retry keeps a concurrent merge safe. The verify gate is the
// parent task's (the server folds in its descendants' verify_cmds).
func (d *Daemon) GitLand(ctx context.Context, p model.GitLandPayload) (*linkgit.MergeResult, error) {
	dir := strings.TrimSpace(p.RepoDir)
	if dir == "" || !dirExists(dir) {
		if s := d.sessionCheckout(p.Agent); s != "" {
			dir = s
		}
	}
	opts := linkgit.LandOptions{RepoDir: dir, TaskKey: p.TaskKey, Branch: p.Branch, Ancestors: p.Ancestors, BaseBranch: p.BaseBranch,
		Remote: p.Remote, Agent: p.Agent, SkipVerify: p.SkipVerify, Strategy: p.Strategy, PRTitle: p.PRTitle, PRBody: p.PRBody}
	if strings.TrimSpace(d.Client.Server) != "" {
		opts.TaskLookup = daemonTaskLookup{client: d.Client}
		if !p.SkipVerify {
			tk := p.TaskKey
			opts.Verify = func(vCtx context.Context, wd, baseSHA string) (*linkgit.VerifyOutcome, error) {
				return d.verifyForMerge(vCtx, tk, wd, baseSHA)
			}
		}
	}
	return d.gitEngine().Land(ctx, opts)
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// GitResumeMerge resolves/aborts a paused conflict merge and runs the rest of the merge pipeline.
func (d *Daemon) GitResumeMerge(ctx context.Context, agent string, opts linkgit.ResumeMergeOptions) (*linkgit.MergeResult, error) {
	d.prepareMergeOptions(ctx, agent, opts.Branch, opts.SkipVerify,
		&opts.Agent, &opts.WorktreeDir, &opts.TaskKey, &opts.TurnClient, &opts.TaskLookup, &opts.Verify)

	res, err := d.gitEngine().ResumeMerge(ctx, opts)
	if err != nil {
		return nil, err
	}
	if res.Status == linkgit.MergeStatusMerged && res.Teardown != nil && !res.Teardown.UnmanagedSkipped && res.Teardown.WorktreeRemoved {
		d.afterWorktreeRemoved(ctx, agent, res.Teardown)
	}
	return res, nil
}

func (d *Daemon) afterWorktreeRemoved(ctx context.Context, agent string, res *linkgit.TeardownResult) {
	if res == nil {
		return
	}
	if agent != "" {
		d.ClearEditedFiles(agent, res.WorktreePath, nil)
	}
	var joinReq *model.JoinRequest
	d.mu.Lock()
	if s := d.sessionByAgentLocked(agent); s != nil && canonicalRoot(s.root) == canonicalRoot(res.WorktreePath) {
		s.root = res.MainRoot
		s.target.Dir = res.MainRoot
		if strings.TrimSpace(d.Client.Server) != "" && s.key != "" {
			joinReq = &model.JoinRequest{Project: s.project, SessionKey: s.key, Worktree: res.MainRoot}
		}
	}
	d.mu.Unlock()
	if joinReq != nil {
		_ = d.Client.call(ctx, "/v1/team/join", 10*time.Second, *joinReq, &model.Agent{})
	}
}

// resolveTaskKeyForMerge returns the task a merge is for: the one the caller named, else the one
// recorded for the branch or worktree, else the only task the agent holds.
func (d *Daemon) resolveTaskKeyForMerge(ctx context.Context, agent, worktreeDir, branch, explicit string) string {
	if k := strings.TrimSpace(explicit); k != "" {
		return k
	}
	if k := d.recordedTask(ctx, worktreeDir, branch); k != "" {
		return k
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, a := range d.agents {
		if a.Name == agent && len(a.Tasks) == 1 {
			return a.Tasks[0].Key
		}
	}
	return ""
}

// recordedTask returns the task that branch (or, without one, the worktree) was created for, or "".
func (d *Daemon) recordedTask(ctx context.Context, worktreeDir, branch string) string {
	if strings.TrimSpace(worktreeDir) == "" {
		return ""
	}
	eng := d.gitEngine()
	var rec *linkgit.BranchRecord
	var err error
	if strings.TrimSpace(branch) != "" {
		rec, err = eng.GetBranchRecord(ctx, worktreeDir, branch)
	} else {
		rec, err = eng.FindBranchRecordByWorktree(ctx, worktreeDir, worktreeDir)
	}
	if err != nil || rec == nil {
		return ""
	}
	return rec.TaskKey
}

// dropWrongGuess replaces the task ptm guessed for a merge (the one the agent holds) when the
// branch was recorded for another. The guessed task's branch chain goes with it. A pull request
// already has the guessed task's text, and that task would wait on it, so opensPR refuses.
func (d *Daemon) dropWrongGuess(ctx context.Context, agent, worktreeDir, branch string, opensPR bool, taskKey *string, ancestors *[]model.BranchAncestor, baseBranch *string) error {
	if strings.TrimSpace(worktreeDir) == "" {
		worktreeDir = d.sessionCheckout(agent)
	}
	recorded := d.recordedTask(ctx, worktreeDir, branch)
	if recorded == "" || strings.EqualFold(recorded, *taskKey) {
		return nil
	}
	if opensPR {
		return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("this branch belongs to %s, not to %s, which you hold", recorded, *taskKey),
			fmt.Sprintf("Pass the task the pull request is for: task: %q.", recorded))
	}
	*taskKey, *ancestors, *baseBranch = recorded, nil, ""
	return nil
}

func (d *Daemon) verifyForMerge(ctx context.Context, taskKey, dir, baseSHA string) (*linkgit.VerifyOutcome, error) {
	if strings.TrimSpace(taskKey) == "" || strings.TrimSpace(d.Client.Server) == "" {
		return nil, nil
	}
	spec, err := d.Client.VerifySpec(ctx, taskKey)
	if err != nil {
		return nil, err
	}
	res := linkverify.Run(ctx, linkverify.Spec{
		TaskKey:  spec.Key,
		Dir:      dir,
		Commands: spec.VerifyCmds,
		FileRefs: spec.FileRefs,
		Policy:   string(spec.FileScopePolicy),
		Base:     baseSHA,
	}, linkverify.ShellExec, d.gitEngine())
	if res.Ran() {
		// A recheck: a dispatched run was already verified by verify.run, and counting this
		// one too would leave no merged run first-pass in calibration (PTM-439).
		_, _ = d.Client.ReportVerifyRecheck(ctx, spec.Key, res.Passed)
	}
	out := &linkgit.VerifyOutcome{
		Status:     res.Status,
		Passed:     res.Passed,
		Summary:    strings.TrimSpace(res.Text()),
		OutOfScope: res.Scope.OutOfScope,
		DurationMs: res.DurationMs,
	}
	for _, c := range res.Commands {
		if c.Status != linkverify.StatusPassed && c.Status != linkverify.StatusSkipped {
			out.FailedCmd = c.Cmd
			out.Excerpt = c.Excerpt
			break
		}
	}
	return out, nil
}

type daemonTurnClient struct {
	client Client
}

func (c daemonTurnClient) MergeStart(ctx context.Context, agent, branch string) (linkgit.MergeTurnResult, error) {
	r, err := c.client.MergeStart(ctx, agent, branch)
	if err != nil {
		return linkgit.MergeTurnResult{}, err
	}
	return linkgit.MergeTurnResult{
		YourTurn: r.YourTurn,
		Branch:   r.Branch,
		Ahead:    r.Ahead,
		Expired:  r.Expired,
	}, nil
}

func (c daemonTurnClient) MergeDone(ctx context.Context, info linkgit.MergeDoneInfo) error {
	return c.client.MergeDone(ctx, model.MergeDoneRequest{
		Agent:  info.Agent,
		Branch: info.Branch,
		Commit: info.Commit,
		Task:   info.Task,
		Files:  info.Files,
		GaveUp: info.GaveUp,
	})
}

type daemonTaskLookup struct {
	client Client
}

func (l daemonTaskLookup) TaskResolutions(ctx context.Context, keys []string) (map[string]linkgit.TaskResolutionInfo, error) {
	r, err := l.client.TaskResolutions(ctx, keys)
	if err != nil {
		return nil, err
	}
	out := make(map[string]linkgit.TaskResolutionInfo, len(r.Tasks))
	for _, t := range r.Tasks {
		out[t.Key] = linkgit.TaskResolutionInfo{
			Key:        t.Key,
			Title:      t.Title,
			Status:     string(t.Status),
			Resolution: t.Resolution,
		}
	}
	return out, nil
}
