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
	if count != 14 {
		t.Fatalf("expected 14 migrations applied, got %d", count)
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
	connFallback, err := openDB(realDBPath, JournalWAL, mainMigrations, func(string, os.FileMode) (error, error) {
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

func TestOpenWithJournalModes(t *testing.T) {
	cases := map[string]struct {
		mode        string
		wantJournal string
		wantSync    int // 1 = NORMAL, 2 = FULL
	}{
		"default":  {"", "wal", 1},
		"wal":      {"WAL", "wal", 1},
		"delete":   {"delete", "delete", 2},
		"truncate": {" Truncate ", "truncate", 2},
		"persist":  {"persist", "persist", 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			conn, err := OpenWithOptions(filepath.Join(t.TempDir(), "jm.db"), Options{JournalMode: tc.mode})
			if err != nil {
				t.Fatalf("OpenWithOptions: %v", err)
			}
			defer conn.Close()
			var jm string
			if err := conn.QueryRow(`PRAGMA journal_mode;`).Scan(&jm); err != nil {
				t.Fatal(err)
			}
			if jm != tc.wantJournal {
				t.Fatalf("journal_mode = %q, want %q", jm, tc.wantJournal)
			}
			var sync int
			if err := conn.QueryRow(`PRAGMA synchronous;`).Scan(&sync); err != nil {
				t.Fatal(err)
			}
			if sync != tc.wantSync {
				t.Fatalf("synchronous = %d, want %d", sync, tc.wantSync)
			}
		})
	}
}

func TestOpenWithInvalidJournalMode(t *testing.T) {
	_, err := OpenWithOptions(filepath.Join(t.TempDir(), "bad.db"), Options{JournalMode: "memory"})
	if err == nil || !strings.Contains(err.Error(), "invalid journal mode") {
		t.Fatalf("expected invalid journal mode error, got %v", err)
	}
}

func TestOpenSwitchesExistingWALDatabaseToDelete(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "switch.db")
	conn, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO projects(owner_id, key, slug, name, created_at, updated_at) VALUES (1, 'SW', 'sw', 'Switch', 'now', 'now')`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	conn2, err := OpenWithOptions(dbPath, Options{JournalMode: JournalDelete})
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	var jm string
	if err := conn2.QueryRow(`PRAGMA journal_mode;`).Scan(&jm); err != nil {
		t.Fatal(err)
	}
	if jm != "delete" {
		t.Fatalf("journal_mode = %q, want delete", jm)
	}
	var n int
	if err := conn2.QueryRow(`SELECT COUNT(*) FROM projects`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("projects = %d (%v), want 1", n, err)
	}
	if _, err := os.Stat(dbPath + "-wal"); err == nil {
		if info, _ := os.Stat(dbPath + "-wal"); info.Size() > 0 {
			t.Fatalf("expected no leftover WAL content after switching to delete mode")
		}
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

	t.Setenv("PTM_ALLOW_NEWER_SCHEMA", "1")
	conn2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("expected Open with PTM_ALLOW_NEWER_SCHEMA=1 to succeed, got: %v", err)
	}
	_ = conn2.Close()
}

func TestMigrationBackupWALAndDeleteMode(t *testing.T) {
	for _, mode := range []string{JournalWAL, JournalDelete} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "ptm.db")

			rawConn, err := sql.Open("sqlite", buildDSN(dbPath, mode))
			if err != nil {
				t.Fatalf("sql.Open: %v", err)
			}
			if err := applyPragmas(rawConn, mode); err != nil {
				t.Fatalf("applyPragmas: %v", err)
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
			conn, err := OpenWithOptions(dbPath, Options{JournalMode: mode})
			if err != nil {
				t.Fatalf("OpenWithOptions: %v", err)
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

	rawConn, err := sql.Open("sqlite", buildDSN(dbPath, JournalWAL))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := applyPragmas(rawConn, JournalWAL); err != nil {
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
	rawConn, err := sql.Open("sqlite", buildDSN(upgPath, JournalWAL))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := applyPragmas(rawConn, JournalWAL); err != nil {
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
