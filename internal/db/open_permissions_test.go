package db

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// PTM-88: a file: URI must not create a "file:" directory under the cwd.
func TestOpenURISkipsDirCreation(t *testing.T) {
	d := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(d); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })

	conn, err := Open("file:" + filepath.Join(d, "uri.db") + "?cache=private")
	if err != nil {
		t.Fatalf("open URI: %v", err)
	}
	_ = conn.Close()
	if _, err := os.Stat(filepath.Join(d, "file:")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("URI open created a bogus file: directory (stat err=%v)", err)
	}
}

// PTM-88: permission problems surface as fs.ErrPermission, so the CLI reports FORBIDDEN.
func TestOpenReadOnlyLocationsWrapPermission(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod permission test when running as root")
	}

	t.Run("missing db in read-only dir", func(t *testing.T) {
		ro := filepath.Join(t.TempDir(), "ro")
		if err := os.Mkdir(ro, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
		_, err := Open(filepath.Join(ro, "ptm.db"))
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("want fs.ErrPermission, got %v", err)
		}
	})

	t.Run("read-only db needing migration", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "old.db")
		raw, err := sql.Open("sqlite", buildDSN(dbPath, JournalDelete))
		if err != nil {
			t.Fatal(err)
		}
		if err := applyPragmas(raw, JournalDelete); err != nil {
			t.Fatal(err)
		}
		if err := migrateTo(raw, 1); err != nil {
			t.Fatal(err)
		}
		_ = raw.Close()
		if err := os.Chmod(dbPath, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dbPath, 0o644) })
		_, err = OpenWithOptions(dbPath, Options{JournalMode: JournalDelete})
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("want fs.ErrPermission, got %v", err)
		}
	})
}
