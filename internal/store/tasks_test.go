package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return New(conn)
}

func TestMultiProjectAndCWDDetection(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	rootA := filepath.Join(t.TempDir(), "lowlight")
	subA := filepath.Join(rootA, "internal", "sema")
	if err := os.MkdirAll(subA, 0o755); err != nil {
		t.Fatal(err)
	}
	rootB := filepath.Join(t.TempDir(), "ptm")
	if err := os.MkdirAll(rootB, 0o755); err != nil {
		t.Fatal(err)
	}

	pA, err := s.CreateProject(ctx, CreateProjectInput{Key: "low", Name: "Lowlight", RootPath: rootA})
	if err != nil {
		t.Fatalf("CreateProject A: %v", err)
	}
	if pA.Key != "LOW" {
		t.Fatalf("expected normalized key LOW, got %q", pA.Key)
	}
	pB, err := s.CreateProject(ctx, CreateProjectInput{Key: "PTM", Name: "Project Todo Manager", RootPath: rootB})
	if err != nil {
		t.Fatalf("CreateProject B: %v", err)
	}

	tA1, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Fix sema"})
	if err != nil {
		t.Fatal(err)
	}
	tB1, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "Build CLI"})
	if err != nil {
		t.Fatal(err)
	}
	if tA1.Key != "LOW-1" || tB1.Key != "PTM-1" {
		t.Fatalf("unexpected keys: %s, %s", tA1.Key, tB1.Key)
	}

	detected, err := s.DetectProject(ctx, subA)
	if err != nil {
		t.Fatal(err)
	}
	if detected == nil || detected.Key != "LOW" {
		t.Fatalf("expected detected project LOW, got %+v", detected)
	}

	// Marker file overrides directory path.
	markerDir := filepath.Join(subA, "nested-ptm")
	if err := os.MkdirAll(markerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(markerDir, ".ptm-project"), []byte(pB.Key+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	detected2, err := s.DetectProject(ctx, markerDir)
	if err != nil {
		t.Fatal(err)
	}
	if detected2 == nil || detected2.Key != "PTM" {
		t.Fatalf("expected marker override PTM, got %+v", detected2)
	}

	list, err := s.ListProjects(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 projects, got %d", len(list))
	}
}

func TestCompositeRollupsAndGuardrails(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "LOW", Name: "Lowlight"}); err != nil {
		t.Fatal(err)
	}

	epic, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Phase 1", Kind: model.KindEpic})
	if err != nil {
		t.Fatal(err)
	}
	c1, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", ParentRef: epic.Key, Title: "Subtask 1"})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", ParentRef: epic.Key, Title: "Subtask 2", OwnerRole: model.OwnerUser, Kind: model.KindDecision})
	if err != nil {
		t.Fatal(err)
	}

	// Composite parent cannot be started directly.
	if _, err := s.StartTask(ctx, "LOW", epic.Key, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected ExitGuardrail starting composite parent, got %v", err)
	}

	// Starting leaf c1 bubbles in_progress to composite parent.
	if _, err := s.StartTask(ctx, "LOW", c1.Key, false, model.OwnerAgent, ""); err != nil {
		t.Fatalf("StartTask c1: %v", err)
	}
	epDetail, err := s.GetTask(ctx, "LOW", epic.Key)
	if err != nil {
		t.Fatal(err)
	}
	if epDetail.Status != model.StatusInProgress {
		t.Fatalf("expected epic status in_progress, got %s", epDetail.Status)
	}

	// Agent cannot start or complete user task c2.
	if _, err := s.StartTask(ctx, "LOW", c2.Key, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected ExitGuardrail for user task start, got %v", err)
	}
	if _, err := s.CompleteTask(ctx, "LOW", c2.Key, "yes", false, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected ExitGuardrail for user task complete, got %v", err)
	}

	// Complete c1, then complete c2 by user -> parent auto-completes!
	if _, err := s.CompleteTask(ctx, "LOW", c1.Key, "implemented", false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	compRes, err := s.CompleteTask(ctx, "LOW", c2.Key, "chosen option A", true, false, model.OwnerAgent, "")
	if err != nil {
		t.Fatalf("CompleteTask c2 by user: %v", err)
	}
	if len(compRes.AutoCompleted) != 1 || compRes.AutoCompleted[0] != epic.Key {
		t.Fatalf("expected auto-complete of %s, got %+v", epic.Key, compRes.AutoCompleted)
	}

	// Adding a new subtask under done parent auto-reopens parent!
	c3, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", ParentRef: epic.Key, Title: "Subtask 3"})
	if err != nil {
		t.Fatal(err)
	}
	epAfter, err := s.GetTask(ctx, "LOW", epic.Key)
	if err != nil {
		t.Fatal(err)
	}
	if epAfter.Status != model.StatusTodo || epAfter.ChildrenTotal != 3 || epAfter.ChildrenDone != 2 {
		t.Fatalf("expected epic reopened with 2/3 done, got status=%s %d/%d", epAfter.Status, epAfter.ChildrenDone, epAfter.ChildrenTotal)
	}

	// Version conflict test on UpdateTask.
	wrongVer := int64(999)
	newTitle := "Renamed"
	if _, err := s.UpdateTask(ctx, "LOW", c3.Key, UpdateTaskInput{Title: &newTitle, ExpectedVersion: &wrongVer}); model.ExitCodeFor(err) != model.ExitConflict {
		t.Fatalf("expected ExitConflict on version mismatch, got %v", err)
	}
}

