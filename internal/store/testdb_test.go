package store

import (
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"ptm/internal/db"
)

// Every test database used to run all migrations from scratch. That takes ~0.3s on the Pi
// and ~1.7s on a macOS CI runner with -race, which pushed the package toward go test's
// 10-minute timeout (PTM-483). Tests now copy a database migrated once per test binary;
// db.Open on the copy finds nothing to migrate. internal/db's own tests still cover
// migrating from scratch.
var (
	templateOnce sync.Once
	templateDir  string
	templateFile string
	templateErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if templateDir != "" {
		_ = os.RemoveAll(templateDir)
	}
	os.Exit(code)
}

func migratedTemplate() (string, error) {
	templateOnce.Do(func() {
		if templateDir, templateErr = os.MkdirTemp("", "ptm-store-template-"); templateErr != nil {
			return
		}
		path := filepath.Join(templateDir, "template.db")
		conn, err := db.Open(path)
		if err != nil {
			templateErr = err
			return
		}
		// Fold the WAL into the main file so copying that one file is enough.
		if _, err := conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			_ = conn.Close()
			templateErr = err
			return
		}
		if templateErr = conn.Close(); templateErr == nil {
			templateFile = path
		}
	})
	return templateFile, templateErr
}

// openTestDB opens a new, fully migrated database at path (which must not exist yet) by
// copying the template.
func openTestDB(t testing.TB, path string) *sql.DB {
	t.Helper()
	src, err := migratedTemplate()
	if err != nil {
		t.Fatalf("migrate template db: %v", err)
	}
	if err := copyFile(src, path); err != nil {
		t.Fatalf("copy template db: %v", err)
	}
	conn, err := db.Open(path)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
