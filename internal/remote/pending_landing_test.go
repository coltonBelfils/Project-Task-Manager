package remote

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	webapi "ptm/internal/api"
	"ptm/internal/model"
	"ptm/internal/store"
)

// landWorld is a server with a project LD whose Epic has an integration branch on machine mac
// and one open child, and a stand-in for ptm-link that keeps the landings it was asked for.
type landWorld struct {
	t    *testing.T
	app  *App
	st   *store.Store
	me   model.User
	epic model.Task
	leaf model.Task

	mu    sync.Mutex
	lands []model.GitLandPayload
	on    []string // the machine of each
}

func newLandWorld(t *testing.T) *landWorld {
	t.Helper()
	w := &landWorld{t: t, app: newApp(t, filepath.Join(t.TempDir(), "ptm.db"))}
	api(t, w.app.Handler(), tokA, "GET", "/v1/me", "", 200, &w.me)
	w.st = store.ForUser(w.app.conn, w.me.ID)
	if _, err := w.st.CreateProject(t.Context(), store.CreateProjectInput{Key: "LD", Name: "Land", RootPath: "/repo"}); err != nil {
		t.Fatal(err)
	}
	w.epic = w.task("Epic", "")
	w.leaf = w.task("Leaf", w.epic.Key)
	w.branched(w.leaf, w.epic)
	w.answer(w.app, nil)
	return w
}

func (w *landWorld) task(title, parent string) model.Task {
	w.t.Helper()
	tk, err := w.st.CreateTask(w.t.Context(), store.CreateTaskInput{ProjectKey: "LD", Title: title, ParentRef: parent})
	if err != nil {
		w.t.Fatal(err)
	}
	return tk
}

// branched has ptm-link on mac report the task's branch, cut from its parents' branches.
func (w *landWorld) branched(tk model.Task, parents ...model.Task) {
	w.t.Helper()
	var chain []model.BranchAncestor
	for _, p := range parents {
		chain = append(chain, model.BranchAncestor{TaskKey: p.Key, Branch: model.TaskBranchName(p.Key)})
	}
	raw, _ := json.Marshal(model.GitBranchPayload{TaskKey: tk.Key, RepoDir: "/clone/.worktrees/x", Ancestors: chain})
	cmd, err := w.st.EnqueueLinkCommand(w.t.Context(), model.LinkCommand{Machine: "mac", Kind: model.LinkCmdGitBranch, ProjectKey: "LD", TaskKey: tk.Key, Payload: raw})
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.st.CompleteLinkCommand(w.t.Context(), cmd.ID, model.CommandSucceeded, json.RawMessage(`{"main_root":"/clone"}`), "", 1); err != nil {
		w.t.Fatal(err)
	}
}

// answer has app's landings recorded and answered as merged; hold, if set, runs first.
func (w *landWorld) answer(app *App, hold func(context.Context)) {
	app.lander(w.me.ID).Run = func(ctx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
		var p model.GitLandPayload
		_ = json.Unmarshal(cmd.Payload, &p)
		w.mu.Lock()
		w.lands, w.on = append(w.lands, p), append(w.on, machine)
		w.mu.Unlock()
		if hold != nil {
			hold(ctx)
			return model.LinkCommandResult{}, ctx.Err()
		}
		return model.LinkCommandResult{OK: true, Result: json.RawMessage(`{"status":"merged","short_sha":"abc1234","parent_branch":"main"}`)}, nil
	}
}

func (w *landWorld) landed() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, p := range w.lands {
		out = append(out, p.TaskKey)
	}
	return out
}

func (w *landWorld) pending() []model.PendingLanding {
	w.t.Helper()
	l, err := w.st.PendingLandings(context.Background(), "LD", false)
	if err != nil {
		w.t.Fatal(err)
	}
	return l
}

