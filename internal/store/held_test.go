package store

import (
	"context"
	"strings"
	"testing"

	"ptm/internal/model"
)

// heldActions are the ways to take a task out of its holder's hands without take_over.
func heldActions(s *Store) map[string]func(ctx context.Context, epic, leaf string, role model.OwnerRole) error {
	return map[string]func(ctx context.Context, epic, leaf string, role model.OwnerRole) error{
		"done": func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
			_, err := s.CompleteTask(ctx, "", leaf, "x", false, false, false, role, "")
			return err
		},
		"done with children": func(ctx context.Context, epic, _ string, role model.OwnerRole) error {
			_, err := s.CompleteTask(ctx, "", epic, "x", false, true, false, role, "")
			return err
		},
		"cancel": func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
			_, _, err := s.CancelTask(ctx, "", leaf, "x", false, role, "")
			return err
		},
		"cancel parent": func(ctx context.Context, epic, _ string, role model.OwnerRole) error {
			_, _, err := s.CancelTask(ctx, "", epic, "x", false, role, "")
			return err
		},
		"block": func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
			_, err := s.BlockTask(ctx, "", leaf, "x", role, "")
			return err
		},
		"split": func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
			_, err := s.SplitTask(ctx, "", leaf, []string{"a", "b"}, false, nil, role, "")
			return err
		},
		"add a subtask": func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
			_, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "RV", Title: "Sub", ParentRef: leaf, ActorRole: role})
			return err
		},
		"add subtasks in a batch": func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
			_, err := s.BatchCreateTasks(ctx, BatchCreateTasksInput{ProjectKey: "RV", ActorRole: role,
				Tasks: []BatchTaskItem{{TmpID: "a", Title: "A", ParentRef: leaf}, {Title: "B", ParentRef: "@a"}}})
			return err
		},
		"move a task under it": func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
			other, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "RV", Title: "Other"})
			if err != nil {
				return err
			}
			_, err = s.MoveTask(ctx, "", other.Key, leaf, role, "")
			return err
		},
		"delete": func(ctx context.Context, _, leaf string, role model.OwnerRole) error {
			_, err := s.DeleteTask(ctx, "", leaf, false, false, role, "")
			return err
		},
		"delete parent": func(ctx context.Context, epic, _ string, role model.OwnerRole) error {
			_, err := s.DeleteTask(ctx, "", epic, true, false, role, "")
			return err
		},
	}
}

func TestOnlyTheHolderOrTheUserEndsAHeldTask(t *testing.T) {
	for name := range heldActions(nil) {
		t.Run(name, func(t *testing.T) {
			s, ctx := setupProject(t)
			join(t, s, "blue")
			join(t, s, "green")
			act := heldActions(s)[name]
			held := func() (string, string) {
				t.Helper()
				epic := add(t, s, ctx, CreateTaskInput{Title: "Epic"})
				leaf := add(t, s, ctx, CreateTaskInput{Title: "Leaf", ParentRef: epic.Key})
				if err := start(s, "blue", leaf.Key); err != nil {
					t.Fatal(err)
				}
				return epic.Key, leaf.Key
			}

			epic, leaf := held()
			for _, other := range []string{"green", ""} {
				err := act(WithAgent(ctx, other), epic, leaf, agent)
				if appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), "blue") || !strings.Contains(err.Error(), leaf) {
					t.Fatalf("as %q: %v", other, err)
				}
			}
			if d, err := s.GetTask(ctx, "", leaf); err != nil || d.Task.Status != model.StatusInProgress || d.Task.ClaimedBy != "blue" {
				t.Fatalf("refused, but changed: %+v %v", d.Task, err)
			}
			if err := act(WithAgent(ctx, "Blue"), epic, leaf, agent); err != nil {
				t.Fatalf("the holder: %v", err)
			}

			epic, leaf = held()
			if err := act(ctx, epic, leaf, model.OwnerUser); err != nil {
				t.Fatalf("the user: %v", err)
			}

			// A holder that left the team no longer stands in the way.
			epic, leaf = held()
			if err := s.LeaveTeam(ctx, "blue"); err != nil {
				t.Fatal(err)
			}
			if err := act(WithAgent(ctx, "green"), epic, leaf, agent); err != nil {
				t.Fatalf("after the holder left: %v", err)
			}
		})
	}
}

