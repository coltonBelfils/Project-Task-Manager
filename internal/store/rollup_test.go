package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
)

func TestRollupFinishedWorkAndHiding(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "rollup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	s := NewLocal(conn)
	ctx := context.Background()

	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "RU", Name: "Rollup"}); err != nil {
		t.Fatal(err)
	}
	epic, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "RU", Title: "Big epic", Kind: model.KindEpic})
	if err != nil {
		t.Fatal(err)
	}
	s1, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "RU", ParentRef: epic.Key, Title: "Step 1"})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "RU", ParentRef: epic.Key, Title: "Step 2"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "RU", Title: "Unrelated task"})
	if err != nil {
		t.Fatal(err)
	}

	// Refuses to roll up an open epic.
	if _, err := s.RollupTask(ctx, "RU", epic.Key, "", model.OwnerAgent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("expected validation error rolling up open epic, got %v", err)
	}

	// Finish s1 and cancel s2 -> auto-completes epic.
	if _, err := s.CompleteTask(ctx, "RU", s1.Key, "Done step 1", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CancelTask(ctx, "RU", s2.Key, "No longer needed", false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	res, err := s.RollupTask(ctx, "RU", epic.Key, "", model.OwnerAgent, "")
	if err != nil {
		t.Fatalf("RollupTask failed: %v", err)
	}
	if res.RolledUpCount != 2 || len(res.RolledUpKeys) != 2 {
		t.Fatalf("unexpected rollup result: %+v", res)
	}
	if !strings.Contains(res.Task.Resolution, s1.Key) || !strings.Contains(res.Task.Resolution, "Done step 1") || !strings.Contains(res.Task.Resolution, s2.Key) {
		t.Fatalf("expected summary in epic resolution, got %q", res.Task.Resolution)
	}

	// Default ListTasks hides rolled-up subtasks; IncludeRolledUp shows them.
	listed, err := s.ListTasks(ctx, ListTasksFilter{ProjectKey: "RU"})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 {
		t.Fatalf("expected 2 tasks in default ListTasks (epic + other), got %d: %+v", len(listed), listed)
	}
	listedAll, err := s.ListTasks(ctx, ListTasksFilter{ProjectKey: "RU", IncludeRolledUp: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(listedAll) != 4 {
		t.Fatalf("expected 4 tasks with IncludeRolledUp, got %d", len(listedAll))
	}

	// Default GetTreeWithOptions hides rolled-up subtasks; IncludeRolledUp shows them.
	tree, err := s.GetTreeWithOptions(ctx, TreeOptions{ProjectKey: "RU"})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range tree {
		if n.Key == epic.Key && len(n.Children) != 0 {
			t.Fatalf("expected rolled-up epic to have 0 children in default tree, got %d", len(n.Children))
		}
	}
	treeAll, err := s.GetTreeWithOptions(ctx, TreeOptions{ProjectKey: "RU", IncludeRolledUp: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range treeAll {
		if n.Key == epic.Key && len(n.Children) != 2 {
			t.Fatalf("expected 2 children with IncludeRolledUp, got %d", len(n.Children))
		}
	}

	// GetContext hides rolled-up children on the epic, while GetTask on a rolled-up leaf still works.
	dossier, err := s.GetContext(ctx, "RU", epic.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(dossier.Children) != 0 {
		t.Fatalf("expected 0 children in GetContext for rolled-up epic, got %d", len(dossier.Children))
	}
	leafDetail, err := s.GetTask(ctx, "RU", s1.Key)
	if err != nil {
		t.Fatal(err)
	}
	if leafDetail.RolledUpIntoKey != epic.Key {
		t.Fatalf("expected RolledUpIntoKey=%s, got %q", epic.Key, leafDetail.RolledUpIntoKey)
	}

	// GetProjectGraph hides rolled-up nodes.
	graph, err := s.GetProjectGraph(ctx, "RU")
	if err != nil {
		t.Fatal(err)
	}
	if len(graph.Nodes) != 2 {
		t.Fatalf("expected 2 nodes in graph (epic + %s), got %d", other.Key, len(graph.Nodes))
	}
}
