package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestExportImportRoundTripByteIdentical(t *testing.T) {
	conn1 := openTestDB(t, filepath.Join(t.TempDir(), "src.db"))
	s1 := NewLocal(conn1)
	ctx := context.Background()

	rootPath := t.TempDir()
	if _, err := s1.CreateProject(ctx, CreateProjectInput{
		Key:         "EXP",
		Name:        "Export Test",
		Description: "Full round-trip",
		RootPath:    rootPath,
	}); err != nil {
		t.Fatal(err)
	}

	// Rolled-up epic + 2 finished subtasks.
	epic, err := s1.CreateTask(ctx, CreateTaskInput{ProjectKey: "EXP", Title: "Done Epic", Kind: model.KindEpic, Tags: []string{"z", "a"}})
	if err != nil {
		t.Fatal(err)
	}
	sub1, err := s1.CreateTask(ctx, CreateTaskInput{ProjectKey: "EXP", ParentRef: epic.Key, Title: "Sub 1", FileRefs: []string{"a.go"}})
	if err != nil {
		t.Fatal(err)
	}
	sub2, err := s1.CreateTask(ctx, CreateTaskInput{ProjectKey: "EXP", ParentRef: epic.Key, Title: "Sub 2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.CompleteTask(ctx, "EXP", sub1.Key, "Finished sub 1", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s1.CancelTask(ctx, "EXP", sub2.Key, "Dropped sub 2", false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.RollupTask(ctx, "EXP", epic.Key, "", model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	// Open parent with stale flag + child inheriting staleness + dependency + discovered_from + comment + wait.
	openEpic, err := s1.CreateTask(ctx, CreateTaskInput{ProjectKey: "EXP", Title: "Open Epic", Kind: model.KindEpic})
	if err != nil {
		t.Fatal(err)
	}
	childA, err := s1.CreateTask(ctx, CreateTaskInput{
		ProjectKey:         "EXP",
		ParentRef:          openEpic.Key,
		Title:              "Child A",
		Description:        "Implement feature",
		AcceptanceCriteria: "Tests pass",
		Difficulty:         model.DifficultyMedium,
		FileRefs:           []string{"internal/store/tasks.go"},
		VerifyCmds:         []string{"go vet ./...", "go test ./internal/store"},
		FileScopePolicy:    model.FileScopeStrict,
		Tags:               []string{"core"},
	})
	if err != nil {
		t.Fatal(err)
	}
	childB, err := s1.CreateTask(ctx, CreateTaskInput{
		ProjectKey: "EXP",
		ParentRef:  openEpic.Key,
		Title:      "Child B",
		DependsOn:  []string{childA.Key},
		Refs:       []InlineRefInput{{To: childA.Key, RelationType: model.RelDiscoveredFrom, Note: "Found while reading A"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.FlagNeedsUpdate(ctx, "EXP", openEpic.Key, "Spec changed", false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.BlockTaskWithOptions(ctx, "EXP", childB.Key, BlockOptions{
		Reason:     "Waiting on PR",
		WaitKind:   model.WaitGHPR,
		WaitTarget: "org/repo#12",
	}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.AddComment(ctx, "EXP", childA.Key, "Checked edge case", model.OwnerUser, "alice"); err != nil {
		t.Fatal(err)
	}

	// Notes: pinned and archived.
	if _, err := s1.AddNote(ctx, NoteInput{
		ProjectKey: "EXP",
		Title:      strPtr("Run make test"),
		Summary:    strPtr("make test before every merge"),
		Body:       strPtr("Always use temp DB"),
		Tags:       &[]string{"testing", "ci"},
		FileRefs:   &[]string{"Makefile"},
		Pinned:     boolPtr(true),
	}, model.OwnerUser, "alice"); err != nil {
		t.Fatal(err)
	}
	archivedNote, err := s1.AddNote(ctx, NoteInput{
		ProjectKey: "EXP",
		Title:      strPtr("Old convention"),
	}, model.OwnerAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.ArchiveNote(ctx, "EXP", archivedNote.ID, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	dir1 := filepath.Join(t.TempDir(), "exp1")
	exp1, err := s1.ExportProject(ctx, "EXP")
	if err != nil {
		t.Fatalf("ExportProject 1: %v", err)
	}
	if err := WriteExportDir(dir1, exp1); err != nil {
		t.Fatalf("WriteExportDir 1: %v", err)
	}

	// Import into a fresh temp DB.
	conn2 := openTestDB(t, filepath.Join(t.TempDir(), "dst.db"))
	s2 := NewLocal(conn2)

	readBack, err := ReadExportDir(dir1)
	if err != nil {
		t.Fatalf("ReadExportDir: %v", err)
	}
	if _, err := s2.ImportProject(ctx, readBack, ImportOptions{}); err != nil {
		t.Fatalf("ImportProject into fresh DB: %v", err)
	}

	// Conflict when re-importing without Force; succeeds with Force.
	if _, err := s2.ImportProject(ctx, readBack, ImportOptions{}); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("expected ErrCodeConflict without Force, got %v", err)
	}
	if _, err := s2.ImportProject(ctx, readBack, ImportOptions{Force: true}); err != nil {
		t.Fatalf("ImportProject with Force: %v", err)
	}

	dir2 := filepath.Join(t.TempDir(), "exp2")
	exp2, err := s2.ExportProject(ctx, "EXP")
	if err != nil {
		t.Fatalf("ExportProject 2: %v", err)
	}
	if err := WriteExportDir(dir2, exp2); err != nil {
		t.Fatalf("WriteExportDir 2: %v", err)
	}

	for _, name := range []string{"project.json", "tasks.jsonl", "dependencies.jsonl", "references.jsonl", "comments.jsonl", "notes.jsonl"} {
		b1, err := os.ReadFile(filepath.Join(dir1, name))
		if err != nil {
			t.Fatalf("read dir1/%s: %v", name, err)
		}
		b2, err := os.ReadFile(filepath.Join(dir2, name))
		if err != nil {
			t.Fatalf("read dir2/%s: %v", name, err)
		}
		if !bytes.Equal(b1, b2) {
			t.Fatalf("%s mismatch after round-trip:\n--- exp1 ---\n%s\n--- exp2 ---\n%s", name, b1, b2)
		}
	}

	importedA, err := s2.GetTask(ctx, "EXP", childA.Key)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(importedA.VerifyCmds, []string{"go vet ./...", "go test ./internal/store"}) || importedA.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("imported childA verify fields = cmds:%v policy:%q", importedA.VerifyCmds, importedA.FileScopePolicy)
	}
	importedB, err := s2.GetTask(ctx, "EXP", childB.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(importedB.VerifyCmds) != 0 || importedB.FileScopePolicy != model.FileScopeUnset {
		t.Fatalf("imported childB without verify fields got cmds:%v policy:%q", importedB.VerifyCmds, importedB.FileScopePolicy)
	}
}

func TestExportImportRespectsOwnerScoping(t *testing.T) {
	conn, alice, bob := twoOwners(t)
	defer conn.Close()
	ctx := context.Background()

	if _, err := alice.CreateProject(ctx, CreateProjectInput{Key: "OWN", Name: "Alice Project"}); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.CreateTask(ctx, CreateTaskInput{ProjectKey: "OWN", Title: "Alice secret task"}); err != nil {
		t.Fatal(err)
	}

	// Bob cannot export Alice's project.
	if _, err := bob.ExportProject(ctx, "OWN"); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("expected ErrCodeNotFound when Bob exports Alice's project, got %v", err)
	}

	// Alice exports, Bob imports into Bob's own namespace in the same DB without touching Alice's project.
	exp, err := alice.ExportProject(ctx, "OWN")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bob.ImportProject(ctx, exp, ImportOptions{}); err != nil {
		t.Fatalf("Bob ImportProject failed: %v", err)
	}

	// Both Alice and Bob have their own isolated OWN project.
	aTasks, err := alice.ListTasks(ctx, ListTasksFilter{ProjectKey: "OWN"})
	if err != nil || len(aTasks) != 1 {
		t.Fatalf("alice tasks: %+v (%v)", aTasks, err)
	}
	bTasks, err := bob.ListTasks(ctx, ListTasksFilter{ProjectKey: "OWN"})
	if err != nil || len(bTasks) != 1 {
		t.Fatalf("bob tasks: %+v (%v)", bTasks, err)
	}
	if aTasks[0].ID == bTasks[0].ID {
		t.Fatalf("expected distinct task rows for alice and bob")
	}
}

func boolPtr(b bool) *bool    { return &b }
func strPtr(s string) *string { return &s }

func TestImportDryRunAndReplacedSummary(t *testing.T) {
	conn := openTestDB(t, filepath.Join(t.TempDir(), "p.db"))
	s := NewLocal(conn)
	ctx := context.Background()

	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "DRY", Name: "Dry Run"}); err != nil {
		t.Fatal(err)
	}
	a, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DRY", Title: "A"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DRY", Title: "B", DependsOn: []string{a.Key}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddComment(ctx, "DRY", a.Key, "hi", model.OwnerUser, "u"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddNote(ctx, NoteInput{ProjectKey: "DRY", Title: strPtr("n")}, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	exp, err := s.ExportProject(ctx, "DRY")
	if err != nil {
		t.Fatal(err)
	}

	// Grow the live project so the replacement is visibly smaller.
	if _, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "DRY", Title: "C"}); err != nil {
		t.Fatal(err)
	}

	wantOld := model.ImportCounts{Tasks: 3, Dependencies: 1, Comments: 1, Notes: 1}
	checkReplaced := func(label string, res model.ImportResult) {
		t.Helper()
		if len(res.Replaced) != 1 || res.Replaced[0].Key != "DRY" {
			t.Fatalf("%s: replaced = %+v", label, res.Replaced)
		}
		got := res.Replaced[0].Counts
		got.Activity = 0
		if got != wantOld {
			t.Fatalf("%s: replaced counts = %+v, want %+v", label, got, wantOld)
		}
		if res.Replaced[0].Counts.Activity == 0 {
			t.Fatalf("%s: expected activity rows counted", label)
		}
		if res.Imported.Tasks != 2 || res.Imported.Dependencies != 1 || res.Imported.Comments != 1 || res.Imported.Notes != 1 {
			t.Fatalf("%s: imported = %+v", label, res.Imported)
		}
	}

	// Dry run without force: reports the conflict instead of failing, writes nothing.
	res, err := s.ImportProject(ctx, exp, ImportOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !res.DryRun || !res.RequiresForce {
		t.Fatalf("dry run flags = %+v", res)
	}
	checkReplaced("dry run", res)

	// Dry run with force: same report, still writes nothing.
	res, err = s.ImportProject(ctx, exp, ImportOptions{DryRun: true, Force: true})
	if err != nil {
		t.Fatalf("dry run force: %v", err)
	}
	if !res.DryRun || res.RequiresForce {
		t.Fatalf("dry run force flags = %+v", res)
	}
	checkReplaced("dry run force", res)
	if sum, err := s.GetProject(ctx, "DRY"); err != nil || sum.TotalTasks != 3 {
		t.Fatalf("dry run changed the project: total=%d err=%v", sum.TotalTasks, err)
	}

	// Real forced import reports what it removed.
	res, err = s.ImportProject(ctx, exp, ImportOptions{Force: true})
	if err != nil {
		t.Fatalf("force: %v", err)
	}
	if res.DryRun || res.Key != "DRY" {
		t.Fatalf("force result = %+v", res)
	}
	checkReplaced("force", res)
	if sum, err := s.GetProject(ctx, "DRY"); err != nil || sum.TotalTasks != 2 {
		t.Fatalf("after force: total=%d err=%v", sum.TotalTasks, err)
	}

	// Dry run into an empty DB: nothing replaced, nothing created.
	conn2 := openTestDB(t, filepath.Join(t.TempDir(), "q.db"))
	s2 := NewLocal(conn2)
	res, err = s2.ImportProject(ctx, exp, ImportOptions{DryRun: true})
	if err != nil || len(res.Replaced) != 0 || res.RequiresForce || res.Imported.Tasks != 2 {
		t.Fatalf("fresh dry run = %+v, %v", res, err)
	}
	if _, err := s2.GetProject(ctx, "DRY"); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("fresh dry run created the project: %v", err)
	}
}

// The import reports the rows it wrote and, for each link it left out, why (PTM-923).
func TestImportCountsWhatItWrote(t *testing.T) {
	s, ctx := setupProject(t)
	outside := add(t, s, ctx, CreateTaskInput{Title: "in another project"})
	const at = "2026-01-01T00:00:00Z"
	exp := model.ProjectExport{
		Project: model.ExportProjectMeta{Key: "IM", Name: "Imported"},
		Tasks: []model.ExportTask{
			{Key: "IM-1", TaskNum: 1, Title: "one", NeedsUpdate: true, NeedsUpdateOriginKey: "GONE-1"},
			{Key: "IM-2", TaskNum: 2, Title: "two", RolledUpIntoKey: "GONE-2"},
		},
		Dependencies: []model.ExportDependency{
			{Task: "IM-2", DependsOn: "IM-1", CreatedAt: at}, {Task: "IM-2", DependsOn: "IM-1", CreatedAt: at},
			{Task: "IM-2", DependsOn: outside.Key, CreatedAt: at}, {Task: "IM-2", DependsOn: "GONE-3"}, {Task: "IM-9", DependsOn: "IM-1"},
		},
		References: []model.ExportReference{
			{From: "IM-1", To: "IM-2"}, {From: "IM-1", To: "GONE-4", RelationType: model.RelRelated}, {From: "IM-1", To: "IM-1"},
		},
		StaleRules: []model.ExportStaleRule{{When: "IM-1", Target: "IM-2"}, {When: "GONE-5", Target: "IM-2"}},
		Comments:   []model.ExportComment{{Task: "IM-1", Body: "kept"}, {Task: "IM-8", Body: "lost"}},
		Notes:      []model.ExportNote{{Title: "note"}},
	}
	for _, dry := range []bool{true, false} {
		res, err := s.ImportProject(ctx, exp, ImportOptions{DryRun: dry})
		if err != nil {
			t.Fatal(err)
		}
		if want := (model.ImportCounts{Tasks: 2, Dependencies: 2, References: 1, StaleRules: 1, Comments: 1, Notes: 1}); res.Imported != want {
			t.Errorf("dry %v: imported %+v, want %+v", dry, res.Imported, want)
		}
		var got []string
		for _, sk := range res.Skipped {
			if sk.Reason == "" {
				t.Errorf("no reason: %+v", sk)
			}
			got = append(got, sk.Kind+" "+sk.From+" "+sk.To)
		}
		want := []string{
			"needs_update_origin IM-1 GONE-1", "rolled_up_into IM-2 GONE-2",
			"dependency IM-2 IM-1", "dependency IM-2 GONE-3", "dependency IM-9 IM-1",
			"reference IM-1 GONE-4", "reference IM-1 IM-1", "stale_rule IM-2 GONE-5", "comment IM-8 ",
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("dry %v: skipped\n%s\nwant\n%s", dry, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	back, err := s.ExportProject(ctx, "IM")
	if err != nil || len(back.Dependencies) != 2 || len(back.References) != 1 || len(back.Comments) != 1 || len(back.StaleRules) != 1 {
		t.Fatalf("the project holds %+v, %v", back, err)
	}
}

func TestImportRefusesDependencyCycles(t *testing.T) {
	s, ctx := setupProject(t)
	tasks := []model.ExportTask{
		{Key: "CY-1", TaskNum: 1, Title: "parent"}, {Key: "CY-2", TaskNum: 2, Title: "child", ParentKey: "CY-1"},
		{Key: "CY-3", TaskNum: 3, Title: "three"}, {Key: "CY-4", TaskNum: 4, Title: "four"},
	}
	for name, deps := range map[string][]model.ExportDependency{
		"two tasks":             {{Task: "CY-3", DependsOn: "CY-4"}, {Task: "CY-4", DependsOn: "CY-3"}},
		"a task on itself":      {{Task: "CY-3", DependsOn: "CY-3"}},
		"a child on its parent": {{Task: "CY-2", DependsOn: "CY-1"}},
	} {
		exp := model.ProjectExport{Project: model.ExportProjectMeta{Key: "CY", Name: "Cycle"}, Tasks: tasks, Dependencies: deps}
		for _, dry := range []bool{true, false} {
			_, err := s.ImportProject(ctx, exp, ImportOptions{DryRun: dry})
			var app *model.AppError
			if !errors.As(err, &app) || app.Code != model.ErrCodeCycle {
				t.Errorf("%s (dry %v): %v, want %s", name, dry, err, model.ErrCodeCycle)
			}
		}
	}
	if _, err := s.GetProject(ctx, "CY"); err == nil {
		t.Error("a refused import left its project")
	}
}

func TestExportedHugeDescriptionImportsAgain(t *testing.T) {
	s, ctx := setupProject(t)
	huge := strings.Repeat("0123456789abcde\n", 5<<20/16) + "end"
	tk := add(t, s, ctx, CreateTaskInput{Title: "huge", Description: huge})
	exp, err := s.ExportProject(ctx, "RV")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteExportDir(dir, exp); err != nil {
		t.Fatal(err)
	}
	if exp, err = ReadExportDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportProject(ctx, exp, ImportOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if d := status(t, s, ctx, tk.Key); d.Task.Description != huge {
		t.Fatalf("the description came back with %d bytes, want %d", len(d.Task.Description), len(huge))
	}
}

// PTM-849: a task that ptm finishes when its pull request merges still does after an import.
func TestImportKeepsWhatAWaitDoesWhenItClears(t *testing.T) {
	s, ctx := setupProject(t)
	tk := add(t, s, ctx, CreateTaskInput{Title: "One"})
	if _, err := s.AwaitPullRequest(ctx, "", tk.Key, "o/r", 1, "", "x", agent, ""); err != nil {
		t.Fatal(err)
	}
	exp, err := s.ExportProject(ctx, "RV")
	if err != nil {
		t.Fatal(err)
	}
	s2 := NewLocal(openTestDB(t, filepath.Join(t.TempDir(), "dst.db")))
	if _, err := s2.ImportProject(ctx, exp, ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	s2.SetWaitChecker(fixedWaits{"o/r#1": WaitCleared})
	if _, err := s2.EvaluateWaits(ctx, "RV", false); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s2, ctx, tk.Key); got.Status != model.StatusDone {
		t.Fatalf("after the merge the task is %s", got.Status)
	}

	bad := NewLocal(openTestDB(t, filepath.Join(t.TempDir(), "bad.db")))
	exp.Tasks[0].WaitThen = "explode"
	if _, err := bad.ImportProject(ctx, exp, ImportOptions{}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("a bad wait_then: %v", err)
	}
	exp.Tasks[0].WaitKind, exp.Tasks[0].WaitTarget, exp.Tasks[0].WaitThen = "", "", model.WaitThenDone
	if _, err := bad.ImportProject(ctx, exp, ImportOptions{}); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("a wait_then without a wait: %v", err)
	}
}
