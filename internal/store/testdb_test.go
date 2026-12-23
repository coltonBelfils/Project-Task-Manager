package store

import (
	"database/sql"
	"testing"

	"ptm/internal/db/dbtest"
)

// openTestDB opens a new, fully migrated database at path, which must not exist yet.
func openTestDB(t testing.TB, path string) *sql.DB {
	t.Helper()
	return dbtest.Open(t, path)
}
