package db

import (
	"path/filepath"
	"testing"
)

// PTM-865: migration 038 turns the waiting states kept in error_code and status_note into the
// phase, meta_json and decision links, so runs that are active at the upgrade go on.
func TestMigration038RunPhase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre038.db")
	conn := openRawAt(t, path, 37)
	const now = "2026-12-22T00:00:00Z"
	mustExec(t, conn, `INSERT INTO projects(id, owner_id, key, slug, name, next_task_num, created_at, updated_at) VALUES (1, 1, 'MIG', 'mig', 'Mig', 30, ?, ?)`, now, now)
	task := func(id int, key, title, kind, owner, status string) {
		mustExec(t, conn, `INSERT INTO tasks(id, project_id, task_num, key, title, kind, owner_role, status, created_at, updated_at) VALUES (?, 1, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, id, key, title, kind, owner, status, now, now)
	}
	for id, key := range map[int]string{1: "MIG-1", 2: "MIG-2", 3: "MIG-3", 4: "MIG-4", 5: "MIG-5", 6: "MIG-6", 7: "MIG-7", 8: "MIG-8"} {
		task(id, key, "work", "task", "agent", "todo")
	}
	task(20, "MIG-20", "Review run 2's change to MIG-2 before it merges?", "decision", "user", "todo")
	task(21, "MIG-21", "Approve dispatching MIG-1 to x?", "decision", "user", "done")
	task(22, "MIG-22", "Dispatch of MIG-8 failed: how should it continue?", "decision", "user", "done")
	task(23, "MIG-23", "Dispatch of MIG-8 failed: how should it continue?", "decision", "user", "todo")

	run := func(id, taskID int, role, purpose, state, code, note string, approval any) {
		mustExec(t, conn, `INSERT INTO dispatch_runs(id, owner_id, project_id, task_id, attempt_num, role, purpose, state, error_code, status_note, approval_task_id, created_at, updated_at)
			VALUES (?, 1, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, taskID, id, role, purpose, state, code, note, approval, now, now)
	}
	run(1, 1, "worker", "", "queued", "LINK_UPDATING", "waiting for ptm-link", 21)
	run(2, 2, "worker", "", "verifying", "AWAITING_REVIEW", "waiting", 20)
	run(3, 3, "worker", "", "verifying", "REVIEWING", "a reviewer reviews", nil)
	run(4, 3, "consult", "review", "succeeded", "", "verdict: request_changes", nil)
	run(5, 4, "worker", "", "merging", "MERGE_QUEUED", "waiting for the merge turn", nil)
	run(6, 5, "worker", "", "running", "", "resumed after ptm-link restarted", nil)
	run(7, 6, "worker", "", "resolving_conflict", "", "machine offline since 2026-12-21T10:00:00Z", nil)
	run(8, 7, "worker", "", "merging", "", "waiting for mac to reconnect and finish git.merge", nil)
	run(9, 8, "worker", "", "failed", "VERIFY_EXHAUSTED", "verify_exhausted: x", nil)
	run(10, 8, "worker", "", "failed", "RATE_LIMITED", "rate limited", nil)
	for _, id := range []string{"cmd_a", "cmd_b"} {
		mustExec(t, conn, `INSERT INTO link_commands(id, owner_id, machine, run_id, kind, created_at) VALUES (?, 1, 'mac', 8, 'git.merge', ?)`, id, now)
	}
	_ = conn.Close()

	conn2, err := Open(path)
	if err != nil {
		t.Fatalf("Open (migrate to latest): %v", err)
	}
	defer conn2.Close()
	for _, w := range []struct {
		run                    int
		phase, code, meta      string
		approval, review, give int
	}{
		{1, "link_updating", "", `{}`, 21, 0, 0},
		{2, "awaiting_review", "", `{}`, 0, 20, 0},
		{3, "reviewing", "", `{}`, 0, 0, 0},
		{4, "", "", `{"review_verdict":"request_changes"}`, 0, 0, 0},
		{5, "merge_queued", "", `{}`, 0, 0, 0},
		{6, "", "", `{"resumed_once":true}`, 0, 0, 0},
		{7, "", "", `{"offline_since":"2026-12-21T10:00:00Z","merge_paused":true}`, 0, 0, 0},
		{8, "", "", `{"await_command":"cmd_b"}`, 0, 0, 0},
		{9, "", "VERIFY_EXHAUSTED", `{}`, 0, 0, 0},
		{10, "", "RATE_LIMITED", `{}`, 0, 0, 23},
	} {
		got := w
		if err := conn2.QueryRow(`SELECT phase, error_code, meta_json, COALESCE(approval_task_id, 0), COALESCE(review_task_id, 0), COALESCE(give_up_task_id, 0)
			FROM dispatch_runs WHERE id = ?`, w.run).Scan(&got.phase, &got.code, &got.meta, &got.approval, &got.review, &got.give); err != nil {
			t.Fatal(err)
		}
		if got != w {
			t.Errorf("run %d:\n got %+v\nwant %+v", w.run, got, w)
		}
	}
}
