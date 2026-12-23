package store

import (
	"slices"
	"strings"
	"testing"

	"ptm/internal/model"
)

func refKeys(refs []model.TaskRef) []string {
	var out []string
	for _, r := range refs {
		out = append(out, r.Key)
	}
	slices.Sort(out)
	return out
}

func completeWith(t *testing.T, s *Store, key, resolution string) {
	t.Helper()
	if _, err := s.CompleteTask(t.Context(), "", key, resolution, false, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
}

// PTM-897: reopening a finished task says which tasks were built on it, done ones included, and
// keeps the resolution those tasks relied on.
func TestReopenReportsDependentsAndKeepsTheResolution(t *testing.T) {
	s, ctx := setupProject(t)
	epic := add(t, s, ctx, CreateTaskInput{Title: "Epic"})
	a := add(t, s, ctx, CreateTaskInput{Title: "a", ParentRef: epic.Key})
	b := add(t, s, ctx, CreateTaskInput{Title: "b", DependsOn: []string{a.Key}})
	c := add(t, s, ctx, CreateTaskInput{Title: "c", DependsOn: []string{a.Key}})
	d := add(t, s, ctx, CreateTaskInput{Title: "waits on the epic", DependsOn: []string{epic.Key}})
	completeWith(t, s, a.Key, "Uses port 80")
	completeWith(t, s, b.Key, "built on 80")

	_, deps, err := s.ReopenTaskWithOptions(ctx, "", a.Key, ReopenOptions{}, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := refKeys(deps), []string{b.Key, c.Key, d.Key}; !slices.Equal(got, want) {
		t.Fatalf("dependents = %v, want %v", got, want)
	}
	if status(t, s, ctx, b.Key).NeedsUpdate {
		t.Fatal("flagged without flag_dependents")
	}
	got := status(t, s, ctx, a.Key)
	if got.Resolution != "" || len(got.Comments) != 1 || !strings.Contains(got.Comments[0].Body, "Uses port 80") {
		t.Fatalf("the old resolution is not a comment: %q %+v", got.Resolution, got.Comments)
	}

	completeWith(t, s, a.Key, "Uses port 8080")
	if _, _, err := s.ReopenTaskWithOptions(ctx, "", a.Key, ReopenOptions{FlagDependents: true}, agent, ""); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{b.Key, c.Key, d.Key} {
		if tk := status(t, s, ctx, k); !tk.NeedsUpdate || !strings.Contains(tk.NeedsUpdateReason, a.Key) {
			t.Errorf("%s was not flagged: %+v", k, tk.Task)
		}
	}
	if status(t, s, ctx, b.Key).Status != model.StatusDone {
		t.Error("flagging reopened the dependent")
	}
}

// Nothing was built on a task that was never finished, and its dependents still wait on it.
func TestReopeningACancelledTaskReportsNoDependents(t *testing.T) {
	s, ctx := setupProject(t)
	a := add(t, s, ctx, CreateTaskInput{Title: "a"})
	add(t, s, ctx, CreateTaskInput{Title: "b", DependsOn: []string{a.Key}})
	if _, _, err := s.CancelTask(ctx, "", a.Key, "not needed", false, agent, ""); err != nil {
		t.Fatal(err)
	}
	_, deps, err := s.ReopenTaskWithOptions(ctx, "", a.Key, ReopenOptions{FlagDependents: true}, agent, "")
	if err != nil || len(deps) != 0 {
		t.Fatalf("dependents = %v, %v", deps, err)
	}
	if got := status(t, s, ctx, a.Key); len(got.Comments) != 1 || !strings.Contains(got.Comments[0].Body, "not needed") {
		t.Fatalf("the reason for cancelling is lost: %+v", got.Comments)
	}
}

// A parent whose pull request is still open is reopened only to wait: it keeps its resolution
// and gets no comment about it.
func TestReopenCanKeepTheResolution(t *testing.T) {
	s, ctx := setupProject(t)
	a := add(t, s, ctx, CreateTaskInput{Title: "a"})
	completeWith(t, s, a.Key, "Shipped")
	if _, _, err := s.ReopenTaskWithOptions(ctx, "", a.Key, ReopenOptions{KeepResolution: true}, agent, ""); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, a.Key); got.Resolution != "Shipped" || len(got.Comments) != 0 {
		t.Fatalf("resolution %q, comments %+v", got.Resolution, got.Comments)
	}
}

// PTM-895: a parent that was in progress only because of its child is ready again once that
// child is gone.
func TestParentIsReadyAgainWhenItsOnlyChildGoes(t *testing.T) {
	for name, remove := range map[string]func(*Store, string) error{
		"cancel": func(s *Store, k string) error {
			_, _, err := s.CancelTask(t.Context(), "", k, "no", false, agent, "")
			return err
		},
		"delete": func(s *Store, k string) error {
			_, err := s.DeleteTask(t.Context(), "", k, false, false, agent, "")
			return err
		},
		"move": func(s *Store, k string) error {
			_, err := s.MoveTask(t.Context(), "", k, "none", agent, "")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, ctx := setupProject(t)
			top := add(t, s, ctx, CreateTaskInput{Title: "Top"})
			mid := add(t, s, ctx, CreateTaskInput{Title: "Mid", ParentRef: top.Key})
			leaf := add(t, s, ctx, CreateTaskInput{Title: "Leaf", ParentRef: mid.Key})
			if _, err := s.StartTask(ctx, "", leaf.Key, false, agent, ""); err != nil {
				t.Fatal(err)
			}
			if err := remove(s, leaf.Key); err != nil {
				t.Fatal(err)
			}
			got := status(t, s, ctx, mid.Key)
			if got.Status != model.StatusTodo || got.ClaimedBy != "" || got.EffectiveState != model.EffectiveReady {
				t.Errorf("parent is %s, claimed by %q, %s", got.Status, got.ClaimedBy, got.EffectiveState)
			}
			if got := status(t, s, ctx, top.Key); got.Status != model.StatusTodo {
				t.Errorf("grandparent is %s", got.Status)
			}
		})
	}
}

// A parent someone started themselves, once its subtasks were cancelled, stays theirs when one of
// those is deleted.
func TestParentAnAgentStartedStaysItsOwn(t *testing.T) {
	s, ctx := setupProject(t)
	parent := add(t, s, ctx, CreateTaskInput{Title: "Parent"})
	child := add(t, s, ctx, CreateTaskInput{Title: "Child", ParentRef: parent.Key})
	if _, _, err := s.CancelTask(ctx, "", child.Key, "no", false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTask(ctx, "", parent.Key, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteTask(ctx, "", child.Key, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, parent.Key); got.Status != model.StatusInProgress {
		t.Fatalf("parent is %s", got.Status)
	}
}