// by_user on an agent's task is the calling agent's word, so it does not override a holder;
// take_over does. It still finishes what the user started.
func TestByUserDoesNotOverrideAnAgentsClaim(t *testing.T) {
	s, ctx := setupProject(t)
	join(t, s, "blue")
	join(t, s, "green")
	green := WithAgent(ctx, "green")
	done := func(key string) error {
		_, err := s.CompleteTask(green, "", key, "x", true, false, false, agent, "")
		return err
	}
	tk := add(t, s, ctx, CreateTaskInput{Title: "One"})
	if err := start(s, "blue", tk.Key); err != nil {
		t.Fatal(err)
	}
	if err := done(tk.Key); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("by_user over blue's claim: %v", err)
	}
	if _, err := s.StartTask(WithTakeOver(green), "", tk.Key, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if err := done(tk.Key); err != nil {
		t.Fatal(err)
	}

	mine := add(t, s, ctx, CreateTaskInput{Title: "Two"})
	if _, err := s.StartTask(ctx, "", mine.Key, false, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTask(green, "", mine.Key, "x", agent, ""); appCode(err) != model.ErrCodeConflict {
		t.Fatalf("a task the user started: %v", err)
	}
	if err := done(mine.Key); err != nil {
		t.Fatalf("the user says it is done: %v", err)
	}
}

// When a wait clears, the holder gets the task back and ptm then finishes it itself.
func TestClearedWaitFinishesAHeldTask(t *testing.T) {
	s, ctx := setupProject(t)
	join(t, s, "blue")
	tk := add(t, s, ctx, CreateTaskInput{Title: "One"})
	if err := start(s, "blue", tk.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AwaitPullRequest(WithAgent(ctx, "blue"), "", tk.Key, "o/r", 1, "", "x", agent, ""); err != nil {
		t.Fatal(err)
	}
	s.SetWaitChecker(fixedWaits{"o/r#1": WaitCleared})
	if _, err := s.EvaluateWaits(ctx, "RV", false); err != nil {
		t.Fatal(err)
	}
	if d, err := s.GetTask(ctx, "", tk.Key); err != nil || d.Task.Status != model.StatusDone {
		t.Fatalf("after the merge: %+v %v", d.Task, err)
	}
}

// PTM-949: a leaf stops being one when a subtask becomes open under it, which ends its
// holder's claim. That holds for a cancelled subtask reopened and a task moved in from
// another project too.
func TestHeldTaskKeepsItsClaimWhenAnotherAgentAddsWork(t *testing.T) {
	s, ctx := setupProject(t)
	join(t, s, "blue")
	leaf := add(t, s, ctx, CreateTaskInput{Title: "Leaf"})
	sub := add(t, s, ctx, CreateTaskInput{Title: "Dropped", ParentRef: leaf.Key})
	if _, _, err := s.CancelTask(ctx, "", sub.Key, "x", false, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "SRC", Name: "Source"}); err != nil {
		t.Fatal(err)
	}
	other := add(t, s, ctx, CreateTaskInput{ProjectKey: "SRC", Title: "Elsewhere"})
	if err := start(s, "blue", leaf.Key); err != nil {
		t.Fatal(err)
	}
	green := WithAgent(ctx, "green")
	_, reopenErr := s.ReopenTask(green, "", sub.Key, agent, "")
	_, moveErr := s.MoveTaskToProject(green, "SRC", other.Key, "RV", leaf.Key, agent, "")
	for name, err := range map[string]error{"reopen": reopenErr, "move to project": moveErr} {
		if appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), "blue") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if d, err := s.GetTask(ctx, "", leaf.Key); err != nil || d.Task.ClaimedBy != "blue" {
		t.Fatalf("claim lost: %+v %v", d.Task, err)
	}
	if _, err := s.ReopenTask(WithAgent(ctx, "blue"), "", sub.Key, agent, ""); err != nil {
		t.Fatalf("the holder: %v", err)
	}
}
