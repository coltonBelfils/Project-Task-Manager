package remote

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/landing"
	"ptm/internal/model"
	"ptm/internal/orchstore"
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
// Events run in the background, so the hook or tool call that reported them returns at once;
// Tick and Reconnected run one at a time per user. The orchestrator itself makes sure that only
// one of them works on a task at a time (dispatch.Locks). ptm serve (the web UI)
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
	sweeping map[int64]bool // users whose Tick or Reconnected is running
	// gone is when each machine's last ptm-link stream closed. machine_capabilities keeps it
	// across restarts (loadGone, saveGone).
	gone map[linkMachine]time.Time
	// goneSave makes saveGone store one machine's state at a time.
	goneSave sync.Mutex
	locks    dispatch.Locks // shared by every orchestrator this App builds
	// landers has one Lander per user, shared by every request and tick (lander).
	landers map[int64]*landing.Lander
}

func (a *App) disp() *dispatcher {
	d := &a.dispatch
	d.once.Do(func() {
		d.ctx, d.cancel = context.WithCancel(context.Background())
		d.started = time.Now().UTC()
		d.sweeping = map[int64]bool{}
		d.gone = map[linkMachine]time.Time{}
		d.landers = map[int64]*landing.Lander{}
	})
	return d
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
		Store: orchstore.Store{S: st},
		Hooks: dispatch.LifecycleHooks{TaskCompleted: landAfterRun(st, lander)},
		Link: dispatch.LinkFunc(func(ctx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
			return a.RunLinkCommand(ctx, user, machine, cmd)
		}),
		Dossier:        st.GetContext,
		Online:         func(machine string) (bool, time.Time) { return a.machineOnline(user, machine) },
		Locks:          &a.disp().locks,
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
		a.landPending(user)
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

// loadGone reads when each machine that is away left, as an earlier server stored it. No machine
// is connected yet: one stored as connected was lost when that server was killed, so it counts as
// away from now on.
func (a *App) loadGone(ctx context.Context) error {
	if _, err := a.conn.ExecContext(ctx, `UPDATE machine_capabilities SET disconnected_at = ? WHERE disconnected_at = ''`,
		a.disp().started.Format(time.RFC3339Nano)); err != nil {
		return err
	}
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

// background runs f with the user's orchestrator, logging what fails. It reports false, and runs
// neither before nor after, when the server is stopping.
func (a *App) background(user int64, what string, f func(context.Context, *dispatch.Orchestrator) error, before, after func()) bool {
	d := a.disp()
	// Under the lock stopDispatch cancels with, so nothing is added once it waits.
	d.mu.Lock()
	if d.ctx.Err() != nil {
		d.mu.Unlock()
		return false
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
	return true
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
		if !a.background(user, what, f, nil, release) {
			release()
		}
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

// landAfterRun lands the parents that closed with a run's task.
func landAfterRun(st *store.Store, l *landing.Lander) func(context.Context, model.DispatchRun) {
	return func(ctx context.Context, run model.DispatchRun) {
		if run.Machine == "" {
			return
		}
		repo := ""
		if p, err := st.GetProject(ctx, run.ProjectKey); err == nil {
			repo = p.RootPath
		}
		l.Go(landing.Request{Project: run.ProjectKey, Task: run.TaskKey, Machine: run.Machine, Agent: run.AgentName, RepoDir: repo})
	}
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

// landRetryAfter is how long a landing that could not be done waits for its next try.
const landRetryAfter = time.Hour

// landPending lands user's done parents whose integration branch has not landed yet: whatever
// closed them, and also after a restart (PTM-913).
func (a *App) landPending(user int64) {
	a.background(user, "pending landings", func(ctx context.Context, _ *dispatch.Orchestrator) error {
		st, l := store.ForUser(a.conn, user), a.lander(user)
		pending, err := st.PendingLandings(ctx, "", true)
		if err != nil {
			return err
		}
		// A parent waits for those below it: their cascade comes to it.
		below := map[string]bool{}
		for _, p := range pending {
			up, err := st.TaskAncestors(ctx, "", p.Task)
			if err != nil {
				return err
			}
			for _, t := range up {
				below[t.Key] = true
			}
		}
		for _, p := range pending {
			if below[p.Task] {
				continue
			}
			if t, err := time.Parse(time.RFC3339Nano, p.TriedAt); err == nil && time.Since(t) < landRetryAfter {
				continue
			}
			l.Go(landing.Request{Project: p.Project, Task: p.Task, Pending: true, TriedAt: p.TriedAt, Machine: p.Machine, RepoDir: p.RepoDir})
		}
		return nil
	}, nil, nil)
}

// landTick starts landPending for each user with a landing to do.
func (a *App) landTick(ctx context.Context) {
	users, err := a.userIDs(ctx, `SELECT DISTINCT p.owner_id FROM integration_branches b JOIN tasks t ON t.id = b.task_id
		JOIN projects p ON p.id = t.project_id WHERE b.pending_since <> ''`)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			a.logf("pending landings: %v", err)
		}
		return
	}
	for _, u := range users {
		a.landPending(u)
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
		Linked: func(machine string) bool { return a.machineLinked(user, machine) },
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
	a.background(user, "worker finished", func(ctx context.Context, o *dispatch.Orchestrator) error {
		_, err := o.WorkerFinished(ctx, runID, rep)
		return err
	}, nil, nil)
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
		a.background(user, "rate limited", func(ctx context.Context, o *dispatch.Orchestrator) error {
			_, err := o.RateLimited(ctx, runID, note, ev.ResumeAt)
			return err
		}, nil, nil)
		return
	}
	a.background(user, "turn ended", func(ctx context.Context, o *dispatch.Orchestrator) error {
		_, err := o.TurnEnded(ctx, runID, ev.LastMessage)
		return err
	}, nil, nil)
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
	var pruned time.Time
	for {
		if now := time.Now(); now.Sub(pruned) >= pruneEvery {
			pruned = now
			a.pruneLinkCommands(ctx, now)
		}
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

// pruneEvery is how often the server drops the text of old link commands. It does so when it
// starts, too.
const pruneEvery = 24 * time.Hour

func (a *App) pruneLinkCommands(ctx context.Context, now time.Time) {
	users, err := a.userIDs(ctx, `SELECT DISTINCT owner_id FROM link_commands`)
	for _, u := range users {
		blanked, deleted, perr := store.ForUser(a.conn, u).PruneLinkCommands(ctx, now)
		if err = errors.Join(err, perr); blanked+deleted > 0 {
			a.logf("link commands: dropped the text of %d and deleted %d old ones", blanked, deleted)
		}
	}
	if err != nil && ctx.Err() == nil {
		a.logf("prune link commands: %v", err)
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

// tickOnce starts Tick for each user with an active dispatch run, and the landings that wait.
func (a *App) tickOnce(ctx context.Context) {
	a.landTick(ctx)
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
