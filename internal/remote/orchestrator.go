package remote

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"ptm/internal/landing"
	"ptm/internal/orchstore"
	"strconv"
	"strings"
	"sync"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// The server drives the dispatch orchestrator (PTM-370). dispatch.Orchestrator keeps its state
// in dispatch_runs and is told what happened; this App, which serves both /mcp and the
// ptm-link team stream (so RunLinkCommand, worker ptm_finish calls and ptm-link hooks all land
// in one process), tells it:
//
//   - a dispatched worker's ptm_finish            → WorkerFinished
//   - a dispatched session's turn ending without   → WorkerFinished (done): ptm verifies the
//     ptm_finish (ptm-link's Stop hook, idle)        worktree independently, so the verify
//     commands and file scope decide, not the
//     worker's say-so
//   - a dispatched session hitting a rate limit   → RateLimited
//   - a ptm-link stream connecting                → Reconnected
//   - a ticker (Config.DispatchTick)              → Tick (approvals, merge turns, paused runs,
//     offline and orphaned machines, and scripts and OpenAI-compatible workers, which run
//     inside ptm-link with no hooks: Tick asks ptm-link about them with runner.inspect)
//
// Events run in the background, one at a time per run, so the hook or tool call that reported
// them returns at once; Tick and Reconnected run one at a time per user, and take the same
// per-run lock (Orchestrator.LockRun) for each run they handle, so a sweep and an event never
// change one run at once (PTM-446). ptm serve (the web UI)
// is another process and does none of this: what it writes (an approval resolved, say) reaches
// the orchestrator through the database on the next tick.

// DefaultDispatchTick is how often the server advances runs that wait on time or the user.
const DefaultDispatchTick = 15 * time.Second

// DefaultRecalibrateEvery is how often the server looks for new evidence to recalibrate from.
const DefaultRecalibrateEvery = 5 * time.Minute

// dispatcher is the App's orchestration state.
type dispatcher struct {
	once    sync.Once
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started time.Time

	mu       sync.Mutex
	runLocks map[int64]*runLock
	sweeping map[int64]bool // users whose Tick or Reconnected is running
	// gone is when each machine's last ptm-link stream closed. machine_capabilities keeps it
	// across restarts (loadGone, saveGone).
	gone map[linkMachine]time.Time
	// goneSave makes saveGone store one machine's state at a time.
	goneSave sync.Mutex
	// taskLocks serialize starting a task: a dispatch request and auto-dispatch may race.
	taskLocks map[string]*runLock
	// landers has one Lander per user, shared by every request and tick (lander).
	landers map[int64]*landing.Lander
}

type runLock struct {
	mu   sync.Mutex
	refs int
}

func (a *App) disp() *dispatcher {
	d := &a.dispatch
	d.once.Do(func() {
		d.ctx, d.cancel = context.WithCancel(context.Background())
		d.started = time.Now().UTC()
		d.runLocks = map[int64]*runLock{}
		d.sweeping = map[int64]bool{}
		d.gone = map[linkMachine]time.Time{}
		d.taskLocks = map[string]*runLock{}
		d.landers = map[int64]*landing.Lander{}
	})
	return d
}

// lockTask holds user's task until the returned func is called (Orchestrator.LockTask).
func (a *App) lockTask(user int64, project, task string) func() {
	d := a.disp()
	key := strconv.FormatInt(user, 10) + "/" + strings.ToUpper(strings.TrimSpace(project)) + "/" + strings.ToUpper(strings.TrimSpace(task))
	d.mu.Lock()
	l := d.taskLocks[key]
	if l == nil {
		l = &runLock{}
		d.taskLocks[key] = l
	}
	l.refs++
	d.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		d.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(d.taskLocks, key)
		}
		d.mu.Unlock()
	}
}

// stopDispatch stops the background work and waits for it; Close calls it before it closes
// the database.
func (a *App) stopDispatch() {
	d := a.disp()
	d.mu.Lock()
	d.cancel()
	d.mu.Unlock()
	d.wg.Wait()
}

