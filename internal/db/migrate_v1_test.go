package db

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestMigrateV1ToLatest upgrades a database written by the first schema and checks the search
// index under bulk writes afterwards.
func TestMigrateV1ToLatest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1.db")
	conn := openRawAt(t, path, 1)
	now := "2026-11-01T00:00:00Z"
	mustExec(t, conn, `INSERT INTO projects(id, key, slug, name, next_task_num, created_at, updated_at) VALUES (1, 'OLD', 'old', 'Old', 3, ?, ?)`, now, now)
	mustExec(t, conn, `INSERT INTO tasks(id, project_id, task_num, key, parent_id, title, created_at, updated_at) VALUES
		(1, 1, 1, 'OLD-1', NULL, 'walrus parent', ?, ?), (2, 1, 2, 'OLD-2', 1, 'child', ?, ?)`, now, now, now, now)
	_ = conn.Close()

	conn, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if n := scalar[int](t, conn, `SELECT COUNT(*) FROM tasks t JOIN projects p ON p.id = t.project_id WHERE p.owner_id = 1 AND t.difficulty = ''`); n != 2 {
		t.Fatalf("%d upgraded tasks, want 2", n)
	}
	match := func(term string) int {
		return scalar[int](t, conn, `SELECT COUNT(*) FROM tasks_fts WHERE tasks_fts MATCH ?`, term)
	}
	if match("walrus") != 1 {
		t.Fatal("old task missing from the search index")
	}

	const bulk = 500
	for i := 0; i < bulk; i++ {
		mustExec(t, conn, `INSERT INTO tasks(project_id, task_num, key, title, created_at, updated_at) VALUES (1, ?, ?, 'otter', ?, ?)`, 10+i, fmt.Sprintf("OLD-%d", 10+i), now, now)
	}
	mustExec(t, conn, `UPDATE tasks SET title = 'heron' WHERE title = 'otter' AND task_num % 2 = 0`)
	mustExec(t, conn, `DELETE FROM tasks WHERE title = 'otter' AND task_num % 3 = 0`)
	for _, term := range []string{"otter", "heron"} {
		if want := scalar[int](t, conn, `SELECT COUNT(*) FROM tasks WHERE title = ?`, term); match(term) != want || want == 0 {
			t.Errorf("%s: index has %d, table has %d", term, match(term), want)
		}
	}
	mustExec(t, conn, `INSERT INTO tasks_fts(tasks_fts) VALUES ('integrity-check')`)
}
