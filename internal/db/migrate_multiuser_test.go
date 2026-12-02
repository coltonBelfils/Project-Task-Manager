package db

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// openRawAt opens a database with ptm's connection settings and migrates it only up to maxVersion.
func openRawAt(t *testing.T, path string, maxVersion int) *sql.DB {
	t.Helper()
	conn, err := sql.Open("sqlite", buildDSN(path, JournalWAL))
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	if err := applyPragmas(conn, JournalWAL); err != nil {
		t.Fatal(err)
	}
	if err := migrateTo(conn, maxVersion); err != nil {
		t.Fatalf("migrateTo(%d): %v", maxVersion, err)
	}
	return conn
}

func mustExec(t *testing.T, conn *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func scalar[T any](t *testing.T, conn *sql.DB, q string, args ...any) T {
	t.Helper()
	var v T
	if err := conn.QueryRow(q, args...).Scan(&v); err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	return v
}

func TestMigration005PreservesDataAndAddsOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre005.db")
	conn := openRawAt(t, path, 4)
	now := "2026-11-30T00:00:00Z"
	mustExec(t, conn, `INSERT INTO projects(id, key, slug, name, root_path, next_task_num, created_at, updated_at) VALUES (1, 'AAA', 'aaa', 'A', '/src/a', 4, ?, ?), (2, 'BBB', 'bbb', 'B', NULL, 2, ?, ?)`, now, now, now, now)
	mustExec(t, conn, `INSERT INTO tasks(id, project_id, task_num, key, parent_id, title, description, difficulty, review_after, created_at, updated_at) VALUES
		(1, 1, 1, 'AAA-1', NULL, 'Parent epic', 'zebra description', 'hard', '', ?, ?),
		(2, 1, 2, 'AAA-2', 1, 'Child task', '', '', '2027-01-01', ?, ?),
		(3, 1, 3, 'AAA-3', 1, 'Other child', '', 'easy', '', ?, ?),
		(4, 2, 1, 'BBB-1', NULL, 'Cross project', '', '', '', ?, ?)`, now, now, now, now, now, now, now, now)
	mustExec(t, conn, `INSERT INTO task_dependencies(task_id, depends_on_id, created_at) VALUES (3, 2, ?), (4, 2, ?)`, now, now)
	mustExec(t, conn, `INSERT INTO task_references(from_task_id, to_task_id, created_at) VALUES (4, 1, ?)`, now)
	mustExec(t, conn, `INSERT INTO task_invalidation_rules(when_task_id, target_task_id, created_at) VALUES (2, 3, ?)`, now)
	mustExec(t, conn, `INSERT INTO tags(id, project_id, name) VALUES (1, 1, 'infra')`)
	mustExec(t, conn, `INSERT INTO task_tags(task_id, tag_id) VALUES (2, 1)`)
	mustExec(t, conn, `INSERT INTO task_comments(task_id, author_role, author_name, body, created_at) VALUES (2, 'agent', 'bot', 'hello', ?)`, now)
	mustExec(t, conn, `INSERT INTO activity_log(project_id, task_id, actor_role, action, created_at) VALUES (1, 2, 'agent', 'created', ?)`, now)
	_ = conn.Close()

	conn2, err := Open(path)
	if err != nil {
		t.Fatalf("Open (migrate to latest): %v", err)
	}
	defer conn2.Close()

	checks := map[string]int{
		`SELECT COUNT(*) FROM projects WHERE owner_id = 1`:                                          2,
		`SELECT COUNT(*) FROM tasks`:                                                                4,
		`SELECT COUNT(*) FROM tasks WHERE id = 2 AND parent_id = 1 AND review_after = '2027-01-01'`: 1,
		`SELECT COUNT(*) FROM tasks WHERE id = 1 AND difficulty = 'hard'`:                           1,
		`SELECT next_task_num FROM projects WHERE key = 'AAA'`:                                      4,
		`SELECT COUNT(*) FROM task_dependencies`:                                                    2,
		`SELECT COUNT(*) FROM task_references`:                                                      1,
		`SELECT COUNT(*) FROM task_invalidation_rules`:                                              1,
		`SELECT COUNT(*) FROM task_tags`:                                                            1,
		`SELECT COUNT(*) FROM task_comments WHERE author_user_id = 1`:                               1,
		`SELECT COUNT(*) FROM activity_log WHERE user_id = 1`:                                       1,
		`SELECT COUNT(*) FROM users WHERE id = 1 AND handle = 'local' AND is_admin = 1`:             1,
		`SELECT COUNT(*) FROM tasks_fts WHERE tasks_fts MATCH 'zebra'`:                              1,
	}
	for q, want := range checks {
		if got := scalar[int](t, conn2, q); got != want {
			t.Errorf("%s = %d, want %d", q, got, want)
		}
	}
	if got := scalar[string](t, conn2, `PRAGMA integrity_check`); got != "ok" {
		t.Fatalf("integrity_check = %q", got)
	}
	if rows, err := conn2.Query(`PRAGMA foreign_key_check`); err != nil {
		t.Fatal(err)
	} else {
		if rows.Next() {
			t.Fatal("foreign key violations after migration")
		}
		rows.Close()
	}
	if fk := scalar[int](t, conn2, `PRAGMA foreign_keys`); fk != 1 {
		t.Fatalf("foreign_keys = %d after migration, want 1", fk)
	}

	// FTS stays in sync for updates after the rebuild.
	mustExec(t, conn2, `UPDATE tasks SET title = 'quokka title' WHERE id = 3`)
	if got := scalar[int](t, conn2, `SELECT COUNT(*) FROM tasks_fts WHERE tasks_fts MATCH 'quokka'`); got != 1 {
		t.Fatalf("FTS not updated after migration")
	}
}