// orchestrator builds the orchestrator for one user. It holds no state of its own.
func (a *App) orchestrator(user int64) *dispatch.Orchestrator {
	st := store.ForUser(a.conn, user)
	st.SetWaitChecker(a.waitChecker(user))
	lander := a.lander(user)
	st.SetAfterWaitDone(a.landAfterWait(st, lander, user))
	return &dispatch.Orchestrator{
		Store: orchestratorStore{Store: orchstore.Store{S: st}, lander: lander},
		Link: dispatch.LinkFunc(func(ctx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
			return a.RunLinkCommand(ctx, user, machine, cmd)
		}),
		Dossier:        st.GetContext,
		Online:         func(machine string) (bool, time.Time) { return a.machineOnline(user, machine) },
		LockTask:       func(project, task string) func() { return a.lockTask(user, project, task) },
		LockRun:        a.lockRun,
		ReconnectGrace: a.cfg.ReconnectGrace,
		OrphanAfter:    a.cfg.OrphanAfter,
		WorkerToken: func(ctx context.Context, run model.DispatchRun) (model.WorkerMCP, error) {
			return a.mintRunWorkerToken(ctx, user, run)
		},
	}
}

// mintRunWorkerToken issues a worker token for run, acting as the run's agent and bound to the
// run, so it stops working when the run ends (PTM-494). It lives no longer than the longest a
// worker token may.
func (a *App) mintRunWorkerToken(ctx context.Context, user int64, run model.DispatchRun) (model.WorkerMCP, error) {
	u, err := a.accounts.UserByID(ctx, user)
	if err != nil {
		return model.WorkerMCP{}, err
	}
	tok, err := a.accounts.CreateWorkerToken(ctx, u, store.WorkerTokenInput{TaskKey: run.TaskKey, Agent: run.AgentName,
		RunID: run.ID, Name: fmt.Sprintf("dispatch run %d", run.ID), TTL: store.MaxWorkerTokenTTL})
	if err != nil {
		return model.WorkerMCP{}, err
	}
	return model.WorkerMCP{Token: tok.Token,
		Path: "/mcp?worker=" + url.QueryEscape(tok.WorkerTask) + "&agent=" + url.QueryEscape(tok.WorkerAgent)}, nil
}

// Dispatch routes and starts one task for user: the entry point for the dispatch API (PTM-298).
func (a *App) Dispatch(ctx context.Context, user int64, req dispatch.Request) (model.DispatchRun, error) {
	return a.orchestrator(user).Dispatch(ctx, req)
}

// machineOnline reports whether a ptm-link stream of user's is open from machine, and if not,
// since when it has been gone (the server's start if it has not connected since).
func (a *App) machineOnline(user int64, machine string) (bool, time.Time) {
	if a.machineLinked(user, machine) {
		return true, time.Time{}
	}
	d := a.disp()
	d.mu.Lock()
	defer d.mu.Unlock()
	if t, ok := d.gone[linkMachine{user, strings.TrimSpace(machine)}]; ok {
		return false, t
	}
	return false, d.started
}

// linkChanged records a machine's first stream opening or its last one closing.
func (a *App) linkChanged(user int64, machine string, connected bool) {
	d := a.disp()
	mk := linkMachine{user, strings.TrimSpace(machine)}
	d.mu.Lock()
	if connected {
		delete(d.gone, mk)
	} else {
		d.gone[mk] = time.Now().UTC()
	}
	d.mu.Unlock()
	a.background(user, "store the connection of "+mk.machine, func(ctx context.Context, _ *dispatch.Orchestrator) error {
		return a.saveGone(ctx, mk)
	}, nil, nil)
	if connected {
		a.sweep(user, true, "reconnect "+mk.machine, func(ctx context.Context, o *dispatch.Orchestrator) error {
			return o.Reconnected(ctx, mk.machine)
		})
	}
}

