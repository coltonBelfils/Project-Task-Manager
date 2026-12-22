package remote

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"ptm/internal/landing"
	"ptm/internal/model"
	"ptm/internal/store"
)

// Every request and tick of one user lands through the same Lander, and closing the server ends
// its landings before the database closes.
func TestLanderIsSharedAndStopsWithTheServer(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	var me model.User
	api(t, app.Handler(), tokA, "GET", "/v1/me", "", 200, &me)
	l := app.lander(me.ID)
	if app.lander(me.ID) != l || app.orchestrator(me.ID).Store.(orchestratorStore).lander != l {
		t.Fatal("a user has more than one Lander")
	}
	if app.lander(me.ID+1) == l {
		t.Fatal("two users share a Lander")
	}

	ctx := t.Context()
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "LD", Name: "Land", RootPath: "/repo"}); err != nil {
		t.Fatal(err)
	}
	epic, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "LD", Title: "Epic"})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "LD", Title: "Leaf", ParentRef: epic.Key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompleteTask(ctx, "LD", leaf.Key, "x", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	started, ended := make(chan struct{}), make(chan struct{})
	l.Run = func(ctx context.Context, _ string, _ model.LinkCommand) (model.LinkCommandResult, error) {
		close(started)
		<-ctx.Done()
		close(ended)
		return model.LinkCommandResult{}, ctx.Err()
	}
	l.Go(landing.Request{Project: "LD", Task: leaf.Key, Machine: "mac", RepoDir: "/repo"})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the landing never started")
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	default:
		t.Fatal("Close returned while a landing was running")
	}
}
