package db

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// PTM-20: several processes opening a brand-new database at once must all succeed, and
// each migration must be applied exactly once (BEGIN IMMEDIATE + in-tx applied check).
func TestConcurrentColdStartMigrations(t *testing.T) {
	for round := 0; round < 5; round++ {
		path := filepath.Join(t.TempDir(), "cold.db")
		const openers = 8
		var wg sync.WaitGroup
		errs := make(chan error, openers)
		start := make(chan struct{})
		for i := 0; i < openers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				conn, err := Open(path) // separate *sql.DB each, like separate CLI processes
				if err != nil {
					errs <- err
					return
				}
				_ = conn.Close()
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: concurrent cold-start Open failed: %v", round, err)
		}

		conn, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		migrations, err := loadMigrations()
		if err != nil {
			t.Fatal(err)
		}
		var rows, distinct int
		if err := conn.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT version) FROM schema_migrations`).Scan(&rows, &distinct); err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
		if rows != len(migrations) || distinct != len(migrations) {
			t.Fatalf("round %d: want %d migrations applied once, got rows=%d distinct=%d", round, len(migrations), rows, distinct)
		}
	}
}

// PTM-986: a server that starts while another one migrates waits for it, also longer than the
// busy_timeout of ordinary writes.
func TestOpenWaitsForASlowMigration(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "slow.db")
	other := openRawAt(t, path, 46)
	defer other.Close()
	tx, err := other.Begin() // immediate: holds the write lock, as a migration does
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(6500*time.Millisecond, func() { _ = tx.Rollback() })
	conn, err := Open(path)
	if err != nil {
		t.Fatalf("Open during a migration: %v", err)
	}
	defer conn.Close()
	var timeout int
	if err := conn.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil || timeout != 5000 {
		t.Errorf("busy_timeout after Open: %d %v", timeout, err)
	}
}

// PTM-986: a server that read the old version before another one migrated must not replace the
// backup made before the migration with a copy from after it.
func TestALateBackupDoesNotReplaceTheFirst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "late.db")
	conn := openRawAt(t, path, 46)
	defer conn.Close()
	backup := path + ".bak-v45"
	if err := os.WriteFile(backup, []byte("version 45"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := backupBeforeMigrate(conn, path, 45); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(backup); err != nil || string(b) != "version 45" {
		t.Errorf("the backup was replaced: %d bytes, %v", len(b), err)
	}
	if left, _ := filepath.Glob(path + ".bak-*.tmp"); len(left) != 0 {
		t.Errorf("left behind: %q", left)
	}
}
