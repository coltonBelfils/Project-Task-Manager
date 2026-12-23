package remote

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

// The server recalibrates from newly finished attempts by itself: finishing a task only
// records the evidence (PTM-862).
func TestServerRecalibratesPeriodically(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"), func(c *Config) {
		c.DispatchTick = time.Hour
		c.RecalibrateEvery = 20 * time.Millisecond
	})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var me model.User
	api(t, app.Handler(), tokA, "GET", "/v1/me", "", 200, &me)
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "RC", Name: "Recalibrate"}); err != nil {
		t.Fatal(err)
	}
	out := int64(1000)
	finish := func() {
		t.Helper()
		tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "RC", Title: "Work", Difficulty: model.DifficultyEasy})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.StartTask(ctx, "RC", tk.Key, false, model.OwnerAgent, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := st.RecordTaskTelemetry(ctx, "RC", tk.Key, model.TelemetryInput{Provider: "claude", Model: "claude-haiku-5-5", Effort: "low", OutputTokens: &out}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CompleteTask(ctx, "RC", tk.Key, "done", false, false, false, model.OwnerAgent, ""); err != nil {
			t.Fatal(err)
		}
	}
	seen := func() (n int) {
		t.Helper()
		if err := app.conn.QueryRow(`SELECT COALESCE(MAX(attempts_seen), 0) FROM expense_recalibrations WHERE owner_id = ?`, me.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for range store.ExpenseRecalibrateEvery {
		finish()
	}
	if n := seen(); n != 0 {
		t.Fatalf("finishing tasks recalibrated after %d attempts", n)
	}
	go app.RunDispatch(ctx)
	for deadline := time.Now().Add(waitLimit); seen() != store.ExpenseRecalibrateEvery; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not recalibrated: %d attempts seen", seen())
		}
	}
}

// The server prunes old link commands as soon as it runs, not a day later: a server that is
// restarted every day would never get to it.
func TestServerPrunesLinkCommandsWhenItStarts(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"), func(c *Config) { c.DispatchTick = time.Hour })
	ctx := t.Context()
	var me model.User
	api(t, app.Handler(), tokA, "GET", "/v1/me", "", 200, &me)
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.EnqueueLinkCommand(ctx, model.LinkCommand{ID: "old", Machine: "mac", Kind: model.LinkCmdVerifyRun}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompleteLinkCommand(ctx, "old", model.CommandSucceeded, nil, "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := app.conn.Exec(`UPDATE link_commands SET finished_at = '2020-01-01T00:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	go app.RunDispatch(ctx)
	for deadline := time.Now().Add(waitLimit); ; time.Sleep(20 * time.Millisecond) {
		if _, err := st.GetLinkCommand(ctx, "old"); err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the old command is still there")
		}
	}
}