// saveGone stores when mk left, as it is now: streams may open and close faster than this runs,
// and whichever call comes last stores the latest state.
func (a *App) saveGone(ctx context.Context, mk linkMachine) error {
	d := a.disp()
	d.goneSave.Lock()
	defer d.goneSave.Unlock()
	d.mu.Lock()
	t, ok := d.gone[mk]
	d.mu.Unlock()
	at := ""
	if ok {
		at = t.Format(time.RFC3339Nano)
	}
	return store.ForUser(a.conn, mk.user).SetMachineDisconnected(ctx, mk.machine, at)
}

// loadGone reads when each machine that is away left, as an earlier server stored it.
func (a *App) loadGone(ctx context.Context) error {
	rows, err := a.conn.QueryContext(ctx, `SELECT owner_id, machine, disconnected_at FROM machine_capabilities WHERE disconnected_at != ''`)
	if err != nil {
		return err
	}
	defer rows.Close()
	d := a.disp()
	d.mu.Lock()
	defer d.mu.Unlock()
	for rows.Next() {
		var mk linkMachine
		var at string
		if err := rows.Scan(&mk.user, &mk.machine, &at); err != nil {
			return err
		}
		if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
			d.gone[mk] = t
		}
	}
	return rows.Err()
}

// background runs f with the user's orchestrator, logging what fails.
func (a *App) background(user int64, what string, f func(context.Context, *dispatch.Orchestrator) error, before, after func()) {
	d := a.disp()
	// Under the lock stopDispatch cancels with, so nothing is added once it waits.
	d.mu.Lock()
	if d.ctx.Err() != nil {
		d.mu.Unlock()
		return
	}
	d.wg.Add(1)
	d.mu.Unlock()
	go func() {
		defer d.wg.Done()
		if before != nil {
			before()
		}
		if after != nil {
			defer after()
		}
		if d.ctx.Err() != nil {
			return
		}
		if err := f(d.ctx, a.orchestrator(user)); err != nil && d.ctx.Err() == nil {
			a.logf("dispatch %s: %v", what, err)
		}
	}()
}

// lockRun holds a run until the returned func is called: runEvent holds it for each event, and
// Tick and Reconnected for each run they handle (Orchestrator.LockRun). Run IDs are unique
// across users, so one map serves them all.
func (a *App) lockRun(runID int64) func() {
	l := a.runLockRef(runID)
	l.mu.Lock()
	return func() { a.runUnlock(runID, l) }
}

// runLockRef returns run's lock with a reference taken, so it stays in the map until released.
func (a *App) runLockRef(runID int64) *runLock {
	d := a.disp()
	d.mu.Lock()
	defer d.mu.Unlock()
	l := d.runLocks[runID]
	if l == nil {
		l = &runLock{}
		d.runLocks[runID] = l
	}
	l.refs++
	return l
}

// runUnlock releases a lock and the reference runLockRef took.
func (a *App) runUnlock(runID int64, l *runLock) {
	d := a.disp()
	l.mu.Unlock()
	d.mu.Lock()
	if l.refs--; l.refs == 0 {
		delete(d.runLocks, runID)
	}
	d.mu.Unlock()
}

// runEvent handles one event for a run in the background, after any earlier event for it.
func (a *App) runEvent(user, runID int64, what string, f func(context.Context, *dispatch.Orchestrator) error) {
	l := a.runLockRef(runID)
	held := func(ctx context.Context, o *dispatch.Orchestrator) error {
		return f(dispatch.HoldingRun(ctx, runID), o)
	}
	a.background(user, what, held, l.mu.Lock, func() { a.runUnlock(runID, l) })
}

