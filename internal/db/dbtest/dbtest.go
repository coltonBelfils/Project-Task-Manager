// Package dbtest opens migrated databases for tests quickly.
//
// Running all migrations takes ~0.3s on the Pi and several seconds on a macOS CI runner with
// -race, which pushed packages that open a database per test toward go test's 10-minute
// timeout (PTM-483, PTM-946). Tests copy a database migrated once per test binary instead;
// db.Open on the copy finds nothing to migrate. internal/db's own tests still cover migrating
// from scratch.
package dbtest

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"ptm/internal/db"
)

// template is a migrated, empty database file.
var template = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "ptm-template-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "template.db")
	conn, err := db.Open(path)
	if err != nil {
		return nil, err
	}
	// Fold the WAL into the main file so that one file is the whole database.
	_, err = conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	if cerr := conn.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

// File writes a new, fully migrated database to path, for tests of code that opens its database
// itself. A file that is already there is left alone.
func File(t testing.TB, path string) {
	t.Helper()
	raw, err := template()
	if err != nil {
		t.Fatalf("migrate template db: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return
	}
	if err != nil {
		t.Fatalf("create test db: %v", err)
	}
	_, err = f.Write(raw)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatalf("write test db: %v", err)
	}
}

// Open opens a new, fully migrated database at path, which must not exist yet, and closes it
// when the test ends.
func Open(t testing.TB, path string) *sql.DB {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("test db %s exists already", path)
	}
	File(t, path)
	conn, err := db.Open(path)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}
