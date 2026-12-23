package remote

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/db"
	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// restartRig is a server with one connected machine that can stop and start again on the same
// database.
type restartRig struct {
	t    *testing.T
	path string
	link *linkPlayer
	me   model.User
	app  *App
	st   *store.Store
	stop func()
}

func newRestartRig(t *testing.T, link *linkPlayer) *restartRig {
	t.Helper()
	r := &restartRig{t: t, path: filepath.Join(t.TempDir(), "ptm.db"), link: link}
	r.start(true)
	if _, err := r.st.CreateProject(t.Context(), store.CreateProjectInput{Key: "DSP", Name: "Dispatch", RootPath: "/repo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.UpsertMachineCapabilities(t.Context(), model.MachineCapabilities{Machine: "mac", MaxConcurrency: 4, DispatchEnabled: true,
		Adapters: json.RawMessage(`[{"adapter":"t3","available":true,"supports_launch":true,"cancel_mode":"soft_hook_stop","providers":[{"provider":"claude"}]}]`),
		Repos:    json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"}]`)}); err != nil {
		t.Fatal(err)
	}
	return r
}

// start starts the server, with the machine connected if connect.
func (r *restartRig) start(connect bool) {
	r.t.Helper()
	app := newApp(r.t, r.path, func(c *Config) { c.DispatchTick = 50 * time.Millisecond })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(r.t.Context())
	go func() { _ = Serve(ctx, ln, app.Handler()) }()
	go app.RunDispatch(ctx)
	api(r.t, app.Handler(), tokA, "GET", "/v1/me", "", 200, &r.me)
	r.app, r.st = app, store.ForUser(app.conn, r.me.ID)
	closeStream := func() {}
	if connect {
		var lines <-chan model.StreamLine
		lines, closeStream = openStream(r.t, "http://"+ln.Addr().String(), tokA, "mac")
		r.link.mu.Lock()
		r.link.app = app
		r.link.mu.Unlock()
		go r.link.serve(lines)
		r.eventually("ptm-link to connect", func() bool { return app.machineLinked(r.me.ID, "mac") })
	}
	r.stop = func() {
		closeStream()
		cancel()
		_ = app.Close()
	}
}

func (r *restartRig) eventually(what string, cond func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(waitLimit); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	r.t.Fatalf("timed out waiting for %s", what)
}

func (r *restartRig) task() model.Task {
	r.t.Helper()
	tk, err := r.st.CreateTask(r.t.Context(), store.CreateTaskInput{ProjectKey: "DSP", Title: "Survives a restart", Difficulty: model.DifficultyMedium,
		AcceptanceCriteria: "go test ./... passes", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{"a.go"}})
	if err != nil {
		r.t.Fatal(err)
	}
	return tk
}

// dispatch starts a run of a new task.
func (r *restartRig) dispatch() (model.Task, model.DispatchRun) {
	r.t.Helper()
	tk := r.task()
	run, err := r.app.Dispatch(r.t.Context(), r.me.ID, dispatch.Request{Project: "DSP", Task: tk.Key})
	if err != nil {
		r.t.Fatal(err)
	}
	return tk, run
}

func (r *restartRig) run(id int64) model.DispatchRun {
	r.t.Helper()
	got, err := r.st.GetDispatchRun(r.t.Context(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	return got
}

// turnEnds reports the end of the worker's turn.
func (r *restartRig) turnEnds(run model.DispatchRun) {
	r.t.Helper()
	api(r.t, r.app.Handler(), tokA, "POST", "/v1/team/event", `{"agent":"`+run.AgentName+`","state":"idle","last_message":"Done."}`, 200, nil)
}

// The server restarts (a deploy) while ptm-link runs a dispatched run's verify or merge. The
// result still counts, the step is not done twice, and the task completes (PTM-911).
func TestServerRestartDuringARunsStep(t *testing.T) {
	for _, kind := range []string{model.LinkCmdVerifyRun, model.LinkCmdGitMerge} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			link := &linkPlayer{tok: tokA, inspect: map[string]string{}, hold: kind}
			g := newRestartRig(t, link)
			tk, r := g.dispatch()
			g.app.workerFinished(g.me.ID, r.ID, model.WorkerReport{Outcome: "done", Summary: "Did it."})
			held := func() []model.LinkCommandResult {
				link.mu.Lock()
				defer link.mu.Unlock()
				return link.held
			}
			g.eventually(kind+" to run", func() bool { return len(held()) == 1 })
			g.stop()

			g.start(true)
			defer func() { g.stop() }()
			time.Sleep(200 * time.Millisecond) // a few ticks: the step is still running over there
			if n := strings.Count(link.seen(), kind); n != 1 {
				t.Fatalf("%s was sent %d times while the first was still running", kind, n)
			}
			link.mu.Lock()
			link.hold = ""
			link.mu.Unlock()
			if code := link.post(g.app.Handler(), held()[0]); code != 200 {
				t.Fatalf("late result: %d", code)
			}
			g.eventually("the run to succeed", func() bool { return g.run(r.ID).State == model.RunSucceeded })
			if n := strings.Count(link.seen(), kind); n != 1 {
				t.Fatalf("%s ran %d times: %s", kind, n, link.seen())
			}
			if got, err := g.st.GetTask(t.Context(), "DSP", tk.Key); err != nil || got.Status != model.StatusDone || !strings.Contains(got.Resolution, "merged f00d") {
				t.Fatalf("task: %s %q %v", got.Status, got.Resolution, err)
			}
		})
	}
}