func TestMigration005OwnershipConstraints(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "owners.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	now := "2026-12-01T00:00:00Z"
	mustExec(t, conn, `INSERT INTO users(id, handle, created_at, updated_at) VALUES (2, 'alice', ?, ?), (3, 'bob', ?, ?)`, now, now, now, now)

	// Same key for different owners is fine; for the same owner (any case) it is not.
	mustExec(t, conn, `INSERT INTO projects(id, owner_id, key, slug, name, root_path, created_at, updated_at) VALUES (10, 2, 'SAME', 'same', 'A', '/p', ?, ?), (11, 3, 'SAME', 'same', 'B', '/p', ?, ?)`, now, now, now, now)
	for _, q := range []string{
		`INSERT INTO projects(owner_id, key, slug, name, created_at, updated_at) VALUES (2, 'same', 'other', 'X', 'n', 'n')`,
		`INSERT INTO projects(owner_id, key, slug, name, created_at, updated_at) VALUES (2, 'OTHER', 'SAME', 'X', 'n', 'n')`,
		`INSERT INTO projects(owner_id, key, slug, name, root_path, created_at, updated_at) VALUES (2, 'OTHER', 'other', 'X', '/p', 'n', 'n')`,
		`INSERT INTO users(handle, created_at, updated_at) VALUES ('ALICE', 'n', 'n')`,
	} {
		if _, err := conn.Exec(q); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
			t.Errorf("expected UNIQUE violation for %q, got %v", q, err)
		}
	}

	// Identical task keys in different owners' projects coexist.
	mustExec(t, conn, `INSERT INTO tasks(id, project_id, task_num, key, title, created_at, updated_at) VALUES (100, 10, 1, 'SAME-1', 'alice task', ?, ?), (200, 11, 1, 'SAME-1', 'bob task', ?, ?)`, now, now, now, now)

	crossOwner := []struct{ q, want string }{
		{`INSERT INTO tasks(project_id, task_num, key, parent_id, title, created_at, updated_at) VALUES (11, 2, 'SAME-2', 100, 'x', 'n', 'n')`, "parent task belongs to another owner"},
		{`UPDATE tasks SET parent_id = 100 WHERE id = 200`, "parent task belongs to another owner"},
		{`INSERT INTO task_dependencies(task_id, depends_on_id, created_at) VALUES (200, 100, 'n')`, "dependency crosses owners"},
		{`INSERT INTO task_references(from_task_id, to_task_id, created_at) VALUES (200, 100, 'n')`, "reference crosses owners"},
		{`INSERT INTO task_invalidation_rules(when_task_id, target_task_id, created_at) VALUES (200, 100, 'n')`, "invalidation rule crosses owners"},
		{`UPDATE projects SET owner_id = 3 WHERE id = 10`, "ownership cannot be changed"},
		{`DELETE FROM users WHERE id = 1`, "local user cannot be deleted"},
	}
	for _, c := range crossOwner {
		if _, err := conn.Exec(c.q); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want error containing %q", c.q, err, c.want)
		}
	}
	// Same-owner edges are still allowed.
	mustExec(t, conn, `INSERT INTO tasks(id, project_id, task_num, key, parent_id, title, created_at, updated_at) VALUES (101, 10, 2, 'SAME-2', 100, 'alice child', ?, ?)`, now, now)
	mustExec(t, conn, `INSERT INTO task_dependencies(task_id, depends_on_id, created_at) VALUES (101, 100, ?)`, now)
}

func TestForeignKeysOffMigrationRollsBackOnViolation(t *testing.T) {
	conn := openRawAt(t, filepath.Join(t.TempDir(), "fk.db"), 0)
	defer conn.Close()
	bad := migrationFile{version: 9999, name: "9999_bad.sql", sql: foreignKeysOffMarker + "\nINSERT INTO tasks(project_id, task_num, key, title, created_at, updated_at) VALUES (424242, 1, 'X-1', 'orphan', 'n', 'n');"}
	err := applyMigration(conn, bad)
	if err == nil || !strings.Contains(err.Error(), "foreign key violations") {
		t.Fatalf("applyMigration = %v, want foreign key violation", err)
	}
	if n := scalar[int](t, conn, `SELECT COUNT(*) FROM tasks WHERE key = 'X-1'`); n != 0 {
		t.Fatal("violating migration was not rolled back")
	}
	if n := scalar[int](t, conn, `SELECT COUNT(*) FROM schema_migrations WHERE version = 9999`); n != 0 {
		t.Fatal("violating migration was recorded")
	}
	if fk := scalar[int](t, conn, `PRAGMA foreign_keys`); fk != 1 {
		t.Fatalf("foreign_keys = %d after failed migration, want 1", fk)
	}
}
