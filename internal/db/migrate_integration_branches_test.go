package db

import (
	"path/filepath"
	"testing"
)

// PTM-913: migration 043 finds the integration branches made before it, for open parents only.
func TestMigration043FindsEarlierBranches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre043.db")
	conn := openRawAt(t, path, 42)
	const now = "2026-12-22T00:00:00Z"
	mustExec(t, conn, `INSERT INTO projects(id, owner_id, key, slug, name, next_task_num, created_at, updated_at) VALUES (1, 1, 'MIG', 'mig', 'Mig', 30, ?, ?)`, now, now)
	for id, status := range map[int]string{1: "todo", 2: "todo", 3: "done", 4: "todo", 5: "todo"} {
		key := "MIG-" + string(rune('0'+id))
		mustExec(t, conn, `INSERT INTO tasks(id, project_id, task_num, key, title, status, created_at, updated_at) VALUES (?, 1, ?, ?, 'x', ?, ?, ?)`, id, id, key, status, now, now)
	}
	for i, c := range [][4]string{
		{"git.branch", "succeeded", `{"repo_dir":"/r/wt","ancestors":[{"task_key":"MIG-1"},{"task_key":"MIG-2"},{"task_key":"MIG-3"},{"task_key":"GONE-1"}]}`, `{"main_root":"/old"}`},
		{"git.ensure_branches", "succeeded", `{"repo_dir":"/r","ancestors":[{"task_key":"MIG-1"}]}`, ``},
		{"git.branch", "failed", `{"ancestors":[{"task_key":"MIG-4"}]}`, ``},
		{"git.merge", "succeeded", `{"ancestors":[{"task_key":"MIG-5"}]}`, ``},
		{"git.branch", "succeeded", `{}`, `{}`},
	} {
		mustExec(t, conn, `INSERT INTO link_commands(id, owner_id, machine, kind, status, payload_json, result_json, created_at) VALUES (?, 1, 'mac', ?, ?, ?, ?, ?)`,
			"cmd_"+string(rune('a'+i)), c[0], c[1], c[2], c[3], "2026-12-22T00:00:0"+string(rune('0'+i))+"Z")
	}
	_ = conn.Close()

	conn2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	rows, err := conn2.Query(`SELECT task_id || ' ' || machine || ' ' || repo_dir || ' ' || pending_since FROM integration_branches ORDER BY task_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if len(got) != 2 || got[0] != "1 mac /r " || got[1] != "2 mac /old " {
		t.Fatalf("branches: %q", got)
	}
}