// launchHeld dispatches a task and stops the server while ptm-link still launches its worker.
func (r *restartRig) launchHeld() (model.Task, model.DispatchRun, model.LinkCommandResult) {
	r.t.Helper()
	tk := r.task()
	ctx, stopDispatch := context.WithCancel(r.t.Context())
	done := make(chan struct{})
	app := r.app
	go func() {
		defer close(done)
		_, _ = app.Dispatch(ctx, r.me.ID, dispatch.Request{Project: "DSP", Task: tk.Key})
	}()
	var held []model.LinkCommandResult
	r.eventually("the launch to run", func() bool {
		r.link.mu.Lock()
		defer r.link.mu.Unlock()
		held = r.link.held
		return len(held) == 1
	})
	stopDispatch()
	<-done
	r.stop()
	r.start(true)
	runs, err := r.st.ListDispatchRuns(r.t.Context(), store.DispatchRunFilter{ProjectKey: "DSP"})
	if err != nil || len(runs) != 1 || runs[0].State != model.RunLaunching {
		r.t.Fatalf("runs after the restart: %+v %v", runs, err)
	}
	return tk, runs[0], held[0]
}

// The server restarts while ptm-link launches a run's worker: that worker is the run's, and no
// second one is started (PTM-975).
func TestServerRestartDuringALaunch(t *testing.T) {
	t.Parallel()
	link := &linkPlayer{tok: tokA, inspect: map[string]string{}, hold: model.LinkCmdRunnerLaunch}
	g := newRestartRig(t, link)
	_, r, late := g.launchHeld()
	defer func() { g.stop() }()
	time.Sleep(200 * time.Millisecond) // a few ticks: the launch is still going over there
	if code := link.post(g.app.Handler(), late); code != 200 {
		t.Fatalf("late result: %d", code)
	}
	g.eventually("the run to have its worker", func() bool {
		got := g.run(r.ID)
		return got.State == model.RunRunning && got.ThreadID != "" && got.WorktreePath != ""
	})
	time.Sleep(200 * time.Millisecond)
	if n := strings.Count(link.seen(), model.LinkCmdRunnerLaunch); n != 1 || strings.Contains(link.seen(), model.LinkCmdRunnerCancel) {
		t.Fatalf("commands: %s", link.seen())
	}
}