func TestSplitTaskAndComments(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "PTM", Name: "PTM"}); err != nil {
		t.Fatal(err)
	}
	root, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "Build API"})
	if err != nil {
		t.Fatal(err)
	}

	children, err := s.SplitTask(ctx, "PTM", root.Key, []string{"Add router", "Add SSE", "Write tests"}, true, nil, model.OwnerAgent, "claude")
	if err != nil {
		t.Fatalf("SplitTask: %v", err)
	}
	if len(children) != 3 {
		t.Fatalf("expected 3 children, got %d", len(children))
	}
	if len(children[1].BlockingDeps) != 1 || children[1].BlockingDeps[0].Key != children[0].Key {
		t.Fatalf("expected chained dependency on %s, got %+v", children[0].Key, children[1].BlockingDeps)
	}

	c, err := s.AddComment(ctx, "PTM", children[0].Key, "Started router setup", model.OwnerAgent, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if c.Body != "Started router setup" {
		t.Fatalf("unexpected comment body: %q", c.Body)
	}

	detail, err := s.GetTask(ctx, "PTM", children[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(detail.Comments))
	}
}

func TestTaskDifficultyLifecycleAndFilters(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "LOW", Name: "Lowlight"}); err != nil {
		t.Fatal(err)
	}

	// Reject invalid difficulty on create.
	if _, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Bad", Difficulty: "bogus"}); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected validation error on invalid difficulty, got %v", err)
	}

	t1, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Rename var", Difficulty: "TRIVIAL"})
	if err != nil {
		t.Fatal(err)
	}
	if t1.Difficulty != model.DifficultyTrivial {
		t.Fatalf("expected normalized difficulty trivial, got %q", t1.Difficulty)
	}

	t2, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Rewrite backend", Difficulty: model.DifficultyExpert})
	if err != nil {
		t.Fatal(err)
	}

	// Filter via ListTasks and GetReady.
	dExpert := model.DifficultyExpert
	list, err := s.ListTasks(ctx, ListTasksFilter{ProjectKey: "LOW", Difficulty: &dExpert})
	if err != nil || len(list) != 1 || list[0].Key != t2.Key {
		t.Fatalf("ListTasks difficulty filter failed: err=%v list=%+v", err, list)
	}
	ready, err := s.GetReady(ctx, ReadyOptions{ProjectKey: "LOW", Difficulty: &dExpert})
	if err != nil || len(ready) != 1 || ready[0].Key != t2.Key {
		t.Fatalf("GetReady difficulty filter failed: err=%v ready=%+v", err, ready)
	}

	// Update and clear with "none".
	dHard := model.DifficultyHard
	updated, err := s.UpdateTask(ctx, "LOW", t1.Key, UpdateTaskInput{Difficulty: &dHard})
	if err != nil || updated.Difficulty != model.DifficultyHard {
		t.Fatalf("UpdateTask difficulty failed: err=%v updated=%+v", err, updated)
	}
	dClear := model.Difficulty("none")
	cleared, err := s.UpdateTask(ctx, "LOW", t1.Key, UpdateTaskInput{Difficulty: &dClear})
	if err != nil || cleared.Difficulty != "" {
		t.Fatalf("UpdateTask clear difficulty failed: err=%v cleared=%+v", err, cleared)
	}
}
