package store

import (
	"context"
	"testing"

	"ptm/internal/model"
)

func TestBatchCreateRollbackAndDoneParentReopen(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "BAT", Name: "Batch"}); err != nil {
		t.Fatal(err)
	}
	parent, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "BAT", Title: "Done parent"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "BAT", parent.Key, "done", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	// Self-reference in batch fails and rolls back the entire batch.
	_, err = s.BatchCreateTasks(ctx, BatchCreateTasksInput{
		ProjectKey: "BAT",
		Tasks: []BatchTaskItem{
			{TmpID: "ok", Title: "Valid task"},
			{TmpID: "bad", Title: "Self ref", Refs: []InlineRefInput{{To: "@bad"}}},
		},
	})
	if err == nil {
		t.Fatal("expected error for self-ref in batch")
	}
	all, err := s.ListTasks(ctx, ListTasksFilter{ProjectKey: "BAT"})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("expected rollback to leave 1 task, got %d", len(all))
	}

	// Parent-child cycle in batch fails and rolls back.
	_, err = s.BatchCreateTasks(ctx, BatchCreateTasksInput{
		ProjectKey: "BAT",
		Tasks: []BatchTaskItem{
			{TmpID: "p1", Title: "P1", ParentRef: "@p2"},
			{TmpID: "p2", Title: "P2", ParentRef: "@p1"},
		},
	})
	if err == nil {
		t.Fatal("expected parent-child cycle error in batch")
	}
	all, _ = s.ListTasks(ctx, ListTasksFilter{ProjectKey: "BAT"})
	if len(all) != 1 {
		t.Fatalf("expected rollback after parent cycle, got %d", len(all))
	}

	// Batch adding under a done parent reopens that parent.
	res, err := s.BatchCreateTasks(ctx, BatchCreateTasksInput{
		ProjectKey: "BAT",
		Tasks: []BatchTaskItem{
			{Title: "New child 1", ParentRef: parent.Key},
			{Title: "New child 2", ParentRef: parent.Key},
		},
	})
	if err != nil {
		t.Fatalf("BatchCreateTasks under done parent: %v", err)
	}
	if len(res.Tasks) != 2 {
		t.Fatalf("expected 2 created tasks, got %d", len(res.Tasks))
	}
	reloadedParent, err := s.GetTask(ctx, "BAT", parent.Key)
	if err != nil {
		t.Fatal(err)
	}
	if reloadedParent.Status != model.StatusTodo {
		t.Fatalf("expected done parent to reopen to todo, got %s", reloadedParent.Status)
	}
}

func TestGetTreeWithOptionsAndLeafCountsWithCancelled(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "TR", Name: "Tree"}); err != nil {
		t.Fatal(err)
	}
	root, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "TR", Title: "Root", Kind: model.KindEpic})
	if err != nil {
		t.Fatal(err)
	}
	childA, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "TR", ParentRef: root.Key, Title: "Child A"})
	if err != nil {
		t.Fatal(err)
	}
	childB, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "TR", ParentRef: root.Key, Title: "Child B"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CancelTask(ctx, "TR", childB.Key, "not needed", false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	// Root has 1 non-cancelled child (childA), so root is composite and childA/childB are leaves.
	sum, err := s.GetProject(ctx, "TR")
	if err != nil {
		t.Fatal(err)
	}
	if sum.TotalTasks != 3 || sum.CompositeTasks != 1 || sum.TotalLeaves != 2 || sum.OpenLeaves != 1 || sum.ReadyLeaves != 1 {
		t.Fatalf("unexpected summary with cancelled leaf: %+v", sum)
	}

	// Status filter preserves root when childA matches todo.
	todoSt := model.StatusTodo
	todoTree, err := s.GetTreeWithOptions(ctx, TreeOptions{ProjectKey: "TR", Status: &todoSt})
	if err != nil {
		t.Fatal(err)
	}
	if len(todoTree) != 1 || len(todoTree[0].Children) != 1 || todoTree[0].Children[0].Key != childA.Key {
		t.Fatalf("unexpected todo-filtered tree: %+v", todoTree)
	}

	// Negative max_depth fails validation.
	neg := -1
	if _, err := s.GetTreeWithOptions(ctx, TreeOptions{ProjectKey: "TR", MaxDepth: &neg}); err == nil {
		t.Fatal("expected error for negative max_depth")
	}
}
