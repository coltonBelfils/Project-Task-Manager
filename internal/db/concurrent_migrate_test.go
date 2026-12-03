package db

import (
	"path/filepath"
	"sync"
	"testing"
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
