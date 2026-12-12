package store

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
)

func TestExportImportRoundTripByteIdentical(t *testing.T) {
	conn1, err := db.Open(filepath.Join(t.TempDir(), "src.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn1.Close()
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
	conn2, err := db.Open(filepath.Join(t.TempDir(), "dst.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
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
	conn, err := db.Open(filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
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
	conn2, err := db.Open(filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	s2 := NewLocal(conn2)
	res, err = s2.ImportProject(ctx, exp, ImportOptions{DryRun: true})
	if err != nil || len(res.Replaced) != 0 || res.RequiresForce || res.Imported.Tasks != 2 {
		t.Fatalf("fresh dry run = %+v, %v", res, err)
	}
	if _, err := s2.GetProject(ctx, "DRY"); appCode(err) != model.ErrCodeNotFound {
		t.Fatalf("fresh dry run created the project: %v", err)
	}
}
