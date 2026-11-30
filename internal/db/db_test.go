package db

import (
	"path/filepath"
	"testing"
)

func TestOpenAndMigrationsIdempotent(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ptm.db")

	conn, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer conn.Close()

	var journalMode string
	if err := conn.QueryRow(`PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode failed: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("expected journal_mode=wal, got %q", journalMode)
	}

	var fk int
	if err := conn.QueryRow(`PRAGMA foreign_keys;`).Scan(&fk); err != nil {
		t.Fatalf("PRAGMA foreign_keys failed: %v", err)
	}
	if fk != 1 {
		t.Fatalf("expected foreign_keys=1, got %d", fk)
	}

	// Re-open to verify migration idempotency.
	if err := conn.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}
	conn2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("second Open failed: %v", err)
	}
	defer conn2.Close()

	var count int
	if err := conn2.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if count != 3 {
		t.Fatalf("expected 3 migrations applied, got %d", count)
	}
}

func TestDifficultyColumnConstraint(t *testing.T) {
	dir := t.TempDir()
	conn, err := Open(filepath.Join(dir, "diff.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer conn.Close()

	now := "2026-11-28T00:00:00Z"
	if _, err := conn.Exec(`INSERT INTO projects(key, slug, name, created_at, updated_at) VALUES ('LOW', 'lowlight', 'Lowlight', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`
		INSERT INTO tasks(project_id, task_num, key, title, created_at, updated_at)
		VALUES (1, 1, 'LOW-1', 'Default difficulty', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert default difficulty: %v", err)
	}
	var diff string
	if err := conn.QueryRow(`SELECT difficulty FROM tasks WHERE key = 'LOW-1'`).Scan(&diff); err != nil {
		t.Fatal(err)
	}
	if diff != "" {
		t.Fatalf("expected empty default difficulty, got %q", diff)
	}

	if _, err := conn.Exec(`
		INSERT INTO tasks(project_id, task_num, key, title, difficulty, created_at, updated_at)
		VALUES (1, 2, 'LOW-2', 'Invalid difficulty', 'impossible', ?, ?)`, now, now); err == nil {
		t.Fatal("expected CHECK constraint error for invalid difficulty")
	}
}

func TestFTS5TriggersSync(t *testing.T) {
	dir := t.TempDir()
	conn, err := Open(filepath.Join(dir, "fts.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer conn.Close()

	now := "2026-11-28T00:00:00Z"
	_, err = conn.Exec(`INSERT INTO projects(key, slug, name, created_at, updated_at) VALUES ('LOW', 'lowlight', 'Lowlight', ?, ?)`, now, now)
	if err != nil {
		t.Fatalf("insert project: %v", err)
	}
	_, err = conn.Exec(`
		INSERT INTO tasks(project_id, task_num, key, title, description, created_at, updated_at)
		VALUES (1, 1, 'LOW-1', 'Implement comptime evaluator', 'Supports simulated heap allocation', ?, ?)`,
		now, now,
	)
	if err != nil {
		t.Fatalf("insert task: %v", err)
	}

	var matched int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM tasks_fts WHERE tasks_fts MATCH 'simulated'`).Scan(&matched); err != nil {
		t.Fatalf("fts query: %v", err)
	}
	if matched != 1 {
		t.Fatalf("expected 1 fts match after insert, got %d", matched)
	}

	if _, err := conn.Exec(`UPDATE tasks SET description = 'Updated arena allocator', updated_at = ? WHERE id = 1`, now); err != nil {
		t.Fatalf("update task: %v", err)
	}

	if err := conn.QueryRow(`SELECT COUNT(*) FROM tasks_fts WHERE tasks_fts MATCH 'simulated'`).Scan(&matched); err != nil {
		t.Fatalf("fts query old term: %v", err)
	}
	if matched != 0 {
		t.Fatalf("expected 0 fts matches for old term after update, got %d", matched)
	}

	if err := conn.QueryRow(`SELECT COUNT(*) FROM tasks_fts WHERE tasks_fts MATCH 'allocator'`).Scan(&matched); err != nil {
		t.Fatalf("fts query new term: %v", err)
	}
	if matched != 1 {
		t.Fatalf("expected 1 fts match for new term after update, got %d", matched)
	}

	if _, err := conn.Exec(`DELETE FROM tasks WHERE id = 1`); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	if err := conn.QueryRow(`SELECT COUNT(*) FROM tasks_fts WHERE tasks_fts MATCH 'allocator'`).Scan(&matched); err != nil {
		t.Fatalf("fts query after delete: %v", err)
	}
	if matched != 0 {
		t.Fatalf("expected 0 fts matches after delete, got %d", matched)
	}
}

func TestInvalidationRulesTableConstraints(t *testing.T) {
	dir := t.TempDir()
	conn, err := Open(filepath.Join(dir, "rules.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer conn.Close()

	now := "2026-11-30T00:00:00Z"
	if _, err := conn.Exec(`INSERT INTO projects(key, slug, name, created_at, updated_at) VALUES ('PTM', 'ptm', 'PTM', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`
		INSERT INTO tasks(project_id, task_num, key, title, created_at, updated_at)
		VALUES (1, 1, 'PTM-1', 'Source', ?, ?), (1, 2, 'PTM-2', 'Target', ?, ?)`,
		now, now, now, now,
	); err != nil {
		t.Fatal(err)
	}

	// Valid rule insert.
	if _, err := conn.Exec(`
		INSERT INTO task_invalidation_rules(when_task_id, target_task_id, reason, include_done, cascade_dependents, created_at)
		VALUES (1, 2, 'Spec invalidated', 0, 1, ?)`, now); err != nil {
		t.Fatalf("insert valid rule failed: %v", err)
	}

	// Self-reference CHECK constraint fails.
	if _, err := conn.Exec(`
		INSERT INTO task_invalidation_rules(when_task_id, target_task_id, reason, created_at)
		VALUES (1, 1, 'Self', ?)`, now); err == nil {
		t.Fatal("expected CHECK constraint error for self-referencing invalidation rule")
	}

	// Duplicate (when_task_id, target_task_id) UNIQUE constraint fails.
	if _, err := conn.Exec(`
		INSERT INTO task_invalidation_rules(when_task_id, target_task_id, reason, created_at)
		VALUES (1, 2, 'Dup', ?)`, now); err == nil {
		t.Fatal("expected UNIQUE constraint error for duplicate invalidation rule")
	}

	// ON DELETE CASCADE removes rule when source or target task is deleted.
	if _, err := conn.Exec(`DELETE FROM tasks WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	var cnt int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM task_invalidation_rules`).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("expected cascade delete to remove rule, got %d remaining", cnt)
	}
}
