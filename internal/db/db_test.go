package db

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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
	if count != 44 {
		t.Fatalf("expected 44 migrations applied, got %d", count)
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
	if _, err := conn.Exec(`INSERT INTO projects(owner_id, key, slug, name, created_at, updated_at) VALUES (1, 'LOW', 'lowlight', 'Lowlight', ?, ?)`, now, now); err != nil {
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
	_, err = conn.Exec(`INSERT INTO projects(owner_id, key, slug, name, created_at, updated_at) VALUES (1, 'LOW', 'lowlight', 'Lowlight', ?, ?)`, now, now)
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
	if _, err := conn.Exec(`INSERT INTO projects(owner_id, key, slug, name, created_at, updated_at) VALUES (1, 'PTM', 'ptm', 'PTM', ?, ?)`, now, now); err != nil {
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

type fakeFileInfo struct {
	name  string
	isDir bool
}

func (f fakeFileInfo) Name() string { return f.name }
func (f fakeFileInfo) Size() int64  { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode {
	if f.isDir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.isDir }
func (f fakeFileInfo) Sys() any           { return nil }

func TestEnsureDBDirEdgeCasesAndSandboxSimulation(t *testing.T) {
	// 1. Nested missing directory creation succeeds.
	nestedDB := filepath.Join(t.TempDir(), "a", "b", "c", "ptm.db")
	conn, err := Open(nestedDB)
	if err != nil {
		t.Fatalf("Open nested missing dir failed: %v", err)
	}
	_ = conn.Close()

	// 2. Existing regular file at db directory path fails cleanly.
	fileParent := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileParent, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(fileParent, "ptm.db")); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected 'not a directory' error, got %v", err)
	}

	// 3. Broken symlink at db directory path fails cleanly.
	symDir := filepath.Join(t.TempDir(), "broken-link")
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing-target"), symDir); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(symDir, "ptm.db")); err == nil || !strings.Contains(err.Error(), "broken symlink") {
		t.Fatalf("expected 'broken symlink' error, got %v", err)
	}

	// 4. Valid symlink to existing directory succeeds.
	realTarget := filepath.Join(t.TempDir(), "real-dir")
	if err := os.MkdirAll(realTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	validLink := filepath.Join(t.TempDir(), "valid-link")
	if err := os.Symlink(realTarget, validLink); err != nil {
		t.Fatal(err)
	}
	connSym, err := Open(filepath.Join(validLink, "ptm.db"))
	if err != nil {
		t.Fatalf("Open via valid symlink failed: %v", err)
	}
	_ = connSym.Close()

	// 5. Simulate macOS Seatbelt: stat/lstat return EPERM on existing directory; mkdir would return EEXIST.
	mkdirCalled := false
	targetDir := "/sandbox/blocked/ptm"
	permErr, err := ensureDBDirWith(
		targetDir,
		0o755,
		func(string) (os.FileInfo, error) {
			return nil, &os.PathError{Op: "stat", Path: targetDir, Err: syscall.EPERM}
		},
		func(string) (os.FileInfo, error) {
			return nil, &os.PathError{Op: "lstat", Path: targetDir, Err: syscall.EPERM}
		},
		func(string, os.FileMode) error {
			mkdirCalled = true
			return &os.PathError{Op: "mkdir", Path: targetDir, Err: syscall.EEXIST}
		},
	)
	if err != nil {
		t.Fatalf("expected nil err on stat EPERM, got %v", err)
	}
	if !errors.Is(permErr, fs.ErrPermission) {
		t.Fatalf("expected permErr matching fs.ErrPermission, got %v", permErr)
	}
	if mkdirCalled {
		t.Fatal("expected mkdirFn not to be called when stat returns EPERM")
	}

	// Also verify openDB succeeds when DB file is actually openable despite stat(dir) returning EPERM.
	realDBPath := filepath.Join(t.TempDir(), "openable.db")
	connFallback, err := openDB(realDBPath, mainMigrations, func(string, os.FileMode) (error, error) {
		return &os.PathError{Op: "stat", Path: filepath.Dir(realDBPath), Err: syscall.EPERM}, nil
	})
	if err != nil {
		t.Fatalf("expected openDB to succeed when sqlite can open file despite dir stat EPERM, got %v", err)
	}
	_ = connFallback.Close()

	// 6. Simulate missing child directory under a Seatbelt-blocked ancestor.
	parentDir := "/sandbox/blocked"
	subDir := "/sandbox/blocked/sub"
	permErr, err = ensureDBDirWith(
		subDir,
		0o755,
		func(p string) (os.FileInfo, error) {
			if p == subDir {
				return nil, &os.PathError{Op: "stat", Path: p, Err: syscall.ENOENT}
			}
			if p == parentDir {
				return nil, &os.PathError{Op: "stat", Path: p, Err: syscall.EPERM}
			}
			return fakeFileInfo{name: filepath.Base(p), isDir: true}, nil
		},
		func(p string) (os.FileInfo, error) {
			return nil, &os.PathError{Op: "lstat", Path: p, Err: syscall.ENOENT}
		},
		func(p string, _ os.FileMode) error {
			return nil
		},
	)
	if err != nil || permErr != nil {
		t.Fatalf("expected missing subdir under EPERM ancestor to succeed when mkdir succeeds, got permErr=%v err=%v", permErr, err)
	}

	// If mkdir of missing subdir under EPERM ancestor fails (e.g. ENOENT or EROFS), fs.ErrPermission is preserved and "file exists" is never emitted.
	_, err = ensureDBDirWith(
		subDir,
		0o755,
		func(p string) (os.FileInfo, error) {
			if p == subDir {
				return nil, &os.PathError{Op: "stat", Path: p, Err: syscall.ENOENT}
			}
			if p == parentDir {
				return nil, &os.PathError{Op: "stat", Path: p, Err: syscall.EPERM}
			}
			return fakeFileInfo{name: filepath.Base(p), isDir: true}, nil
		},
		func(p string) (os.FileInfo, error) {
			return nil, &os.PathError{Op: "lstat", Path: p, Err: syscall.ENOENT}
		},
		func(p string, _ os.FileMode) error {
			return &os.PathError{Op: "mkdir", Path: p, Err: syscall.EACCES}
		},
	)
	if err == nil || !errors.Is(err, fs.ErrPermission) || strings.Contains(err.Error(), "file exists") {
		t.Fatalf("expected fs.ErrPermission without 'file exists', got %v", err)
	}
}

func TestOpenPermissionDeniedRealFS(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod permission test when running as root")
	}

	// 1. Existing ptm/ directory under a chmod 000 parent directory.
	base := t.TempDir()
	lockedParent := filepath.Join(base, "locked")
	ptmDir := filepath.Join(lockedParent, "ptm")
	if err := os.MkdirAll(ptmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockedParent, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(lockedParent, 0o755)
	})

	_, err := Open(filepath.Join(ptmDir, "ptm.db"))
	if err == nil {
		t.Fatal("expected permission error when opening DB under chmod 000 parent")
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("expected fs.ErrPermission, got %v", err)
	}
	if strings.Contains(err.Error(), "file exists") {
		t.Fatalf("error must not report misleading 'file exists': %v", err)
	}

	// 2. Existing chmod 000 ptm.db inside a readable directory.
	readableDir := filepath.Join(t.TempDir(), "readable")
	if err := os.MkdirAll(readableDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lockedDB := filepath.Join(readableDir, "ptm.db")
	conn, err := Open(lockedDB)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	if err := os.Chmod(lockedDB, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(lockedDB, 0o644)
	})

	_, err = Open(lockedDB)
	if err == nil {
		t.Fatal("expected permission error when opening chmod 000 DB file")
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("expected fs.ErrPermission for locked DB file, got %v", err)
	}
}