// The user cancelled the run before its launch was heard of: the worker it started is stopped.
func TestAWorkerLaunchedAfterItsRunWasCancelledIsStopped(t *testing.T) {
	t.Parallel()
	link := &linkPlayer{tok: tokA, inspect: map[string]string{}, hold: model.LinkCmdRunnerLaunch}
	g := newRestartRig(t, link)
	_, r, late := g.launchHeld()
	defer func() { g.stop() }()
	if _, err := g.app.orchestrator(g.me.ID).Cancel(t.Context(), r.ID, ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(link.seen(), model.LinkCmdRunnerCancel) {
		t.Fatal("cancelled a worker nobody knew of yet")
	}
	if code := link.post(g.app.Handler(), late); code != 200 {
		t.Fatalf("late result: %d", code)
	}
	g.eventually("the worker to be stopped", func() bool { return strings.Contains(link.seen(), model.LinkCmdRunnerCancel) })
	if got := g.run(r.ID); got.State != model.RunCancelled || got.ThreadID != "" {
		t.Fatalf("run: %+v", got)
	}
}

// The worker called ptm_finish, its checks failed and it was told so; then the server
// restarted before that turn ended. The turn's end must not count as another finish (PTM-883).
func TestFinishedTurnSurvivesARestart(t *testing.T) {
	g := newRestartRig(t, &linkPlayer{tok: tokA, inspect: map[string]string{}, verifyFail: true})
	_, r := g.dispatch()
	g.app.workerFinished(g.me.ID, r.ID, model.WorkerReport{Outcome: "done", Summary: "Did it."})
	g.eventually("the failure to go back to the worker", func() bool {
		got := g.run(r.ID)
		return got.State == model.RunRunning && got.VerifyAttempts == 1
	})
	g.stop()
	g.start(true)
	defer func() { g.stop() }()

	g.turnEnds(r) // the turn that called ptm_finish
	g.turnEnds(r) // the turn that worked on the failure, without ptm_finish
	g.eventually("the second turn to be verified", func() bool { return g.run(r.ID).VerifyAttempts >= 2 })
	time.Sleep(300 * time.Millisecond) // time for the finished turn to be verified too, wrongly
	if got := g.run(r.ID); got.VerifyAttempts != 2 || got.State != model.RunRunning {
		t.Fatalf("the finished turn was verified again: %s, %d attempts", got.State, got.VerifyAttempts)
	}
}

// ptm_finish reached a server that stopped before it could act on it. The report is lost, so
// the turn's end must still count, or nothing would ever verify the work.
func TestTurnEndCountsWhenTheFinishWasLost(t *testing.T) {
	g := newRestartRig(t, &linkPlayer{tok: tokA, inspect: map[string]string{}})
	_, r := g.dispatch()
	g.app.disp().cancel() // the server is stopping: background work no longer runs
	g.app.workerFinished(g.me.ID, r.ID, model.WorkerReport{Outcome: "done", Summary: "Did it."})
	g.stop()
	g.start(true)
	defer func() { g.stop() }()
	g.turnEnds(r)
	g.eventually("the run to succeed", func() bool { return g.run(r.ID).State == model.RunSucceeded })
}

// A machine that went away before a restart has been gone since then, not since the restart,
// so its runs are orphaned on time.
func TestMachineGoneSinceSurvivesARestart(t *testing.T) {
	g := newRestartRig(t, &linkPlayer{tok: tokA, inspect: map[string]string{}})
	stored := func() (at string) {
		if err := g.app.conn.QueryRow(`SELECT disconnected_at FROM machine_capabilities WHERE machine = 'mac'`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	closed := time.Now().UTC()
	g.app.linkChanged(g.me.ID, "mac", false)
	g.eventually("the disconnect to be stored", func() bool { return stored() != "" })
	_, want := goneSince(g.app, g.me.ID)
	if want.Before(closed) {
		t.Fatalf("gone since %s, but it left at %s", want, closed)
	}
	g.stop()
	time.Sleep(5 * time.Millisecond)

	g.start(false)
	if online, since := g.app.machineOnline(g.me.ID, "mac"); online || since.After(want.Add(time.Second)) || !since.Before(g.app.disp().started) {
		t.Fatalf("after the restart: online %v since %s, want %s (server started %s)", online, since, want, g.app.disp().started)
	}
	g.stop()

	g.start(true) // it is back: the stored time goes
	defer func() { g.stop() }()
	g.eventually("the disconnect to be cleared", func() bool { return stored() == "" })
}

// goneSince is when app last saw mac's stream close.
func goneSince(app *App, user int64) (bool, time.Time) {
	d := app.disp()
	d.mu.Lock()
	defer d.mu.Unlock()
	t, ok := d.gone[linkMachine{user, "mac"}]
	return ok, t
}

// A server that was killed could not note which machines it lost. The next one does, so ptm serve,
// which only reads the database, does not take them for connected (PTM-912).
func TestMachinesLostInACrashCountAsDisconnected(t *testing.T) {
	g := newRestartRig(t, &linkPlayer{tok: tokA, inspect: map[string]string{}})
	at := func() string {
		ms, err := g.st.ListMachineCapabilities(context.Background())
		if err != nil || len(ms) != 1 {
			t.Fatalf("%+v %v", ms, err)
		}
		return ms[0].DisconnectedAt
	}
	g.stop()
	conn, err := db.Open(g.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`UPDATE machine_capabilities SET disconnected_at = ''`); err != nil { // as a crash leaves it
		t.Fatal(err)
	}
	conn.Close()
	g.start(false)
	first := at()
	if gone, err := time.Parse(time.RFC3339Nano, first); err != nil || time.Since(gone) > time.Minute {
		t.Fatalf("disconnected at %q", first)
	}
	g.stop()
	time.Sleep(5 * time.Millisecond)
	g.start(false)
	defer func() { g.stop() }()
	if again := at(); again != first {
		t.Fatalf("another restart moved it from %s to %s", first, again)
	}
}