// sweep runs Tick or Reconnected for user in the background, one at a time; a tick that finds
// one running is skipped (wait false), a reconnect waits its turn.
func (a *App) sweep(user int64, wait bool, what string, f func(context.Context, *dispatch.Orchestrator) error) {
	d := a.disp()
	acquire := func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.sweeping[user] {
			return false
		}
		d.sweeping[user] = true
		return true
	}
	held := false
	release := func() {
		if !held {
			return
		}
		d.mu.Lock()
		delete(d.sweeping, user)
		d.mu.Unlock()
	}
	if !wait {
		if held = acquire(); !held {
			return
		}
		a.background(user, what, f, nil, release)
		return
	}
	a.background(user, what, f, func() {
		for !held {
			if held = acquire(); held {
				return
			}
			select {
			case <-d.ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}, release)
}

// orchestratorStore wraps orchstore.Store so completing a run's task lands the parents
// that closed with it.
type orchestratorStore struct {
	orchstore.Store
	lander *landing.Lander
}

// Complete completes a dispatched run's task, then lands the integration branches of the
// parents that closed with it, from the run's machine (PTM-533).
func (s orchestratorStore) Complete(ctx context.Context, project, task, agent, resolution string) error {
	machine := ""
	if ag, err := s.S.GetAgent(ctx, agent); err == nil {
		machine = ag.Machine
	}
	if err := s.Store.Complete(ctx, project, task, agent, resolution); err != nil {
		return err
	}
	if s.lander != nil && machine != "" {
		repo := ""
		if p, err := s.S.GetProject(ctx, project); err == nil {
			repo = p.RootPath
		}
		s.lander.Go(landing.Request{Project: project, Task: task, Machine: machine, Agent: agent, RepoDir: repo})
	}
	return nil
}

// landAfterWait lands the parents a task closed when its wait cleared, such as a child
// whose pull request merged (PTM-534), from the first of user's connected machines.
func (a *App) landAfterWait(st *store.Store, l *landing.Lander, user int64) func(project, task string) {
	return func(project, task string) {
		machines := a.linkedMachines(user)
		if len(machines) == 0 {
			return
		}
		repo := ""
		if p, err := st.GetProject(context.Background(), project); err == nil {
			repo = p.RootPath
		}
		l.Go(landing.Request{Project: project, Task: task, Machine: machines[0], RepoDir: repo})
	}
}

// lander returns the one Lander that lands done parents' integration branches for user, through
// ptm-link (PTM-533). Its work ends when the App closes.
func (a *App) lander(user int64) *landing.Lander {
	d := a.disp()
	d.mu.Lock()
	defer d.mu.Unlock()
	if l := d.landers[user]; l != nil {
		return l
	}
	l := &landing.Lander{Store: store.ForUser(a.conn, user), Logf: a.logf,
		Run: func(ctx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
			if cmd.TimeoutSec <= 0 {
				cmd.TimeoutSec = maxLinkCmdTimeoutSec // a land runs the whole verify gate
			}
			return a.RunLinkCommand(ctx, user, machine, cmd)
		},
		Spawn: func(f func(context.Context)) {
			a.background(user, "landing", func(ctx context.Context, _ *dispatch.Orchestrator) error {
				f(ctx)
				return nil
			}, nil, nil)
		}}
	d.landers[user] = l
	return l
}

// workerFinished is mcp.Options.WorkerFinished: a dispatched worker called ptm_finish.
func (a *App) workerFinished(user, runID int64, rep model.WorkerReport) {
	rep.InTurn = true
	a.runEvent(user, runID, "worker finished", func(ctx context.Context, o *dispatch.Orchestrator) error {
		_, err := o.WorkerFinished(ctx, runID, rep)
		return err
	})
}

// agentEvent passes on what ptm-link reported about a dispatched session's agent: a rate limit
// fails the run over, and a turn that ended without ptm_finish counts as the worker finishing.
func (a *App) agentEvent(ctx context.Context, user int64, st *store.Store, ev model.TeamEvent) {
	if ev.State != model.AgentRateLimited && ev.State != model.AgentIdle {
		return
	}
	disp, err := st.AgentDispatch(ctx, ev.Agent)
	if err != nil || disp == nil {
		return
	}
	runID := disp.RunID
	if ev.State == model.AgentRateLimited {
		note := orDefault(ev.StatusNote, "rate limited")
		a.runEvent(user, runID, "rate limited", func(ctx context.Context, o *dispatch.Orchestrator) error {
			_, err := o.RateLimited(ctx, runID, note, ev.ResumeAt)
			return err
		})
		return
	}
	a.runEvent(user, runID, "turn ended", func(ctx context.Context, o *dispatch.Orchestrator) error {
		finished, err := st.TakeFinishedTurn(ctx, runID)
		if err != nil || finished { // finished: ptm_finish already reported this turn
			return err
		}
		_, err = o.TurnEnded(ctx, runID, ev.LastMessage)
		return err
	})
}

// RunDispatch advances every user's waiting runs each Config.DispatchTick, and carries out
// their dispatch requests each Config.DispatchRequestPoll, until ctx ends. Each
// Config.RecalibrateEvery it moves expense tiers and bands to follow newly finished attempts.
func (a *App) RunDispatch(ctx context.Context) {
	every := a.cfg.DispatchTick
	if every <= 0 {
		every = DefaultDispatchTick
	}
	poll := a.cfg.DispatchRequestPoll
	if poll <= 0 {
		poll = DefaultDispatchRequestPoll
	}
	t := time.NewTicker(every)
	defer t.Stop()
	rq := time.NewTicker(poll)
	defer rq.Stop()
	recal := a.cfg.RecalibrateEvery
	if recal <= 0 {
		recal = DefaultRecalibrateEvery
	}
	rc := time.NewTicker(recal)
	defer rc.Stop()
	stop := a.disp().ctx.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-t.C:
			a.tickOnce(ctx)
		case <-rq.C:
			a.drainRequests(ctx)
		case <-rc.C:
			a.recalibrate(ctx)
		}
	}
}

