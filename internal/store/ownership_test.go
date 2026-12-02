package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
)

// twoOwners returns stores for two users, alice and bob, sharing one database.
func twoOwners(t *testing.T) (conn *sql.DB, alice, bob *Store) {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "owners.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Exec(`INSERT INTO users(id, handle, created_at, updated_at) VALUES (2, 'alice', 'n', 'n'), (3, 'bob', 'n', 'n')`); err != nil {
		t.Fatal(err)
	}
	return conn, ForUser(conn, 2), ForUser(conn, 3)
}

func isNotFound(err error) bool {
	var appErr *model.AppError
	return errors.As(err, &appErr) && appErr.Code == model.ErrCodeNotFound
}

func TestOwnersAreIsolated(t *testing.T) {
	ctx := context.Background()
	conn, alice, bob := twoOwners(t)
	root := t.TempDir()

	mustProject := func(st *Store, key, path string) {
		t.Helper()
		if _, err := st.CreateProject(ctx, CreateProjectInput{Key: key, Name: key, RootPath: path}); err != nil {
			t.Fatalf("CreateProject %s: %v", key, err)
		}
	}
	mustTask := func(st *Store, project, title string) model.Task {
		t.Helper()
		task, err := st.CreateTask(ctx, CreateTaskInput{ProjectKey: project, Title: title, OwnerRole: model.OwnerUser})
		if err != nil {
			t.Fatalf("CreateTask %s: %v", title, err)
		}
		return task
	}

	// Identical keys and root paths are fine across owners.
	mustProject(alice, "SAME", root)
	mustProject(bob, "SAME", root)
	mustProject(alice, "ALPHA", "")
	a1 := mustTask(alice, "SAME", "alice secret one")
	a2 := mustTask(alice, "ALPHA", "alice secret two")
	b1 := mustTask(bob, "SAME", "bob task")
	if a1.Key != "SAME-1" || b1.Key != "SAME-1" {
		t.Fatalf("keys = %s, %s; want SAME-1 for both", a1.Key, b1.Key)
	}
	if _, _, err := alice.AddDependency(ctx, "", a1.Key, a2.Key, model.OwnerAgent, ""); err != nil {
		t.Fatalf("alice same-owner dependency: %v", err)
	}
	if _, err := alice.AddComment(ctx, "", a1.Key, "alice secret comment", model.OwnerAgent, "a"); err != nil {
		t.Fatal(err)
	}

	// Same owner cannot reuse a key, slug or path.
	if _, err := alice.CreateProject(ctx, CreateProjectInput{Key: "same", Name: "dup"}); err == nil {
		t.Fatal("alice created a second SAME project")
	}

	// bob resolves only his own data.
	if _, err := bob.GetProject(ctx, "ALPHA"); !isNotFound(err) {
		t.Fatalf("bob GetProject(ALPHA) = %v, want not found", err)
	}
	if _, err := bob.GetTask(ctx, "", "ALPHA-1"); !isNotFound(err) {
		t.Fatalf("bob GetTask(ALPHA-1) = %v, want not found", err)
	}
	got, err := bob.GetTask(ctx, "", "SAME-1")
	if err != nil || got.Title != "bob task" {
		t.Fatalf("bob GetTask(SAME-1) = %q, %v; want his own task", got.Title, err)
	}
	if _, _, err := bob.AddDependency(ctx, "", "SAME-1", "ALPHA-1", model.OwnerAgent, ""); !isNotFound(err) {
		t.Fatalf("bob dependency on ALPHA-1 = %v, want not found", err)
	}
	if _, err := bob.UpdateTask(ctx, "", "ALPHA-1", UpdateTaskInput{}); !isNotFound(err) {
		t.Fatalf("bob UpdateTask(ALPHA-1) = %v, want not found", err)
	}
	if p, err := bob.DetectProject(ctx, root); err != nil || p == nil {
		t.Fatalf("bob DetectProject = %v, %v", p, err)
	} else if b, _ := bob.GetProject(ctx, "SAME"); p.ID != b.ID {
		t.Fatalf("bob detected project %d, want his own %d", p.ID, b.ID)
	}

	// Every all-projects view bob can ask for must be free of alice's data.
	views := map[string]func() (any, error){
		"ListProjects":    func() (any, error) { return bob.ListProjects(ctx, true) },
		"ListProjectsRaw": func() (any, error) { return bob.ListProjectsRaw(ctx) },
		"ListTasks":       func() (any, error) { return bob.ListTasks(ctx, ListTasksFilter{AllProjects: true}) },
		"GetReady":        func() (any, error) { return bob.GetReady(ctx, ReadyOptions{AllProjects: true}) },
		"GetUserQueue":    func() (any, error) { return bob.GetUserQueue(ctx, "", true) },
		"GetNext":         func() (any, error) { return bob.GetNext(ctx, "", true, 50) },
		"Search":          func() (any, error) { return bob.Search(ctx, "", true, "secret") },
		"SearchKey":       func() (any, error) { return bob.Search(ctx, "", true, "ALPHA-1") },
		"Lint":            func() (any, error) { return bob.Lint(ctx, "", true) },
		"ListStale":       func() (any, error) { return bob.ListStale(ctx, "", true, false) },
		"ListActivity":    func() (any, error) { return bob.ListActivity(ctx, "", true, 200) },
		"Graph":           func() (any, error) { return bob.GetProjectGraph(ctx, "SAME") },
	}
	for name, view := range views {
		res, err := view()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, _ := json.Marshal(res)
		out := string(b)
		for _, leak := range []string{"alice", "ALPHA"} {
			if strings.Contains(out, leak) {
				t.Errorf("%s leaked %q: %s", name, leak, out)
			}
		}
	}

	// Attribution records the acting user: every activity row and comment in a user's projects
	// was written by that user here.
	var wrong int
	if err := conn.QueryRow(`
		SELECT COUNT(*) FROM activity_log a JOIN projects p ON p.id = a.project_id
		WHERE a.user_id IS NOT p.owner_id`).Scan(&wrong); err != nil {
		t.Fatal(err)
	}
	var rows, commentUser int64
	if err := conn.QueryRow(`SELECT COUNT(*) FROM activity_log WHERE user_id = 3`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`SELECT author_user_id FROM task_comments LIMIT 1`).Scan(&commentUser); err != nil {
		t.Fatal(err)
	}
	if wrong != 0 || rows == 0 || commentUser != 2 {
		t.Fatalf("misattributed activity rows = %d, bob activity rows = %d, comment user = %d (want 0, >0, 2)", wrong, rows, commentUser)
	}
}

