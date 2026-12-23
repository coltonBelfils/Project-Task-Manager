package remote

import (
	"path/filepath"
	"testing"
)

// Each request builds its own orchestrator, so the task locks that keep two of them off the same
// run must be the server's (PTM-865).
func TestOrchestratorsShareTheirTaskLocks(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	a, b := app.orchestrator(1), app.orchestrator(2)
	if a.Locks == nil || a.Locks != b.Locks {
		t.Fatalf("locks %p and %p, want one", a.Locks, b.Locks)
	}
}