func TestOpenUsesWAL(t *testing.T) {
	conn, err := Open(filepath.Join(t.TempDir(), "jm.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer conn.Close()
	var jm string
	if err := conn.QueryRow(`PRAGMA journal_mode;`).Scan(&jm); err != nil {
		t.Fatal(err)
	}
	if jm != "wal" {
		t.Fatalf("journal_mode = %q, want wal", jm)
	}
	var sync int
	if err := conn.QueryRow(`PRAGMA synchronous;`).Scan(&sync); err != nil {
		t.Fatal(err)
	}
	if sync != 1 { // NORMAL
		t.Fatalf("synchronous = %d, want 1 (NORMAL)", sync)
	}
}

// deleteModeDSN opens a database in the rollback-journal mode older ptm builds could use
// (PTM_JOURNAL_MODE=delete), to check that Open moves such a file to WAL.
func deleteModeDSN(path string) string {
	return path + "?_pragma=journal_mode(DELETE)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)"
}

func TestOpenSwitchesExistingDeleteModeDatabaseToWAL(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "switch.db")
	raw, err := sql.Open("sqlite", deleteModeDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateTo(raw, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO projects(owner_id, key, slug, name, created_at, updated_at) VALUES (1, 'SW', 'sw', 'Switch', 'now', 'now')`); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := raw.QueryRow(`PRAGMA journal_mode;`).Scan(&before); err != nil || before != "delete" {
		t.Fatalf("setup journal_mode = %q (%v), want delete", before, err)
	}
	_ = raw.Close()

	conn, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var jm string
	if err := conn.QueryRow(`PRAGMA journal_mode;`).Scan(&jm); err != nil {
		t.Fatal(err)
	}
	if jm != "wal" {
		t.Fatalf("journal_mode = %q, want wal", jm)
	}
	var n int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM projects`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("projects = %d (%v), want 1", n, err)
	}
}

func TestFutureSchemaVersionRejectedAndOverridable(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "future.db")
	conn, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if _, err := conn.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES (999, '2026-12-02T00:00:00Z')`); err != nil {
		t.Fatalf("insert future migration: %v", err)
	}
	_ = conn.Close()

	_, err = Open(dbPath)
	if err == nil {
		t.Fatal("expected error opening database with future schema version")
	}
	if !strings.Contains(err.Error(), "999") || !strings.Contains(err.Error(), "newer") || !strings.Contains(err.Error(), "PTM_ALLOW_NEWER_SCHEMA") {
		t.Fatalf("unexpected error message: %v", err)
	}

	conn2, err := Open(dbPath, AllowNewerSchema(true))
	if err != nil {
		t.Fatalf("expected Open with AllowNewerSchema to succeed, got: %v", err)
	}
	_ = conn2.Close()
}

func TestMigrationBackupWALAndDeleteMode(t *testing.T) {
	// The existing file may be in WAL or, from older builds, in delete mode.
	for mode, dsn := range map[string]func(string) string{"wal": buildDSN, "delete": deleteModeDSN} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "ptm.db")

			rawConn, err := sql.Open("sqlite", dsn(dbPath))
			if err != nil {
				t.Fatalf("sql.Open: %v", err)
			}
			if err := migrateTo(rawConn, 5); err != nil {
				t.Fatalf("migrateTo(5): %v", err)
			}
			now := "2026-12-02T00:00:00Z"
			if _, err := rawConn.Exec(`INSERT INTO projects(owner_id, key, slug, name, created_at, updated_at) VALUES (1, 'BAK', 'bak', 'Backup Test', ?, ?)`, now, now); err != nil {
				t.Fatalf("insert project: %v", err)
			}
			if _, err := rawConn.Exec(`INSERT INTO tasks(project_id, task_num, key, title, created_at, updated_at) VALUES (1, 1, 'BAK-1', 'Before migration', ?, ?)`, now, now); err != nil {
				t.Fatalf("insert task: %v", err)
			}
			if err := rawConn.Close(); err != nil {
				t.Fatalf("close rawConn: %v", err)
			}

			// Reopen with full migrations; should back up v5 before applying 6+.
			conn, err := Open(dbPath)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			_ = conn.Close()

			bakPath := dbPath + ".bak-v5"
			if _, err := os.Stat(bakPath); err != nil {
				t.Fatalf("expected backup file %s: %v", bakPath, err)
			}

			bakConn, err := sql.Open("sqlite", bakPath)
			if err != nil {
				t.Fatalf("open backup: %v", err)
			}
			defer bakConn.Close()

			var title string
			if err := bakConn.QueryRow(`SELECT title FROM tasks WHERE key = 'BAK-1'`).Scan(&title); err != nil {
				t.Fatalf("read task from backup: %v", err)
			}
			if title != "Before migration" {
				t.Fatalf("backup task title = %q, want %q", title, "Before migration")
			}
			var maxVer int
			if err := bakConn.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&maxVer); err != nil {
				t.Fatalf("read schema_migrations from backup: %v", err)
			}
			if maxVer != 5 {
				t.Fatalf("backup schema version = %d, want 5", maxVer)
			}
		})
	}
}

func TestMigrationSkipsBackupForNewAndMemoryDBAndPrunesOld(t *testing.T) {
	// 1. Fresh DB creates no .bak-v* files.
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fresh.db")
	conn, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if matches, _ := filepath.Glob(dbPath + ".bak-v*"); len(matches) != 0 {
		t.Fatalf("expected no backup for fresh DB, got %v", matches)
	}

	// 2. :memory: creates no files.
	memConn, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	_ = memConn.Close()

	// 3. pruneMigrationBackups keeps only maxMigrationBackups newest versions.
	pruneDir := t.TempDir()
	base := filepath.Join(pruneDir, "prune.db")
	for v := 1; v <= 8; v++ {
		p := fmt.Sprintf("%s.bak-v%d", base, v)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pruneMigrationBackups(base, maxMigrationBackups)
	remaining, err := filepath.Glob(base + ".bak-v*")
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != maxMigrationBackups {
		t.Fatalf("expected %d backups remaining, got %d (%v)", maxMigrationBackups, len(remaining), remaining)
	}
	for _, removed := range []int{1, 2, 3} {
		if _, err := os.Stat(fmt.Sprintf("%s.bak-v%d", base, removed)); !os.IsNotExist(err) {
			t.Fatalf("expected old backup v%d to be pruned", removed)
		}
	}
}

func TestMigration013RebuildsAgentsSafely(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "m13.db")

	rawConn, err := sql.Open("sqlite", buildDSN(dbPath))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := applyPragmas(rawConn); err != nil {
		t.Fatalf("applyPragmas: %v", err)
	}
	if err := migrateTo(rawConn, 12); err != nil {
		t.Fatalf("migrateTo(12): %v", err)
	}
	now := "2026-12-09T20:00:00Z"
	if _, err := rawConn.Exec(`INSERT INTO projects(id, owner_id, key, slug, name, created_at, updated_at) VALUES (1, 1, 'TM', 'tm', 'Team', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawConn.Exec(`INSERT INTO tasks(id, project_id, task_num, key, title, status, created_at, updated_at) VALUES (1, 1, 1, 'TM-1', 'Work', 'in_progress', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawConn.Exec(`INSERT INTO agents(id, owner_id, project_id, name, session_key, state, joined_at, last_active_at) VALUES (1, 1, 1, 'blue', 'claude:s1', 'busy', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawConn.Exec(`INSERT INTO task_claims(task_id, agent_id, holder, claimed_at) VALUES (1, 1, 'blue', ?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawConn.Exec(`INSERT INTO agent_files(agent_id, path, exclusive, created_at) VALUES (1, 'a.go', 1, ?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawConn.Exec(`INSERT INTO merge_turns(project_id, branch, agent_id, created_at) VALUES (1, 'main', 1, ?)`, now); err != nil {
		t.Fatal(err)
	}
	if err := rawConn.Close(); err != nil {
		t.Fatal(err)
	}

	conn, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open (apply migration 13): %v", err)
	}
	defer conn.Close()

	var fkViolations int
	rows, err := conn.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		fkViolations++
	}
	_ = rows.Close()
	if fkViolations != 0 {
		t.Fatalf("expected 0 foreign key violations, got %d", fkViolations)
	}

	var claimAgentID int64
	var fileCount, turnCount int
	if err := conn.QueryRow(`SELECT agent_id FROM task_claims WHERE task_id = 1`).Scan(&claimAgentID); err != nil || claimAgentID != 1 {
		t.Fatalf("task_claims broken after v13: agent_id=%d err=%v", claimAgentID, err)
	}
	if err := conn.QueryRow(`SELECT COUNT(*) FROM agent_files WHERE agent_id = 1`).Scan(&fileCount); err != nil || fileCount != 1 {
		t.Fatalf("agent_files count=%d err=%v", fileCount, err)
	}
	if err := conn.QueryRow(`SELECT COUNT(*) FROM merge_turns WHERE agent_id = 1`).Scan(&turnCount); err != nil || turnCount != 1 {
		t.Fatalf("merge_turns count=%d err=%v", turnCount, err)
	}

	if _, err := conn.Exec(`UPDATE agents SET state = 'rate_limited', status_note = 'rate_limit', resume_at = ? WHERE id = 1`, now); err != nil {
		t.Fatalf("failed to set rate_limited after v13: %v", err)
	}
}

func TestVerifyScopeColumnsFreshAndUpgrade(t *testing.T) {
	now := "2026-12-10T00:00:00Z"

	// 1. Fresh DB: defaults and CHECK constraint.
	freshConn, err := Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatalf("Open fresh failed: %v", err)
	}
	defer freshConn.Close()

	if _, err := freshConn.Exec(`INSERT INTO projects(owner_id, key, slug, name, created_at, updated_at) VALUES (1, 'VRF', 'vrf', 'Verify', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := freshConn.Exec(`
		INSERT INTO tasks(project_id, task_num, key, title, created_at, updated_at)
		VALUES (1, 1, 'VRF-1', 'Default verify fields', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert default verify fields: %v", err)
	}
	var cmds, policy string
	if err := freshConn.QueryRow(`SELECT verify_cmds, file_scope_policy FROM tasks WHERE key = 'VRF-1'`).Scan(&cmds, &policy); err != nil {
		t.Fatal(err)
	}
	if cmds != "[]" || policy != "" {
		t.Fatalf("got defaults verify_cmds=%q file_scope_policy=%q, want '[]' and ''", cmds, policy)
	}
	for i, p := range []string{"", "off", "warn", "strict"} {
		k := fmt.Sprintf("VRF-%d", i+2)
		if _, err := freshConn.Exec(`
			INSERT INTO tasks(project_id, task_num, key, title, verify_cmds, file_scope_policy, created_at, updated_at)
			VALUES (1, ?, ?, 'Policy check', '["go test ./..."]', ?, ?, ?)`, i+2, k, p, now, now); err != nil {
			t.Fatalf("insert policy %q: %v", p, err)
		}
	}
	if _, err := freshConn.Exec(`
		INSERT INTO tasks(project_id, task_num, key, title, file_scope_policy, created_at, updated_at)
		VALUES (1, 99, 'VRF-99', 'Bad policy', 'always', ?, ?)`, now, now); err == nil {
		t.Fatal("expected CHECK constraint error for invalid file_scope_policy on fresh DB")
	}

	// 2. Upgraded DB: migrate to v13, insert a task, then upgrade to v14 via Open.
	upgPath := filepath.Join(t.TempDir(), "upgrade.db")
	rawConn, err := sql.Open("sqlite", buildDSN(upgPath))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := applyPragmas(rawConn); err != nil {
		t.Fatalf("applyPragmas: %v", err)
	}
	if err := migrateTo(rawConn, 13); err != nil {
		t.Fatalf("migrateTo(13): %v", err)
	}
	if _, err := rawConn.Exec(`INSERT INTO projects(id, owner_id, key, slug, name, created_at, updated_at) VALUES (1, 1, 'UPG', 'upg', 'Upgrade', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawConn.Exec(`INSERT INTO tasks(id, project_id, task_num, key, title, created_at, updated_at) VALUES (1, 1, 1, 'UPG-1', 'Existing task', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if err := rawConn.Close(); err != nil {
		t.Fatal(err)
	}

	upgConn, err := Open(upgPath)
	if err != nil {
		t.Fatalf("Open (apply migration 14): %v", err)
	}
	defer upgConn.Close()

	if err := upgConn.QueryRow(`SELECT verify_cmds, file_scope_policy FROM tasks WHERE key = 'UPG-1'`).Scan(&cmds, &policy); err != nil {
		t.Fatal(err)
	}
	if cmds != "[]" || policy != "" {
		t.Fatalf("upgraded task got verify_cmds=%q file_scope_policy=%q, want '[]' and ''", cmds, policy)
	}
	if _, err := upgConn.Exec(`UPDATE tasks SET verify_cmds = '["go vet ./...","go test ./..."]', file_scope_policy = 'strict' WHERE key = 'UPG-1'`); err != nil {
		t.Fatalf("update upgraded task verify fields: %v", err)
	}
	if _, err := upgConn.Exec(`UPDATE tasks SET file_scope_policy = 'invalid' WHERE key = 'UPG-1'`); err == nil {
		t.Fatal("expected CHECK constraint error for invalid file_scope_policy on upgraded DB")
	}
}

func TestMigration015TaskTelemetry(t *testing.T) {
	now := "2026-12-10T00:00:00Z"

	// 1. Fresh DB: agents.model default, task_attempts defaults/constraints/FKs.
	freshConn, err := Open(filepath.Join(t.TempDir(), "fresh15.db"))
	if err != nil {
		t.Fatalf("Open fresh failed: %v", err)
	}
	defer freshConn.Close()

	if _, err := freshConn.Exec(`INSERT INTO projects(id, owner_id, key, slug, name, created_at, updated_at) VALUES (1, 1, 'TEL', 'tel', 'Telemetry', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := freshConn.Exec(`INSERT INTO agents(id, owner_id, project_id, name, joined_at, last_active_at) VALUES (1, 1, 1, 'heron', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	var agModel string
	if err := freshConn.QueryRow(`SELECT model FROM agents WHERE id = 1`).Scan(&agModel); err != nil {
		t.Fatal(err)
	}
	if agModel != "" {
		t.Fatalf("expected default agents.model '', got %q", agModel)
	}

	if _, err := freshConn.Exec(`INSERT INTO tasks(id, project_id, task_num, key, title, created_at, updated_at) VALUES (1, 1, 1, 'TEL-1', 'First task', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := freshConn.Exec(`INSERT INTO tasks(id, project_id, task_num, key, title, created_at, updated_at) VALUES (2, 1, 2, 'TEL-2', 'Cascade task', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}

	if _, err := freshConn.Exec(`
		INSERT INTO task_attempts(id, task_id, project_id, attempt_num, agent_id, agent_name, started_at, created_at, updated_at)
		VALUES (1, 1, 1, 1, 1, 'heron', ?, ?, ?)`, now, now, now); err != nil {
		t.Fatalf("valid task_attempts insert failed: %v", err)
	}
	var outcome string
	var dur, inTok, outTok, cachedTok, verifyAtt, escalated int64
	var verifyPassed sql.NullInt64
	var endedAt sql.NullString
	if err := freshConn.QueryRow(`
		SELECT outcome, ended_at, duration_ms, input_tokens, output_tokens, cached_tokens, verify_attempts, verify_passed, escalated
		FROM task_attempts WHERE id = 1
	`).Scan(&outcome, &endedAt, &dur, &inTok, &outTok, &cachedTok, &verifyAtt, &verifyPassed, &escalated); err != nil {
		t.Fatal(err)
	}
	if outcome != "in_progress" || endedAt.Valid || dur != 0 || inTok != 0 || outTok != 0 || cachedTok != 0 || verifyAtt != 0 || verifyPassed.Valid || escalated != 0 {
		t.Fatalf("unexpected task_attempts defaults: outcome=%q ended=%v dur=%d in=%d out=%d cached=%d verifyAtt=%d verifyPassed=%v escalated=%d",
			outcome, endedAt, dur, inTok, outTok, cachedTok, verifyAtt, verifyPassed, escalated)
	}

	// CHECK and UNIQUE constraints.
	badInserts := []struct {
		name string
		sql  string
	}{
		{"invalid outcome", `INSERT INTO task_attempts(task_id, project_id, attempt_num, outcome, started_at, created_at, updated_at) VALUES (1, 1, 2, 'bogus', ?, ?, ?)`},
		{"attempt_num zero", `INSERT INTO task_attempts(task_id, project_id, attempt_num, started_at, created_at, updated_at) VALUES (1, 1, 0, ?, ?, ?)`},
		{"negative duration_ms", `INSERT INTO task_attempts(task_id, project_id, attempt_num, duration_ms, started_at, created_at, updated_at) VALUES (1, 1, 3, -1, ?, ?, ?)`},
		{"negative input_tokens", `INSERT INTO task_attempts(task_id, project_id, attempt_num, input_tokens, started_at, created_at, updated_at) VALUES (1, 1, 4, -1, ?, ?, ?)`},
		{"negative output_tokens", `INSERT INTO task_attempts(task_id, project_id, attempt_num, output_tokens, started_at, created_at, updated_at) VALUES (1, 1, 5, -1, ?, ?, ?)`},
		{"negative cached_tokens", `INSERT INTO task_attempts(task_id, project_id, attempt_num, cached_tokens, started_at, created_at, updated_at) VALUES (1, 1, 6, -1, ?, ?, ?)`},
		{"negative verify_attempts", `INSERT INTO task_attempts(task_id, project_id, attempt_num, verify_attempts, started_at, created_at, updated_at) VALUES (1, 1, 7, -1, ?, ?, ?)`},
		{"verify_passed 2", `INSERT INTO task_attempts(task_id, project_id, attempt_num, verify_passed, started_at, created_at, updated_at) VALUES (1, 1, 8, 2, ?, ?, ?)`},
		{"escalated 2", `INSERT INTO task_attempts(task_id, project_id, attempt_num, escalated, started_at, created_at, updated_at) VALUES (1, 1, 9, 2, ?, ?, ?)`},
		{"duplicate attempt_num", `INSERT INTO task_attempts(task_id, project_id, attempt_num, started_at, created_at, updated_at) VALUES (1, 1, 1, ?, ?, ?)`},
	}
	for _, tc := range badInserts {
		if _, err := freshConn.Exec(tc.sql, now, now, now); err == nil {
			t.Fatalf("expected constraint failure for %s", tc.name)
		}
	}

	// ON DELETE SET NULL on agents: attempt survives with agent_id NULL and agent_name preserved.
	if _, err := freshConn.Exec(`DELETE FROM agents WHERE id = 1`); err != nil {
		t.Fatalf("delete agent: %v", err)
	}
	var agID sql.NullInt64
	var agName string
	if err := freshConn.QueryRow(`SELECT agent_id, agent_name FROM task_attempts WHERE id = 1`).Scan(&agID, &agName); err != nil {
		t.Fatalf("query attempt after agent delete: %v", err)
	}
	if agID.Valid || agName != "heron" {
		t.Fatalf("expected agent_id NULL and agent_name 'heron', got id=%v name=%q", agID, agName)
	}

	// ON DELETE CASCADE on tasks: attempt is removed when its task is deleted.
	if _, err := freshConn.Exec(`
		INSERT INTO task_attempts(id, task_id, project_id, attempt_num, started_at, created_at, updated_at)
		VALUES (2, 2, 1, 1, ?, ?, ?)`, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := freshConn.Exec(`DELETE FROM tasks WHERE id = 2`); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	var cnt int
	if err := freshConn.QueryRow(`SELECT COUNT(*) FROM task_attempts WHERE task_id = 2`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("expected attempt cascade delete, count=%d err=%v", cnt, err)
	}

	// 2. Upgrade DB from v14 to v15 with existing project, task, and agent rows.
	upgPath := filepath.Join(t.TempDir(), "upgrade15.db")
	rawConn, err := sql.Open("sqlite", buildDSN(upgPath))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := applyPragmas(rawConn); err != nil {
		t.Fatalf("applyPragmas: %v", err)
	}
	if err := migrateTo(rawConn, 14); err != nil {
		t.Fatalf("migrateTo(14): %v", err)
	}
	if _, err := rawConn.Exec(`INSERT INTO projects(id, owner_id, key, slug, name, created_at, updated_at) VALUES (1, 1, 'UPG', 'upg', 'Upgrade', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawConn.Exec(`INSERT INTO tasks(id, project_id, task_num, key, title, created_at, updated_at) VALUES (1, 1, 1, 'UPG-1', 'Existing task', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawConn.Exec(`INSERT INTO agents(id, owner_id, project_id, name, provider, joined_at, last_active_at) VALUES (1, 1, 1, 'cedar', 'claude', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if err := rawConn.Close(); err != nil {
		t.Fatal(err)
	}

	upgConn, err := Open(upgPath)
	if err != nil {
		t.Fatalf("Open (apply migration 15): %v", err)
	}
	defer upgConn.Close()

	fkRows, err := upgConn.Query(`PRAGMA foreign_key_check;`)
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	if fkRows.Next() {
		_ = fkRows.Close()
		t.Fatal("expected zero foreign_key_check violations after v15 upgrade")
	}
	if err := fkRows.Err(); err != nil {
		_ = fkRows.Close()
		t.Fatal(err)
	}
	_ = fkRows.Close()

	if err := upgConn.QueryRow(`SELECT model FROM agents WHERE id = 1`).Scan(&agModel); err != nil {
		t.Fatal(err)
	}
	if agModel != "" {
		t.Fatalf("expected upgraded agent model '', got %q", agModel)
	}
	if _, err := upgConn.Exec(`UPDATE agents SET model = 'claude-sonnet-4-6' WHERE id = 1`); err != nil {
		t.Fatalf("update upgraded agent model: %v", err)
	}
	if _, err := upgConn.Exec(`
		INSERT INTO task_attempts(task_id, project_id, attempt_num, agent_id, agent_name, provider, model, outcome, started_at, created_at, updated_at)
		VALUES (1, 1, 1, 1, 'cedar', 'claude', 'claude-sonnet-4-6', 'done', ?, ?, ?)`, now, now, now); err != nil {
		t.Fatalf("insert into task_attempts after upgrade: %v", err)
	}
}

func TestMigration016Dispatch(t *testing.T) {
	now := "2026-12-10T00:00:00Z"
	upgPath := filepath.Join(t.TempDir(), "upgrade16.db")
	rawConn, err := sql.Open("sqlite", buildDSN(upgPath))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := applyPragmas(rawConn); err != nil {
		t.Fatalf("applyPragmas: %v", err)
	}
	if err := migrateTo(rawConn, 15); err != nil {
		t.Fatalf("migrateTo(15): %v", err)
	}
	for _, q := range []string{
		`INSERT INTO projects(id, owner_id, key, slug, name, created_at, updated_at) VALUES (1, 1, 'UPG', 'upg', 'Upgrade', '` + now + `', '` + now + `')`,
		`INSERT INTO tasks(id, project_id, task_num, key, title, created_at, updated_at) VALUES (1, 1, 1, 'UPG-1', 'Existing', '` + now + `', '` + now + `')`,
	} {
		if _, err := rawConn.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := rawConn.Close(); err != nil {
		t.Fatal(err)
	}

	// Stop at 16: migration 17 reshapes model_profiles and dispatch_runs (TestMigration017ModelLadder).
	conn, err := sql.Open("sqlite", buildDSN(upgPath))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer conn.Close()
	if err := applyPragmas(conn); err != nil {
		t.Fatalf("applyPragmas: %v", err)
	}
	if err := migrateTo(conn, 16); err != nil {
		t.Fatalf("migrateTo(16): %v", err)
	}
	var fk int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&fk); err != nil || fk != 0 {
		t.Fatalf("foreign_key_check after v16: %d %v", fk, err)
	}

	ok := []string{
		`INSERT INTO dispatch_settings(project_id, owner_id, updated_at) VALUES (1, 1, '` + now + `')`,
		`INSERT INTO model_profiles(owner_id, tier, provider, model_slug, created_at, updated_at) VALUES (1, 'fast', 'claude', 'm', '` + now + `', '` + now + `')`,
		`INSERT INTO model_profiles(owner_id, project_id, tier, provider, model_slug, created_at, updated_at) VALUES (1, 1, 'fast', 'claude', 'm', '` + now + `', '` + now + `')`,
		`INSERT INTO provider_health(owner_id, provider, updated_at) VALUES (1, 'claude', '` + now + `')`,
		`INSERT INTO machine_capabilities(owner_id, machine, updated_at) VALUES (1, 'mac', '` + now + `')`,
		`INSERT INTO dispatch_runs(id, owner_id, project_id, task_id, created_at, updated_at) VALUES (1, 1, 1, 1, '` + now + `', '` + now + `')`,
		`INSERT INTO link_commands(id, owner_id, machine, run_id, kind, created_at) VALUES ('cmd_1', 1, 'mac', 1, 'script.run', '` + now + `')`,
	}
	for _, q := range ok {
		if _, err := conn.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var mode, state, risk, status string
	if err := conn.QueryRow(`SELECT mode FROM dispatch_settings WHERE project_id = 1`).Scan(&mode); err != nil || mode != "manual" {
		t.Fatalf("default mode %q %v", mode, err)
	}
	if err := conn.QueryRow(`SELECT state, risk_level FROM dispatch_runs WHERE id = 1`).Scan(&state, &risk); err != nil || state != "queued" || risk != "R1" {
		t.Fatalf("run defaults %q %q %v", state, risk, err)
	}
	if err := conn.QueryRow(`SELECT status FROM link_commands WHERE id = 'cmd_1'`).Scan(&status); err != nil || status != "queued" {
		t.Fatalf("command default %q %v", status, err)
	}

	bad := []string{
		`INSERT INTO dispatch_settings(project_id, owner_id, mode, updated_at) VALUES (1, 1, 'yolo', '` + now + `')`,
		// Global profile slot is unique even though project_id is NULL.
		`INSERT INTO model_profiles(owner_id, tier, provider, model_slug, created_at, updated_at) VALUES (1, 'fast', 'claude', 'm', '` + now + `', '` + now + `')`,
		`INSERT INTO model_profiles(owner_id, tier, provider, model_slug, created_at, updated_at) VALUES (1, 'zero', 'x', 'y', '` + now + `', '` + now + `')`,
		`INSERT INTO dispatch_runs(owner_id, project_id, task_id, state, created_at, updated_at) VALUES (1, 1, 1, 'bogus', '` + now + `', '` + now + `')`,
		`INSERT INTO dispatch_runs(owner_id, project_id, task_id, risk_level, created_at, updated_at) VALUES (1, 1, 1, 'R4', '` + now + `', '` + now + `')`,
		`INSERT INTO dispatch_runs(owner_id, project_id, task_id, created_at, updated_at) VALUES (1, 1, 999, '` + now + `', '` + now + `')`,
		`INSERT INTO link_commands(id, owner_id, machine, kind, status, created_at) VALUES ('cmd_2', 1, 'mac', 'x', 'lost', '` + now + `')`,
		`INSERT INTO provider_health(owner_id, provider, state, updated_at) VALUES (1, 'codex', 'sad', '` + now + `')`,
	}
	for _, q := range bad {
		if _, err := conn.Exec(q); err == nil {
			t.Fatalf("accepted: %s", q)
		}
	}

	// Deleting the task cascades its runs; the command keeps its row with run_id cleared.
	if _, err := conn.Exec(`DELETE FROM tasks WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	var runs int
	var runID sql.NullInt64
	conn.QueryRow(`SELECT COUNT(*) FROM dispatch_runs`).Scan(&runs)
	conn.QueryRow(`SELECT run_id FROM link_commands WHERE id = 'cmd_1'`).Scan(&runID)
	if runs != 0 || runID.Valid {
		t.Fatalf("cascade: runs=%d run_id=%v", runs, runID)
	}
}

func TestMigration017ModelLadder(t *testing.T) {
	now := "2026-12-10T00:00:00Z"
	upgPath := filepath.Join(t.TempDir(), "upgrade17.db")
	rawConn, err := sql.Open("sqlite", buildDSN(upgPath))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := applyPragmas(rawConn); err != nil {
		t.Fatalf("applyPragmas: %v", err)
	}
	if err := migrateTo(rawConn, 16); err != nil {
		t.Fatalf("migrateTo(16): %v", err)
	}
	for _, q := range []string{
		`INSERT INTO projects(id, owner_id, key, slug, name, created_at, updated_at) VALUES (1, 1, 'UPG', 'upg', 'Upgrade', '` + now + `', '` + now + `')`,
		`INSERT INTO tasks(id, project_id, task_num, key, title, created_at, updated_at) VALUES (1, 1, 1, 'UPG-1', 'Existing', '` + now + `', '` + now + `')`,
		`INSERT INTO dispatch_settings(project_id, owner_id, updated_at) VALUES (1, 1, '` + now + `')`,
		`INSERT INTO model_profiles(owner_id, tier, provider, model_slug, source, created_at, updated_at) VALUES (1, 'fast', 'claude', 'seeded', 'default', '` + now + `', '` + now + `')`,
		`INSERT INTO model_profiles(owner_id, tier, provider, model_slug, created_at, updated_at) VALUES (1, 'strong', 'ollama', 'mine', '` + now + `', '` + now + `')`,
		`INSERT INTO dispatch_runs(id, owner_id, project_id, task_id, model_tier, created_at, updated_at) VALUES (1, 1, 1, 1, 'zero', '` + now + `', '` + now + `')`,
		`INSERT INTO dispatch_runs(id, owner_id, project_id, task_id, model_tier, created_at, updated_at) VALUES (2, 1, 1, 1, 'fast', '` + now + `', '` + now + `')`,
		`INSERT INTO link_commands(id, owner_id, machine, run_id, kind, created_at) VALUES ('cmd_1', 1, 'mac', 2, 'script.run', '` + now + `')`,
	} {
		if _, err := rawConn.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := rawConn.Close(); err != nil {
		t.Fatal(err)
	}

	conn, err := Open(upgPath)
	if err != nil {
		t.Fatalf("Open (apply migration 17): %v", err)
	}
	defer conn.Close()
	var fk int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&fk); err != nil || fk != 0 {
		t.Fatalf("foreign_key_check after v17: %d %v", fk, err)
	}
	// Old tier seeds are dropped (reseeded as the ladder); user profiles keep a mapped band.
	var n, band int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM model_profiles WHERE source = 'default'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("default profiles left: %d %v", n, err)
	}
	if err := conn.QueryRow(`SELECT band FROM model_profiles WHERE model_slug = 'mine'`).Scan(&band); err != nil || band != 7 {
		t.Fatalf("user profile band %d %v", band, err)
	}
	for id, want := range map[int]int{1: 0, 2: 1} {
		if err := conn.QueryRow(`SELECT band FROM dispatch_runs WHERE id = ?`, id).Scan(&band); err != nil || band != want {
			t.Fatalf("run %d band %d %v", id, band, err)
		}
	}
	var approve, consult int
	if err := conn.QueryRow(`SELECT approve_from_expense, consult_band FROM dispatch_settings WHERE project_id = 1`).Scan(&approve, &consult); err != nil || approve != 5 || consult != 6 {
		t.Fatalf("settings %d %d %v", approve, consult, err)
	}

	ok := []string{
		`INSERT INTO model_profiles(owner_id, band, provider, model_slug, effort, created_at, updated_at) VALUES (1, 2, 'claude', 'h', 'high', '` + now + `', '` + now + `')`,
		`INSERT INTO model_profiles(owner_id, band, provider, model_slug, effort, created_at, updated_at) VALUES (1, 2, 'claude', 'h', 'xhigh', '` + now + `', '` + now + `')`,
	}
	for _, q := range ok {
		if _, err := conn.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	bad := []string{
		`INSERT INTO model_profiles(owner_id, band, provider, model_slug, effort, created_at, updated_at) VALUES (1, 3, 'claude', 'h', 'high', '` + now + `', '` + now + `')`,
		`INSERT INTO model_profiles(owner_id, band, provider, model_slug, created_at, updated_at) VALUES (1, 10, 'x', 'y', '` + now + `', '` + now + `')`,
		`INSERT INTO model_profiles(owner_id, band, provider, model_slug, effort, created_at, updated_at) VALUES (1, 1, 'x', 'y', 'turbo', '` + now + `', '` + now + `')`,
		`INSERT INTO dispatch_runs(owner_id, project_id, task_id, band, created_at, updated_at) VALUES (1, 1, 1, 10, '` + now + `', '` + now + `')`,
		`UPDATE dispatch_settings SET approve_from_expense = 0`,
		`UPDATE dispatch_settings SET consult_band = 10`,
		`UPDATE dispatch_settings SET allow_training_free_tiers = 2`,
		`UPDATE model_profiles SET trains_on_data = 2`,
	}
	for _, q := range bad {
		if _, err := conn.Exec(q); err == nil {
			t.Fatalf("expected constraint failure: %s", q)
		}
	}
}

// TestMigration020ExpenseTier upgrades a v19 database: seeded profiles get the tier of their
// model and effort, the user's own stay unknown (PTM-334).
func TestMigration020ExpenseTier(t *testing.T) {
	now := "2026-12-10T00:00:00Z"
	upgPath := filepath.Join(t.TempDir(), "upgrade20.db")
	rawConn, err := sql.Open("sqlite", buildDSN(upgPath))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := applyPragmas(rawConn); err != nil {
		t.Fatalf("applyPragmas: %v", err)
	}
	if err := migrateTo(rawConn, 19); err != nil {
		t.Fatalf("migrateTo(19): %v", err)
	}
	// The spec's expense ladder, by the tier each seeded model/effort lands in.
	tiers := map[int]string{
		1: "claude-haiku-5-5/low claude-haiku-5-5/medium claude-haiku-5-5/high claude-haiku-5-5/xhigh",
		2: "gemini-4-hydrogen/low gemini-4-hydrogen/medium claude-sonnet-5-5/low gemini-4-neon/low",
		3: "gemini-4-hydrogen/high claude-sonnet-5-5/medium claude-sonnet-5-5/high claude-opus-5-5/low gemini-4-neon/medium gemini-4-carbon/low",
		4: "gemini-4-hydrogen/xhigh claude-sonnet-5-5/xhigh claude-opus-5-5/medium gemini-4-neon/high gemini-4-carbon/medium",
		5: "claude-opus-5-5/high claude-opus-5-5/xhigh gemini-4-neon/xhigh gemini-4-carbon/high",
	}
	insert := `INSERT INTO model_profiles(owner_id, band, provider, model_slug, effort, source, created_at, updated_at) VALUES (1, 4, ?, ?, ?, ?, ?, ?)`
	for _, list := range tiers {
		for _, slot := range strings.Fields(list) {
			slug, effort, _ := strings.Cut(slot, "/")
			if _, err := rawConn.Exec(insert, "claude", slug, effort, "default", now, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := rawConn.Exec(insert, "mine", "claude-opus-5-5", "high", "user", now, now); err != nil {
		t.Fatal(err)
	}
	if err := rawConn.Close(); err != nil {
		t.Fatal(err)
	}

	conn, err := Open(upgPath)
	if err != nil {
		t.Fatalf("Open (apply migration 20): %v", err)
	}
	defer conn.Close()
	for want, list := range tiers {
		for _, slot := range strings.Fields(list) {
			slug, effort, _ := strings.Cut(slot, "/")
			var got sql.NullInt64
			if err := conn.QueryRow(`SELECT expense_tier FROM model_profiles WHERE source = 'default' AND model_slug = ? AND effort = ?`,
				slug, effort).Scan(&got); err != nil || got.Int64 != int64(want) {
				t.Errorf("%s: tier %v %v, want %d", slot, got, err, want)
			}
		}
	}
	var mine sql.NullInt64
	if err := conn.QueryRow(`SELECT expense_tier FROM model_profiles WHERE source = 'user'`).Scan(&mine); err != nil || mine.Valid {
		t.Fatalf("user profile tier %v %v", mine, err)
	}
}

// TestMigration018ModelUsage upgrades a v17 database with an attempt in it (PTM-341).
func TestMigration018ModelUsage(t *testing.T) {
	now := "2026-12-10T00:00:00Z"
	upgPath := filepath.Join(t.TempDir(), "upgrade18.db")
	rawConn, err := sql.Open("sqlite", buildDSN(upgPath))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := applyPragmas(rawConn); err != nil {
		t.Fatalf("applyPragmas: %v", err)
	}
	if err := migrateTo(rawConn, 17); err != nil {
		t.Fatalf("migrateTo(17): %v", err)
	}
	for _, q := range []string{
		`INSERT INTO projects(id, owner_id, key, slug, name, created_at, updated_at) VALUES (1, 1, 'UPG', 'upg', 'Upgrade', '` + now + `', '` + now + `')`,
		`INSERT INTO tasks(id, project_id, task_num, key, title, created_at, updated_at) VALUES (1, 1, 1, 'UPG-1', 'Existing', '` + now + `', '` + now + `')`,
		`INSERT INTO tasks(id, project_id, task_num, key, title, created_at, updated_at) VALUES (2, 1, 2, 'UPG-2', 'Doomed', '` + now + `', '` + now + `')`,
		`INSERT INTO task_attempts(id, task_id, project_id, attempt_num, model, output_tokens, started_at, created_at, updated_at) VALUES (1, 1, 1, 1, 'm', 42, '` + now + `', '` + now + `', '` + now + `')`,
	} {
		if _, err := rawConn.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := rawConn.Close(); err != nil {
		t.Fatal(err)
	}

	conn, err := Open(upgPath)
	if err != nil {
		t.Fatalf("Open (apply migration 18): %v", err)
	}
	defer conn.Close()
	var fk int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&fk); err != nil || fk != 0 {
		t.Fatalf("foreign_key_check after v18: %d %v", fk, err)
	}
	// The existing attempt keeps its data and gets the new columns' defaults.
	var effort string
	var out, cacheWrite int
	if err := conn.QueryRow(`SELECT effort, output_tokens, cache_write_tokens FROM task_attempts WHERE id = 1`).Scan(&effort, &out, &cacheWrite); err != nil ||
		effort != "" || out != 42 || cacheWrite != 0 {
		t.Fatalf("attempt after v18: %q %d %d %v", effort, out, cacheWrite, err)
	}

	usage := func(task string) string {
		return `INSERT INTO model_usage(project_id, task_id, day, model, output_tokens, updated_at) VALUES (1, ` + task + `, '2026-12-10', 'm', 5, '` + now + `')`
	}
	for _, q := range []string{usage("NULL"), usage("1"), usage("2")} {
		if _, err := conn.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	bad := []string{
		`UPDATE task_attempts SET cache_write_tokens = -1 WHERE id = 1`,
		`INSERT INTO model_usage(project_id, day, input_tokens, updated_at) VALUES (1, 'd', -1, '` + now + `')`,
		`INSERT INTO model_usage(project_id, day, cache_write_tokens, updated_at) VALUES (1, 'd', -1, '` + now + `')`,
		`INSERT INTO model_usage(project_id, day, requests, updated_at) VALUES (1, 'd', -1, '` + now + `')`,
		`INSERT INTO model_usage(project_id, day, updated_at) VALUES (99, 'd', '` + now + `')`,
	}
	for _, q := range bad {
		if _, err := conn.Exec(q); err == nil {
			t.Fatalf("expected constraint failure: %s", q)
		}
	}

	// Deleting a task keeps its usage (task_id SET NULL); deleting the project removes it all.
	if _, err := conn.Exec(`DELETE FROM tasks WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM model_usage WHERE task_id IS NULL`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("task-less usage after task delete: %d %v", n, err)
	}
	if _, err := conn.Exec(`DELETE FROM projects WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`SELECT COUNT(*) FROM model_usage`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("usage after project delete: %d %v", n, err)
	}
}

// TestMigration022AllowTraining upgrades a v21 database: every project's settings row is
// switched to allow models that train on data (PTM-351).
func TestMigration022AllowTraining(t *testing.T) {
	now := "2026-12-10T00:00:00Z"
	upgPath := filepath.Join(t.TempDir(), "upgrade22.db")
	rawConn, err := sql.Open("sqlite", buildDSN(upgPath))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := applyPragmas(rawConn); err != nil {
		t.Fatalf("applyPragmas: %v", err)
	}
	if err := migrateTo(rawConn, 21); err != nil {
		t.Fatalf("migrateTo(21): %v", err)
	}
	for _, q := range []string{
		`INSERT INTO projects(id, owner_id, key, slug, name, created_at, updated_at) VALUES (1, 1, 'UPG', 'upg', 'Upgrade', '` + now + `', '` + now + `')`,
		`INSERT INTO dispatch_settings(project_id, owner_id, updated_at) VALUES (1, 1, '` + now + `')`,
	} {
		if _, err := rawConn.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var allow int
	if err := rawConn.QueryRow(`SELECT allow_training_free_tiers FROM dispatch_settings`).Scan(&allow); err != nil || allow != 0 {
		t.Fatalf("before: %d %v", allow, err)
	}
	if err := rawConn.Close(); err != nil {
		t.Fatal(err)
	}
	conn, err := Open(upgPath)
	if err != nil {
		t.Fatalf("Open (apply migration 22): %v", err)
	}
	defer conn.Close()
	if err := conn.QueryRow(`SELECT allow_training_free_tiers FROM dispatch_settings`).Scan(&allow); err != nil || allow != 1 {
		t.Fatalf("after: %d %v", allow, err)
	}
}

// TestMigration044UsageLedger upgrades a v43 database: open runs are linked to their live agent,
// usage to the run of its attempt, and totals that were only stated enter the ledger once.
func TestMigration044UsageLedger(t *testing.T) {
	now := "2026-12-10T00:00:00Z"
	path := filepath.Join(t.TempDir(), "upgrade44.db")
	raw, err := sql.Open("sqlite", buildDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := applyPragmas(raw); err != nil {
		t.Fatal(err)
	}
	if err := migrateTo(raw, 43); err != nil {
		t.Fatal(err)
	}
	at := `'` + now + `'`
	task := func(id string) string {
		return `INSERT INTO tasks(id, project_id, task_num, key, title, created_at, updated_at) VALUES (` + id + `, 1, ` + id + `, 'UPG-` + id + `', 't', ` + at + `, ` + at + `)`
	}
	attempt := func(id, taskID, run, out string) string {
		return `INSERT INTO task_attempts(id, task_id, project_id, attempt_num, agent_name, provider, model, output_tokens, dispatch_run_id, started_at, ended_at, created_at, updated_at)
			VALUES (` + id + `, ` + taskID + `, 1, ` + id + `, 'heron', 'claude', 'm', ` + out + `, ` + run + `, '2026-12-08T23:00:00Z', '2026-12-09T01:00:00Z', ` + at + `, ` + at + `)`
	}
	usage := func(taskID, attemptID, out string) string {
		return `INSERT INTO model_usage(project_id, task_id, attempt_id, day, output_tokens, updated_at) VALUES (1, ` + taskID + `, ` + attemptID + `, '2026-12-10', ` + out + `, ` + at + `)`
	}
	run := func(id, taskID, state, agent string) string {
		return `INSERT INTO dispatch_runs(id, owner_id, project_id, task_id, state, agent_name, created_at, updated_at) VALUES (` + id + `, 1, 1, ` + taskID + `, '` + state + `', '` + agent + `', ` + at + `, ` + at + `)`
	}
	for _, q := range []string{
		`INSERT INTO projects(id, owner_id, key, slug, name, created_at, updated_at) VALUES (1, 1, 'UPG', 'upg', 'Upgrade', ` + at + `, ` + at + `)`,
		`INSERT INTO agents(id, owner_id, project_id, name, joined_at, last_active_at, left_at) VALUES (1, 1, 1, 'd-1', ` + at + `, ` + at + `, ` + at + `)`,
		`INSERT INTO agents(id, owner_id, project_id, name, joined_at, last_active_at) VALUES (2, 1, 1, 'd-1', ` + at + `, ` + at + `)`,
		task("1"), task("2"), task("3"),
		run("1", "1", "running", "D-1"), run("2", "2", "succeeded", "d-1"),
		attempt("1", "1", "1", "42"), usage("1", "1", "42"), // measured
		attempt("2", "2", "2", "7"),                             // stated only
		attempt("3", "3", "NULL", "9"), usage("3", "NULL", "9"), // counted before usage named its attempt
		attempt("4", "2", "NULL", "0"),
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	conn, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, q := range []string{
		`SELECT COUNT(*) = 0 FROM pragma_foreign_key_check`,
		`SELECT agent_id = 2 FROM dispatch_runs WHERE id = 1`,
		`SELECT agent_id IS NULL FROM dispatch_runs WHERE id = 2`,
		`SELECT COUNT(*) = 3 AND SUM(output_tokens) = 58 FROM model_usage`,
		`SELECT dispatch_run_id = 1 AND reported = 0 FROM model_usage WHERE attempt_id = 1`,
		`SELECT dispatch_run_id = 2 AND reported = 1 AND output_tokens = 7 AND day = '2026-12-09' AND agent_name = 'heron' FROM model_usage WHERE attempt_id = 2`,
	} {
		var ok bool
		if err := conn.QueryRow(q).Scan(&ok); err != nil || !ok {
			t.Errorf("%s: %v %v", q, ok, err)
		}
	}
	if _, err := conn.Exec(`INSERT INTO model_usage(project_id, day, attempt_id, reported, updated_at) VALUES (1, 'd', 2, 1, ` + at + `)`); err == nil {
		t.Error("an attempt has two reported rows")
	}
}
