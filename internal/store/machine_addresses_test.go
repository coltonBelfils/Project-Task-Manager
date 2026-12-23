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

// PTM-982: an address belongs to the machine whose ptm-link last connected from it. Connecting
// does not undo a decline, and does not list a machine that never said what it can run.
func TestAnAddressNamesItsMachine(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	const addr, other = "192.0.2.1", "192.0.2.2"
	if err := s.DeclineLink(ctx, addr, true); err != nil {
		t.Fatal(err)
	}
	if machine, at, err := s.LinkSeenAt(ctx, addr); err != nil || machine != "" || at != "" {
		t.Errorf("declined only: %q %q %v", machine, at, err)
	}
	for _, machine := range []string{"old", "mac"} {
		if err := s.LinkSeen(ctx, machine, []string{addr, " " + other + " ", addr, ""}); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []string{addr, other} {
		if machine, at, err := s.LinkSeenAt(ctx, a); err != nil || machine != "mac" || at == "" {
			t.Errorf("%s: %q %q %v", a, machine, at, err)
		}
	}
	var declined string
	if err := s.db.QueryRow(`SELECT declined_at FROM machine_addresses WHERE addr = ?`, addr).Scan(&declined); err != nil || declined == "" {
		t.Errorf("connecting undid the decline: %q %v", declined, err)
	}
	if list, err := s.ListMachineCapabilities(ctx); err != nil || len(list) != 0 {
		t.Errorf("machines without capabilities: %+v %v", list, err)
	}
	if err := s.DeclineLink(ctx, "192.0.2.3", true); err != nil {
		t.Fatal(err)
	}
	for _, declined := range []bool{true, false} {
		if err := s.DeclineLink(ctx, "192.0.2.3", declined); err != nil {
			t.Fatal(err)
		}
		if due, err := s.LinkNoticeDue(ctx, "192.0.2.3"); err != nil || due == declined {
			t.Errorf("declined %v: due %v %v", declined, due, err)
		}
	}
}
