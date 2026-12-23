package store

import (
	"testing"

	"ptm/internal/model"
)

func lifecycleStore(t *testing.T) *Store {
	t.Helper()
	s, ctx := setupProject(t)
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "DST", Name: "Destination"}); err != nil {
		t.Fatal(err)
	}
	return s
}

func depKeys(d model.TaskDetail) (out []string) {
	for _, x := range d.Dependencies {
		out = append(out, x.Key)
	}
	return out
}

func TestRewriteKeys(t *testing.T) {
	keys := map[string]string{"LOW-1": "X-9", "LOW-2": "X-1", "LOW-12": "X-2"}
	for in, want := range map[string]string{
		"see LOW-1, LOW-12.":     "see X-9, X-2.",
		"LOW-1/LOW-2":            "X-9/X-1",
		"LOW-3/LOW-1":            "LOW-3/X-9",
		"docs/LOW-1.md":          "docs/LOW-1.md",
		"docs/LOW-1/LOW-2":       "docs/LOW-1/LOW-2",
		"branch LOW-1-fix":       "branch LOW-1-fix",
		"LOW-3 and SLOW-1":       "LOW-3 and SLOW-1",
		"Done in LOW-2. Next up": "Done in X-1. Next up",
		`(LOW-1) "LOW-2" LOW-1:`: `(X-9) "X-1" X-9:`,
	} {
		if got := rewriteKeys(in, keys); got != want {
			t.Errorf("rewriteKeys(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeleteAndResetProject(t *testing.T) {
	s := lifecycleStore(t)
	ctx := t.Context()
	a := add(t, s, ctx, CreateTaskInput{Title: "a"})
	ask := add(t, s, ctx, CreateTaskInput{Title: "ask", OwnerRole: model.OwnerUser})
	out := add(t, s, ctx, CreateTaskInput{ProjectKey: "DST", Title: "outside", DependsOn: []string{a.Key}})
	title, body := "n", "b"
	if _, err := s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: &title, Body: &body}, agent, ""); err != nil {
		t.Fatal(err)
	}

	dry, err := s.DeleteProject(ctx, "RV", ProjectRemovalOptions{DryRun: true}, agent, "")
	if err != nil || dry.Counts.Tasks != 2 || dry.Counts.Notes != 1 || dry.OpenTasks != 2 || len(dry.ImpactedDependents) != 1 {
		t.Fatalf("dry run: %+v %v", dry, err)
	}
	status(t, s, ctx, a.Key) // still there
	_, err = s.DeleteProject(ctx, "RV", ProjectRemovalOptions{}, agent, "")
	wantCode(t, err, model.ErrCodeGuardrailUserTask)
	_, err = s.ResetProject(ctx, "RV", ProjectRemovalOptions{}, agent, "")
	wantCode(t, err, model.ErrCodeGuardrailUserTask)
	status(t, s, ctx, ask.Key)

	if _, err := s.ResetProject(ctx, "RV", ProjectRemovalOptions{}, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if d := status(t, s, ctx, out.Key); len(d.Dependencies) != 0 || d.EffectiveState != model.EffectiveReady {
		t.Fatalf("dependent after reset: %+v", d)
	}
	if fresh := add(t, s, ctx, CreateTaskInput{Title: "fresh"}); fresh.Key != "RV-1" {
		t.Fatalf("numbering after reset: %s", fresh.Key)
	}
	if notes, err := s.ListNotes(ctx, NoteFilter{ProjectKey: "RV"}); err != nil || len(notes) != 0 {
		t.Fatalf("notes after reset: %v %v", notes, err)
	}
	if hits, err := s.DeleteProject(ctx, "RV", ProjectRemovalOptions{ByUser: true}, agent, ""); err != nil || hits.Counts.Tasks != 1 {
		t.Fatalf("delete: %+v %v", hits, err)
	}
	_, err = s.GetTask(ctx, "", "RV-1")
	wantCode(t, err, model.ErrCodeNotFound)
	status(t, s, ctx, out.Key)
}

func TestRenameProject(t *testing.T) {
	s := lifecycleStore(t)
	ctx := t.Context()
	gone := add(t, s, ctx, CreateTaskInput{Title: "gone"})
	a := add(t, s, ctx, CreateTaskInput{Title: "a"})
	b := add(t, s, ctx, CreateTaskInput{Title: "b", Description: "after RV-2", DependsOn: []string{a.Key}})
	other := add(t, s, ctx, CreateTaskInput{ProjectKey: "DST", Title: "waits for RV-3", DependsOn: []string{b.Key}})
	if _, err := s.DeleteTask(ctx, "", gone.Key, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	note, err := s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: strp("Order"), Body: strp("see the tasks"), Summary: strp("RV-3 comes last")}, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.RenameProject(ctx, "RV", "DST", false, agent, "")
	wantCode(t, err, model.ErrCodeConflict)

	res, err := s.RenameProject(ctx, "RV", "NEW", true, agent, "")
	if err != nil || res.Keys["RV-3"] != "NEW-2" || res.TextsUpdated != 3 {
		t.Fatalf("rename: %+v %v", res, err)
	}
	if notes, err := s.ListNotes(ctx, NoteFilter{ProjectKey: "NEW"}); err != nil || len(notes) != 1 || notes[0].ID != note.ID || notes[0].Summary != "NEW-2 comes last" {
		t.Fatalf("note after rename: %+v %v", notes, err)
	}
	if d := status(t, s, ctx, "NEW-2"); d.Description != "after NEW-1" || len(depKeys(d)) != 1 || depKeys(d)[0] != "NEW-1" {
		t.Fatalf("renamed task: %+v", d)
	}
	if d := status(t, s, ctx, other.Key); d.Title != "waits for NEW-2" || depKeys(d)[0] != "NEW-2" {
		t.Fatalf("task in other project: %+v", d)
	}
	if n := add(t, s, ctx, CreateTaskInput{ProjectKey: "NEW", Title: "next"}); n.Key != "NEW-3" {
		t.Fatalf("next key: %s", n.Key)
	}
}

func TestMoveTaskToProjectAndMerge(t *testing.T) {
	s := lifecycleStore(t)
	ctx := t.Context()
	root := add(t, s, ctx, CreateTaskInput{Title: "root"})
	stay := add(t, s, ctx, CreateTaskInput{Title: "stay", ParentRef: root.Key})
	sub := add(t, s, ctx, CreateTaskInput{Title: "sub", ParentRef: root.Key, Tags: []string{"x"}})
	leaf := add(t, s, ctx, CreateTaskInput{Title: "leaf", ParentRef: sub.Key, DependsOn: []string{stay.Key}})
	home := add(t, s, ctx, CreateTaskInput{ProjectKey: "DST", Title: "home"})

	_, err := s.MoveTaskToProject(ctx, "", sub.Key, "RV", "", agent, "")
	wantCode(t, err, model.ErrCodeValidation)
	// A bad parent rolls everything back.
	_, err = s.MoveTaskToProject(ctx, "", sub.Key, "DST", "DST-99", agent, "")
	wantCode(t, err, model.ErrCodeNotFound)
	if d := status(t, s, ctx, sub.Key); d.ParentKey != root.Key {
		t.Fatalf("failed move left parent %q", d.ParentKey)
	}

	res, err := s.MoveTaskToProject(ctx, "", sub.Key, "DST", home.Key, agent, "")
	if err != nil || len(res.Keys) != 2 {
		t.Fatalf("move: %+v %v", res, err)
	}
	if d := status(t, s, ctx, res.Keys[sub.Key]); d.ParentKey != home.Key || d.ProjectKey != "DST" || len(d.Tags) != 1 {
		t.Fatalf("moved task: %+v", d)
	}
	if d := status(t, s, ctx, res.Keys[leaf.Key]); d.ParentKey != res.Keys[sub.Key] || depKeys(d)[0] != stay.Key {
		t.Fatalf("moved leaf: %+v", d)
	}

	title, body := "n", "about "+stay.Key
	if _, err := s.AddNote(ctx, NoteInput{ProjectKey: "RV", Title: &title, Body: &body}, agent, ""); err != nil {
		t.Fatal(err)
	}
	m, err := s.MergeProject(ctx, "RV", "DST", agent, "")
	if err != nil || len(m.Keys) != 2 || m.NotesMoved != 1 {
		t.Fatalf("merge: %+v %v", m, err)
	}
	notes, err := s.ListNotes(ctx, NoteFilter{ProjectKey: "DST"})
	if err != nil || len(notes) != 1 || notes[0].Body != "about "+m.Keys[stay.Key] {
		t.Fatalf("merged notes: %+v %v", notes, err)
	}
	if d := status(t, s, ctx, m.Keys[stay.Key]); d.ParentKey != m.Keys[root.Key] {
		t.Fatalf("merged child: %+v", d)
	}
}

// PTM-340: usage and dispatch runs follow their task to another project, and a project merge
// folds task-less usage into the destination without leaving two rows for one slot.
func TestMoveCarriesUsageAndDispatchRuns(t *testing.T) {
	s := lifecycleStore(t)
	ctx := t.Context()
	moved := add(t, s, ctx, CreateTaskInput{Title: "moved"})
	projectID := func(key string) (id int64) {
		t.Helper()
		if err := s.db.QueryRowContext(ctx, `SELECT id FROM projects WHERE key = ?`, key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	rv, dst := projectID("RV"), projectID("DST")
	usage := func(project int64, task any, agentName string, out int) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `INSERT INTO model_usage(project_id, task_id, agent_name, day, provider, model, effort,
			output_tokens, requests, updated_at) VALUES (?, ?, ?, '2026-12-10', 'claude', 'claude-sonnet-5-5', 'medium', ?, 1, '2026-12-10T00:00:00Z')`,
			project, task, agentName, out); err != nil {
			t.Fatal(err)
		}
	}
	usage(rv, moved.ID, "heron", 100)
	usage(rv, nil, "heron", 10) // same slot as dst's below
	usage(dst, nil, "heron", 5)
	usage(rv, nil, "otter", 7) // a slot dst does not have
	run, err := s.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "RV", TaskKey: moved.Key, ExecutionMode: model.ExecScript})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunFailed)}); err != nil {
		t.Fatal(err) // an open run would refuse the move
	}

	if _, err := s.MoveTaskToProject(ctx, "", moved.Key, "DST", "", agent, ""); err != nil {
		t.Fatal(err)
	}
	var got int64
	if err := s.db.QueryRowContext(ctx, `SELECT project_id FROM model_usage WHERE task_id = ?`, moved.ID).Scan(&got); err != nil || got != dst {
		t.Fatalf("task usage project %d (want %d) %v", got, dst, err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT project_id FROM dispatch_runs WHERE id = ?`, run.ID).Scan(&got); err != nil || got != dst {
		t.Fatalf("dispatch run project %d (want %d) %v", got, dst, err)
	}
	var left int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_usage WHERE project_id = ? AND task_id IS NULL`, rv).Scan(&left); err != nil || left != 2 {
		t.Fatalf("task-less usage left in RV: %d %v", left, err)
	}

	if _, err := s.MergeProject(ctx, "RV", "DST", agent, ""); err != nil {
		t.Fatal(err)
	}
	type slot struct {
		agent string
		out   int
	}
	rows, err := s.db.QueryContext(ctx, `SELECT agent_name, output_tokens FROM model_usage WHERE project_id = ? AND task_id IS NULL ORDER BY agent_name`, dst)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var slots []slot
	for rows.Next() {
		var x slot
		if err := rows.Scan(&x.agent, &x.out); err != nil {
			t.Fatal(err)
		}
		slots = append(slots, x)
	}
	if len(slots) != 2 || slots[0] != (slot{"heron", 15}) || slots[1] != (slot{"otter", 7}) {
		t.Fatalf("merged task-less usage %+v", slots)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_usage WHERE project_id = ?`, rv).Scan(&left); err != nil || left != 0 {
		t.Fatalf("usage left in RV after merge: %d %v", left, err)
	}
}

// Merging projects keeps what providers charged, and never folds charged usage into uncharged.
func TestMergeProjectKeepsUsageCharges(t *testing.T) {
	s := lifecycleStore(t)
	ctx := t.Context()
	for _, r := range []struct {
		project string
		out     int
		charge  any
	}{{"RV", 10, 0.5}, {"DST", 5, 0.25}, {"RV", 3, nil}, {"DST", 2, nil}} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO model_usage(project_id, agent_name, day, provider, model, output_tokens, charge_usd, updated_at)
			VALUES ((SELECT id FROM projects WHERE key = ?), 'heron', '2026-12-10', 'openrouter', 'm', ?, ?, '2026-12-10T00:00:00Z')`,
			r.project, r.out, r.charge); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.MergeProject(ctx, "RV", "DST", agent, ""); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM model_usage WHERE (output_tokens = 15 AND charge_usd = 0.75) OR (output_tokens = 5 AND charge_usd IS NULL)`); n != 2 {
		t.Fatalf("%d of the 2 merged slots are right", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM model_usage`); n != 2 {
		t.Fatalf("%d slots, want 2", n)
	}
}
