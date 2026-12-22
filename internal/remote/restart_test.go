package remote

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// The server restarts (a deploy) while ptm-link runs a dispatched run's verify or merge. The
// result still counts, the step is not done twice, and the task completes (PTM-911).
func TestServerRestartDuringARunsStep(t *testing.T) {
	for _, kind := range []string{model.LinkCmdVerifyRun, model.LinkCmdGitMerge} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "ptm.db")
			link := &linkPlayer{tok: tokA, inspect: map[string]string{}, hold: kind}
			eventually := func(what string, cond func() bool) {
				t.Helper()
				for deadline := time.Now().Add(waitLimit); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
					if cond() {
						return
					}
				}
				t.Fatalf("timed out waiting for %s", what)
			}
			var me model.User
			start := func() (*App, func()) {
				app := newApp(t, path, func(c *Config) { c.DispatchTick = 50 * time.Millisecond })
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				sctx, cancel := context.WithCancel(ctx)
				go func() { _ = Serve(sctx, ln, app.Handler()) }()
				go app.RunDispatch(sctx)
				api(t, app.Handler(), tokA, "GET", "/v1/me", "", 200, &me)
				lines, closeStream := openStream(t, "http://"+ln.Addr().String(), tokA, "mac")
				link.mu.Lock()
				link.app = app
				link.mu.Unlock()
				go link.serve(lines)
				eventually("ptm-link to connect", func() bool { return app.machineLinked(me.ID, "mac") })
				return app, func() {
					closeStream()
					cancel()
					_ = app.Close()
				}
			}

			app, stop := start()
			st := store.ForUser(app.conn, me.ID)
			if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "DSP", Name: "Dispatch", RootPath: "/repo"}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.UpsertMachineCapabilities(ctx, model.MachineCapabilities{Machine: "mac", MaxConcurrency: 4, DispatchEnabled: true,
				Adapters: json.RawMessage(`[{"adapter":"t3","available":true,"supports_launch":true,"cancel_mode":"soft_hook_stop","providers":[{"provider":"claude"}]}]`),
				Repos:    json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"}]`)}); err != nil {
				t.Fatal(err)
			}
			tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Survives a restart", Difficulty: model.DifficultyMedium,
				AcceptanceCriteria: "go test ./... passes", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{"a.go"}})
			if err != nil {
				t.Fatal(err)
			}
			r, err := app.Dispatch(ctx, me.ID, dispatch.Request{Project: "DSP", Task: tk.Key})
			if err != nil {
				t.Fatal(err)
			}
			app.workerFinished(me.ID, r.ID, dispatch.Report{Outcome: "done", Summary: "Did it."})
			held := func() []model.LinkCommandResult {
				link.mu.Lock()
				defer link.mu.Unlock()
				return link.held
			}
			eventually(kind+" to run", func() bool { return len(held()) == 1 })
			stop()

			app, stop = start()
			defer stop()
			st = store.ForUser(app.conn, me.ID)
			time.Sleep(200 * time.Millisecond) // a few ticks: the step is still running over there
			if n := strings.Count(link.seen(), kind); n != 1 {
				t.Fatalf("%s was sent %d times while the first was still running", kind, n)
			}
			link.mu.Lock()
			link.hold = ""
			link.mu.Unlock()
			if code := link.post(app.Handler(), held()[0]); code != 200 {
				t.Fatalf("late result: %d", code)
			}
			eventually("the run to succeed", func() bool {
				got, err := st.GetDispatchRun(ctx, r.ID)
				return err == nil && got.State == model.RunSucceeded
			})
			if n := strings.Count(link.seen(), kind); n != 1 {
				t.Fatalf("%s ran %d times: %s", kind, n, link.seen())
			}
			if got, err := st.GetTask(ctx, "DSP", tk.Key); err != nil || got.Status != model.StatusDone || !strings.Contains(got.Resolution, "merged f00d") {
				t.Fatalf("task: %s %q %v", got.Status, got.Resolution, err)
			}
		})
	}
}