func TestSharedTransactionRejectsOtherPrincipal(t *testing.T) {
	ctx := context.Background()
	_, alice, bob := twoOwners(t)
	err := alice.RunInTx(ctx, func(txCtx context.Context) error {
		_, err := bob.ListProjects(txCtx, true)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "cannot join a transaction") {
		t.Fatalf("cross-principal transaction join = %v, want refusal", err)
	}
}

func TestForUserRejectsInvalidID(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("ForUser(0) did not panic")
		}
	}()
	ForUser(nil, 0)
}

func TestDatabaseRefusesParentCycles(t *testing.T) {
	ctx := context.Background()
	conn, alice, _ := twoOwners(t)
	if _, err := alice.CreateProject(ctx, CreateProjectInput{Key: "CYC", Name: "cyc"}); err != nil {
		t.Fatal(err)
	}
	a, err := alice.CreateTask(ctx, CreateTaskInput{ProjectKey: "CYC", Title: "a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := alice.CreateTask(ctx, CreateTaskInput{ProjectKey: "CYC", Title: "b", ParentRef: a.Key})
	if err != nil {
		t.Fatal(err)
	}
	c, err := alice.CreateTask(ctx, CreateTaskInput{ProjectKey: "CYC", Title: "c", ParentRef: b.Key})
	if err != nil {
		t.Fatal(err)
	}
	// Even raw SQL behind the store's back cannot make the parent graph cyclic, so every
	// walk up the ancestors terminates.
	for _, tc := range []struct{ child, parent int64 }{{a.ID, c.ID}, {a.ID, b.ID}, {b.ID, b.ID}} {
		if _, err := conn.Exec(`UPDATE tasks SET parent_id = ? WHERE id = ?`, tc.parent, tc.child); err == nil ||
			!strings.Contains(err.Error(), "parent cycle") {
			t.Fatalf("parent %d -> %d: err = %v, want parent cycle", tc.child, tc.parent, err)
		}
	}
	// Legal reparenting still works.
	if _, err := conn.Exec(`UPDATE tasks SET parent_id = ? WHERE id = ?`, a.ID, c.ID); err != nil {
		t.Fatal(err)
	}
}
