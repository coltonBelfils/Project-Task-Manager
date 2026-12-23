package db

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// PTM-926: only a change of a task's text writes to the search index, in a new database and in
// one that already had tasks.
func TestTheSearchIndexFollowsOnlyText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre047.db")
	conn := openRawAt(t, path, 46)
	const now = "2026-12-23T00:00:00Z"
	mustExec(t, conn, `INSERT INTO projects(id, owner_id, key, slug, name, next_task_num, created_at, updated_at) VALUES (1, 1, 'MIG', 'mig', 'Mig', 3, ?, ?)`, now, now)
	mustExec(t, conn, `INSERT INTO tasks(id, project_id, task_num, key, title, status, created_at, updated_at) VALUES (1, 1, 1, 'MIG-1', 'walrus', 'todo', ?, ?)`, now, now)
	_ = conn.Close()
	conn, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mustExec(t, conn, `INSERT INTO tasks(id, project_id, task_num, key, title, status, created_at, updated_at) VALUES (2, 1, 2, 'MIG-2', 'otter', 'todo', ?, ?)`, now, now)

	before := ftsData(t, conn)
	mustExec(t, conn, `UPDATE tasks SET status = 'done', version = version + 1, sort_order = 7`)
	mustExec(t, conn, `UPDATE tasks SET title = title, needs_update_reason = needs_update_reason, updated_at = 'x'`)
	if ftsData(t, conn) != before {
		t.Error("an update that changed no text wrote to the search index")
	}

	for _, col := range []string{"title", "description", "acceptance_criteria", "resolution", "needs_update_reason"} {
		for id, old := range map[int]string{1: "walrus", 2: "otter"} {
			word := col[:3] + old
			mustExec(t, conn, `UPDATE tasks SET `+col+` = ? WHERE id = ?`, word, id)
			var got int
			if err := conn.QueryRow(`SELECT rowid FROM tasks_fts WHERE tasks_fts MATCH ?`, word).Scan(&got); err != nil || got != id {
				t.Errorf("%s of task %d is not found by its new text: %d %v", col, id, got, err)
			}
		}
	}
	var n int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM tasks_fts WHERE tasks_fts MATCH 'walrus'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("the old title is still found: %d %v", n, err)
	}
	mustExec(t, conn, `INSERT INTO tasks_fts(tasks_fts, rank) VALUES ('integrity-check', 1)`)
}

// ftsData is everything the search index of the tasks stores.
func ftsData(t *testing.T, conn *sql.DB) string {
	t.Helper()
	var s string
	if err := conn.QueryRow(`SELECT group_concat(id || ':' || hex(block), ' ') FROM (SELECT id, block FROM tasks_fts_data ORDER BY id)`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}
