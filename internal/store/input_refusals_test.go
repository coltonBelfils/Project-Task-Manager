package store

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

// Bad input is refused with VALIDATION_ERROR, whichever interface it came through.
func TestBadInputIsRefused(t *testing.T) {
	s, ctx := setupProject(t)
	a := add(t, s, ctx, CreateTaskInput{Title: "A"}).Key
	b := add(t, s, ctx, CreateTaskInput{Title: "B"}).Key
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "OTH", Name: "Other"}); err != nil {
		t.Fatal(err)
	}
	other := add(t, s, ctx, CreateTaskInput{ProjectKey: "OTH", Title: "Elsewhere"}).Key
	agent := model.OwnerAgent
	create := func(in CreateTaskInput) error {
		in.ProjectKey, in.Title = "RV", "Bad"
		_, err := s.CreateTask(ctx, in)
		return err
	}
	for name, err := range map[string]error{
		"kind":     create(CreateTaskInput{Kind: "bogus"}),
		"owner":    create(CreateTaskInput{OwnerRole: "bogus"}),
		"priority": create(CreateTaskInput{Priority: ptr(model.Priority(9))}),
		"split owner": func() error {
			_, err := s.SplitTask(ctx, "", a, []string{"1", "2"}, false, ptr(model.OwnerRole("bogus")), agent, "")
			return err
		}(),
		"split into one": func() error {
			_, err := s.SplitTask(ctx, "", a, []string{"1", " "}, false, nil, agent, "")
			return err
		}(),
		"parent of another project": func() error { _, err := s.MoveTask(ctx, "", a, other, agent, ""); return err }(),
		"tree direction":            func() error { _, err := s.GetDependencyTree(ctx, "", a, "sideways"); return err }(),
		"relation type":             func() error { _, _, _, err := s.AddReference(ctx, "", a, b, "bogus", "", agent, ""); return err }(),
		"reference to itself":       func() error { _, _, _, err := s.AddReference(ctx, "", a, a, "", "", agent, ""); return err }(),
		"empty comment":             func() error { _, err := s.AddComment(ctx, "", a, "  ", agent, ""); return err }(),
	} {
		if appCode(err) != model.ErrCodeValidation {
			t.Errorf("%s: %v", name, err)
		}
	}
	if tasks, err := s.ListTasks(ctx, ListTasksFilter{ProjectKey: "RV"}); err != nil || len(tasks) != 2 {
		t.Errorf("a refused call left tasks behind: %d %v", len(tasks), err)
	}
}

// Lint names a dependency that can never be done and a leaf too big for one session.
func TestLintCancelledPrerequisiteAndOversizedLeaf(t *testing.T) {
	s, ctx := setupProject(t)
	gone := add(t, s, ctx, CreateTaskInput{Title: "Gone"}).Key
	waits := add(t, s, ctx, CreateTaskInput{Title: "Waits", DependsOn: []string{gone}}).Key
	if _, _, err := s.CancelTask(ctx, "", gone, "", false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	files := add(t, s, ctx, CreateTaskInput{Title: "Many files", FileRefs: strings.Fields("a b c d e f")}).Key
	long := add(t, s, ctx, CreateTaskInput{Title: "Long", Description: strings.Repeat("x", 801)}).Key
	issues, err := s.Lint(ctx, "RV", false)
	if err != nil {
		t.Fatal(err)
	}
	hints := map[string]string{}
	for _, is := range issues {
		hints[is.Code+" "+is.TaskKey] += is.Hint
	}
	for issue, want := range map[string]string{
		"DEPENDENCY_CANCELLED " + waits: `remove_deps: ["` + gone + `"]`,
		"POSSIBLE_NON_ATOMIC " + files:  `split: "` + files + `"`,
		"POSSIBLE_NON_ATOMIC " + long:   `split: "` + long + `"`,
	} {
		if !strings.Contains(hints[issue], want) {
			t.Errorf("%s: want a hint with %s, got %q", issue, want, hints[issue])
		}
	}
}