// recalibrate starts the recalibrations that are due, for each user with a finished attempt.
func (a *App) recalibrate(ctx context.Context) {
	users, err := a.userIDs(ctx, `SELECT DISTINCT p.owner_id FROM projects p
		WHERE EXISTS (SELECT 1 FROM task_attempts ta WHERE ta.project_id = p.id AND ta.ended_at IS NOT NULL)`)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			a.logf("recalibrate: %v", err)
		}
		return
	}
	for _, u := range users {
		a.background(u, "recalibration", func(ctx context.Context, _ *dispatch.Orchestrator) error {
			return store.ForUser(a.conn, u).RecalibrateIfDue(ctx)
		}, nil, nil)
	}
}

// tickOnce starts Tick for each user with an active dispatch run.
func (a *App) tickOnce(ctx context.Context) {
	users, err := a.dispatchUsers(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			a.logf("dispatch tick: %v", err)
		}
		return
	}
	for _, u := range users {
		a.sweep(u, false, "tick", func(ctx context.Context, o *dispatch.Orchestrator) error { return o.Tick(ctx) })
	}
}

// dispatchUsers lists the users that have a dispatch run that is not finished, or a live
// project in dispatch mode auto, whose ready tasks Tick starts (PTM-422).
func (a *App) dispatchUsers(ctx context.Context) ([]int64, error) {
	return a.userIDs(ctx, `SELECT owner_id FROM dispatch_runs WHERE state NOT IN (?, ?, ?)
		UNION SELECT d.owner_id FROM dispatch_settings d JOIN projects p ON p.id = d.project_id
		WHERE d.mode = ? AND d.dispatch_paused = 0 AND p.archived = 0`,
		model.RunSucceeded, model.RunFailed, model.RunCancelled, model.DispatchAuto)
}

// userIDs runs a query that selects user ids.
func (a *App) userIDs(ctx context.Context, query string, args ...any) ([]int64, error) {
	rows, err := a.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
