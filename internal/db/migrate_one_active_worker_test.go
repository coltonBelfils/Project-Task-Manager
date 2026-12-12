package db

import (
	"path/filepath"
	"strings"
	"testing"
)

// PTM-447: migration 034 keeps the newest active worker run of a task, cancels older active
// duplicates, leaves consult and finished runs alone, then refuses a second active worker.
func TestMigration034OneActiveWorkerRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre034.db")
	conn := openRawAt(t, path, 33)
	now := "2026-12-12T00:00:00Z"
	mustExec(t, conn, `INSERT INTO projects(id, owner_id, key, slug, name, next_task_num, created_at, updated_at) VALUES (1, 1, 'MIG', 'mig', 'Mig', 3, ?, ?)`, now, now)
	mustExec(t, conn, `INSERT INTO tasks(id, project_id, task_num, key, title, created_at, updated_at) VALUES
		(1, 1, 1, 'MIG-1', 'one', ?, ?), (2, 1, 2, 'MIG-2', 'two', ?, ?)`, now, now, now, now)
	ins := `INSERT INTO dispatch_runs(id, owner_id, project_id, task_id, attempt_num, role, state, created_at, updated_at) VALUES (?, 1, 1, ?, ?, ?, ?, ?, ?)`
	mustExec(t, conn, ins, 1, 1, 1, "worker", "failed", now, now)    // finished: untouched
	mustExec(t, conn, ins, 2, 1, 2, "worker", "running", now, now)   // older duplicate: cancelled
	mustExec(t, conn, ins, 3, 1, 3, "consult", "running", now, now)  // consult: untouched
	mustExec(t, conn, ins, 4, 1, 4, "worker", "verifying", now, now) // newest active worker: kept
	mustExec(t, conn, ins, 5, 2, 1, "worker", "queued", now, now)    // only active run of MIG-2: kept
	_ = conn.Close()

	conn2, err := Open(path)
	if err != nil {
		t.Fatalf("Open (migrate to latest): %v", err)
	}
	defer conn2.Close()
	for id, want := range map[int]string{1: "failed", 2: "cancelled", 3: "running", 4: "verifying", 5: "queued"} {
		if got := scalar[string](t, conn2, `SELECT state FROM dispatch_runs WHERE id = ?`, id); got != want {
			t.Errorf("run %d state = %q, want %q", id, got, want)
		}
	}
	if note := scalar[string](t, conn2, `SELECT status_note FROM dispatch_runs WHERE id = 2`); !strings.Contains(note, "migration 034") {
		t.Errorf("cancelled duplicate note = %q", note)
	}
	if fin := scalar[string](t, conn2, `SELECT finished_at FROM dispatch_runs WHERE id = 2`); fin == "" {
		t.Error("cancelled duplicate has no finished_at")
	}
	if _, err := conn2.Exec(ins, 6, 1, 5, "worker", "queued", now, now); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("second active worker for MIG-1: want UNIQUE error, got %v", err)
	}
	mustExec(t, conn2, ins, 7, 1, 6, "consult", "queued", now, now)
	mustExec(t, conn2, ins, 8, 1, 7, "worker", "cancelled", now, now)
}
