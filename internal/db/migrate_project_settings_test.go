package db

import (
	"fmt"
	"path/filepath"
	"testing"
)

// PTM-981: migration 048 puts the team and the dispatch settings of a project in one row and
// loses none, whichever of the two a project had.
func TestMigration048OneRowOfSettingsPerProject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre048.db")
	conn := openRawAt(t, path, 47)
	const now = "2026-12-23T00:00:00Z"
	for id, key := range map[int]string{1: "BOTH", 2: "TEAM", 3: "DISP", 4: "NONE"} {
		mustExec(t, conn, `INSERT INTO projects(id, owner_id, key, slug, name, created_at, updated_at) VALUES (?, 1, ?, ?, 'x', ?, ?)`, id, key, key, now, now)
	}
	mustExec(t, conn, `INSERT INTO team_settings(project_id, wake_paused, git_flow, merge_strategy) VALUES (1, 1, 0, 'pr'), (2, 1, 0, 'pr')`)
	mustExec(t, conn, `INSERT INTO dispatch_settings(project_id, owner_id, mode, preferred_adapter, dispatch_paused, max_parallel_runs,
		soft_parallel_runs, max_verify_retries, max_escalations, max_failovers, autonomy_policy_json, daily_budget_usd, consult_band,
		allow_training_free_tiers, start_band_target, explore_rate, explore_daily_cap, review_band_offset, approve_from_expense, updated_at)
		VALUES (1, 1, 'auto', 'native', 1, 11, 7, 8, 9, 10, '{"merge":"R2"}', 12.5, 4, 0, 0.75, 0.25, 6, 5, 2, 'then'),
		       (3, 1, 'auto', 'native', 1, 11, 7, 8, 9, 10, '{"merge":"R2"}', 12.5, 4, 0, 0.75, 0.25, 6, 5, 2, 'then')`)
	_ = conn.Close()

	conn, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const dispatch = `auto native 1 11 7 8 9 10 {"merge":"R2"} 12.5 4 0 0.75 0.25 6 5 2 then`
	for id, want := range map[int]string{1: "1 0 pr " + dispatch, 3: "0 1 direct " + dispatch} {
		var got string
		if err := conn.QueryRow(`SELECT concat_ws(' ', wake_paused, git_flow, merge_strategy, mode, preferred_adapter, dispatch_paused,
			max_parallel_runs, soft_parallel_runs, max_verify_retries, max_escalations, max_failovers, autonomy_policy_json,
			daily_budget_usd, consult_band, allow_training_free_tiers, start_band_target, explore_rate, explore_daily_cap,
			review_band_offset, approve_from_expense, dispatch_updated_at) FROM project_settings WHERE project_id = ?`, id).Scan(&got); err != nil || got != want {
			t.Errorf("project %d:\n got %q %v\nwant %q", id, got, err, want)
		}
	}
	var team string
	if err := conn.QueryRow(`SELECT concat_ws(' ', wake_paused, git_flow, merge_strategy, mode, '[' || dispatch_updated_at || ']')
		FROM project_settings WHERE project_id = 2`).Scan(&team); err != nil || team != "1 0 pr manual []" {
		t.Errorf("a project with team settings only: %q %v", team, err)
	}
	var rows, old int
	if err := conn.QueryRow(`SELECT (SELECT COUNT(*) FROM project_settings),
		(SELECT COUNT(*) FROM sqlite_master WHERE name IN ('team_settings', 'dispatch_settings'))`).Scan(&rows, &old); err != nil || rows != 3 || old != 0 {
		t.Errorf("rows %d, old tables %d, %v", rows, old, err)
	}
	for _, bad := range []string{`mode = 'yolo'`, `merge_strategy = 'x'`, `consult_band = 10`, `approve_from_expense = 0`, `allow_training_free_tiers = 2`,
		`explore_rate = 2`, `start_band_target = 0`, `review_band_offset = 9`, `daily_budget_usd = -1`} {
		if _, err := conn.Exec(fmt.Sprintf(`UPDATE project_settings SET %s WHERE project_id = 1`, bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