// settle ticks app until nothing is pending, then a few times more, and wants keys landed once each.
func (w *landWorld) settle(app *App, keys ...string) {
	w.t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		app.tickOnce(context.Background())
		if len(w.landed()) >= len(keys) && len(w.pending()) == 0 {
			break
		}
		if time.Now().After(end) {
			w.t.Fatalf("landed %v, want %v; pending %+v", w.landed(), keys, w.pending())
		}
	}
	for range 5 {
		app.tickOnce(context.Background())
		time.Sleep(10 * time.Millisecond)
	}
	if got := w.landed(); strings.Join(got, " ") != strings.Join(keys, " ") {
		w.t.Errorf("landed %v, want %v", got, keys)
	}
}

// PTM-913: whatever closes the last child, the parent lands once, where its branch is.
func TestParentLandsHoweverItCloses(t *testing.T) {
	for name, closeLeaf := range map[string]func(w *landWorld){
		"store": func(w *landWorld) {
			if _, err := w.st.CompleteTask(w.t.Context(), "LD", w.leaf.Key, "x", false, false, false, model.OwnerUser, ""); err != nil {
				w.t.Fatal(err)
			}
		},
		"cancel": func(w *landWorld) {
			extra := w.task("Extra", w.epic.Key)
			if _, err := w.st.CompleteTask(w.t.Context(), "LD", w.leaf.Key, "x", false, false, false, model.OwnerUser, ""); err != nil {
				w.t.Fatal(err)
			}
			if _, _, err := w.st.CancelTask(w.t.Context(), "LD", extra.Key, "not needed", false, model.OwnerUser, ""); err != nil {
				w.t.Fatal(err)
			}
		},
		"web": func(w *landWorld) {
			h := webapi.NewServer(w.st, nil).Handler()
			req := httptest.NewRequest("POST", "/api/v1/tasks/"+w.leaf.Key+"/done", strings.NewReader(`{"resolution":"x"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tokA)
			req.Host = "127.0.0.1"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				w.t.Fatalf("web: %d %s", rec.Code, rec.Body)
			}
		},
		"worker": func(w *landWorld) {
			for tool, args := range []string{`"ptm_task","arguments":{}`, `"ptm_finish","arguments":{"outcome":"done","report":"did it"}`} {
				rec := do(w.t, w.app.Handler(), "POST", "/mcp?worker="+w.leaf.Key+"&agent=cedar",
					strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":`+args+`}}`), auth(tokA))
				if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"isError":true`) {
					w.t.Fatalf("worker call %d: %d %s", tool, rec.Code, rec.Body)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newLandWorld(t)
			defer w.app.linkOpen(w.me.ID, "another", nil, false)()
			defer w.app.linkOpen(w.me.ID, "mac", nil, false)()
			w.app.tickOnce(t.Context())
			if got := w.landed(); len(got) != 0 {
				t.Fatalf("an open parent landed: %v", got)
			}
			closeLeaf(w)
			w.settle(w.app, w.epic.Key)
			if w.on[0] != "mac" || w.lands[0].RepoDir != "/clone" {
				t.Errorf("landed on %s in %s", w.on[0], w.lands[0].RepoDir)
			}
		})
	}
}

func TestPendingLandingWaitsForItsMachine(t *testing.T) {
	w := newLandWorld(t)
	defer w.app.linkOpen(w.me.ID, "another", nil, false)()
	if _, err := w.st.CompleteTask(t.Context(), "LD", w.leaf.Key, "x", false, false, false, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		w.app.tickOnce(t.Context())
		if p := w.pending(); len(p) == 1 && strings.Contains(p[0].Note, "not connected") {
			break
		} else if time.Now().After(end) {
			t.Fatalf("pending: %+v", p)
		}
	}
	next := callTool(t, w.app.Handler(), "ptm_next", `{"project":"LD"}`)
	if !strings.Contains(next, `"pending_landings"`) || !strings.Contains(next, model.TaskBranchName(w.epic.Key)) || !strings.Contains(next, "ptm-link on mac is not connected") {
		t.Errorf("ptm_next: %s", next)
	}
	if got := w.landed(); len(got) != 0 {
		t.Fatalf("landed %v without its machine", got)
	}
	// Connecting is enough; no tick has to come.
	defer w.app.linkOpen(w.me.ID, "mac", nil, false)()
	for end := time.Now().Add(10 * time.Second); len(w.pending()) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not landed after ptm-link connected")
		}
	}
	w.settle(w.app, w.epic.Key)
	if next := callTool(t, w.app.Handler(), "ptm_next", `{"project":"LD"}`); strings.Contains(next, "pending_landings") {
		t.Errorf("still pending: %s", next)
	}
}

func TestLandingSurvivesARestart(t *testing.T) {
	w := newLandWorld(t)
	started := make(chan struct{})
	w.answer(w.app, func(ctx context.Context) { close(started); <-ctx.Done() })
	w.app.linkOpen(w.me.ID, "mac", nil, false)
	if _, err := w.st.CompleteTask(t.Context(), "LD", w.leaf.Key, "x", false, false, false, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	w.app.tickOnce(t.Context())
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the landing never started")
	}
	if err := w.app.Close(); err != nil {
		t.Fatal(err)
	}
	app := newApp(t, w.app.cfg.DBPath)
	w.st = store.ForUser(app.conn, w.me.ID)
	w.mu.Lock()
	w.lands, w.on = nil, nil
	w.mu.Unlock()
	w.answer(app, nil)
	if p := w.pending(); len(p) != 1 {
		t.Fatalf("pending after the restart: %+v", p)
	}
	defer app.linkOpen(w.me.ID, "mac", nil, false)()
	w.settle(app, w.epic.Key)
}

// Both parents wait at once, as after a restart: the upper one, though first in the list, lands
// after the work below it.
func TestPendingLandingStartsAtTheBottom(t *testing.T) {
	w := newLandWorld(t)
	mid := w.task("Middle", w.epic.Key)
	low := w.task("Low", mid.Key)
	w.branched(low, mid, w.epic)
	for _, k := range []string{w.leaf.Key, low.Key} {
		if _, err := w.st.CompleteTask(t.Context(), "LD", k, "x", false, false, false, model.OwnerUser, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.app.conn.Exec(`UPDATE integration_branches SET pending_since = '2001-02-03T04:05:06Z' WHERE task_id = ?`, w.epic.ID); err != nil {
		t.Fatal(err)
	}
	if p := w.pending(); len(p) != 2 || p[0].Task != w.epic.Key {
		t.Fatalf("pending: %+v", p)
	}
	defer w.app.linkOpen(w.me.ID, "mac", nil, false)()
	w.settle(w.app, mid.Key, w.epic.Key)
}

// A landing that ptm-link cannot do is asked for again after landRetryAfter, not on each tick.
func TestPendingLandingIsRetriedNowAndThen(t *testing.T) {
	w := newLandWorld(t)
	asked := make(chan struct{}, 100)
	w.app.lander(w.me.ID).Run = func(context.Context, string, model.LinkCommand) (model.LinkCommandResult, error) {
		asked <- struct{}{}
		return model.LinkCommandResult{ErrorCode: "UNSUPPORTED_COMMAND"}, nil
	}
	defer w.app.linkOpen(w.me.ID, "mac", nil, false)()
	if _, err := w.st.CompleteTask(t.Context(), "LD", w.leaf.Key, "x", false, false, false, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	ticks := func(want int) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			w.app.tickOnce(t.Context())
			if p := w.pending(); len(p) == 1 && p[0].TriedAt > "2020" {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("not tried: %+v", w.pending())
			}
		}
		for range 5 {
			w.app.tickOnce(t.Context())
			time.Sleep(10 * time.Millisecond)
		}
		if n := len(asked); n != want {
			t.Fatalf("asked %d times, want %d", n, want)
		}
	}
	ticks(1)
	if _, err := w.app.conn.Exec(`UPDATE integration_branches SET tried_at = '2001-02-03T04:05:06Z'`); err != nil {
		t.Fatal(err)
	}
	ticks(2)
}
