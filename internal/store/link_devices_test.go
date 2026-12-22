package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"ptm/internal/db"
)

// PTM-850: every session asks this on its first call, so it must not wait for a writer.
func TestLinkNoticeDueDoesNotWaitForWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "link.db")
	s := NewLocal(openTestDB(t, path))
	other, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	writer, err := other.BeginTx(t.Context(), nil) // immediate: holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	due, err := s.LinkNoticeDue(ctx, "192.0.2.1")
	if err != nil || !due {
		t.Fatalf("due = %v, err = %v", due, err)
	}
}
