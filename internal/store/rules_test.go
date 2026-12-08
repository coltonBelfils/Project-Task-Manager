package store

import (
	"reflect"
	"strings"
	"testing"

	"ptm/internal/model"
)

func addRule(t *testing.T, s *Store, target string, in RuleInput) {
	t.Helper()
	if _, err := s.AddInvalidationRule(t.Context(), "", target, in, agent, ""); err != nil {
		t.Fatal(err)
	}
}

func complete(t *testing.T, s *Store, key string, children bool) model.CompleteResult {
	t.Helper()
	res, err := s.CompleteTask(t.Context(), "", key, "ok", false, children, false, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestRuleFlagsTargetAndOpenChildren(t *testing.T) {
	s, ctx := setupProject(t)
	src := add(t, s, ctx, CreateTaskInput{Title: "source"})
	target := add(t, s, ctx, CreateTaskInput{Title: "target"})
	open := add(t, s, ctx, CreateTaskInput{Title: "open", ParentRef: target.Key})
	done := add(t, s, ctx, CreateTaskInput{Title: "done", ParentRef: target.Key})
	direct := add(t, s, ctx, CreateTaskInput{Title: "direct", ParentRef: target.Key})
	complete(t, s, done.Key, false)
	if _, err := s.FlagNeedsUpdate(ctx, "", direct.Key, "own reason", false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	addRule(t, s, target.Key, RuleInput{WhenRef: src.Key, Reason: "API changed"})

	res := complete(t, s, src.Key, false)
	if want := []string{target.Key, open.Key}; !reflect.DeepEqual(res.FlaggedStale, want) {
		t.Fatalf("flagged %v, want %v", res.FlaggedStale, want)
	}
	if d := status(t, s, ctx, target.Key); d.NeedsUpdateReason != src.Key+" was completed: API changed" || len(d.StaleWhen) != 1 {
		t.Errorf("target: reason %q, rules %v", d.NeedsUpdateReason, d.StaleWhen)
	}
	if d := status(t, s, ctx, direct.Key); d.NeedsUpdateReason != "own reason" {
		t.Errorf("direct flag on a subtask was overwritten: %q", d.NeedsUpdateReason)
	}
	if status(t, s, ctx, done.Key).NeedsUpdate {
		t.Error("done subtask was flagged")
	}

	// A directly flagged target keeps its own reason when the rule fires again.
	if _, err := s.FlagNeedsUpdate(ctx, "", target.Key, "by hand", false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReopenTask(ctx, "", src.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
	if res := complete(t, s, src.Key, false); len(res.FlaggedStale) != 0 {
		t.Errorf("re-flagged %v", res.FlaggedStale)
	}
	if d := status(t, s, ctx, target.Key); d.NeedsUpdateReason != "by hand" {
		t.Errorf("direct flag overwritten: %q", d.NeedsUpdateReason)
	}
}

func TestRuleFiresForAutoCompletedParentsAndCompletedChildren(t *testing.T) {
	s, ctx := setupProject(t)
	epic := add(t, s, ctx, CreateTaskInput{Title: "epic"})
	a := add(t, s, ctx, CreateTaskInput{Title: "a", ParentRef: epic.Key})
	b := add(t, s, ctx, CreateTaskInput{Title: "b", ParentRef: epic.Key})
	afterEpic := add(t, s, ctx, CreateTaskInput{Title: "after epic"})
	addRule(t, s, afterEpic.Key, RuleInput{WhenRef: epic.Key})
	addRule(t, s, epic.Key, RuleInput{WhenRef: b.Key}) // must not stop epic from completing
	if res := complete(t, s, a.Key, false); len(res.FlaggedStale) != 0 {
		t.Fatalf("fired early: %v", res.FlaggedStale)
	}
	res := complete(t, s, b.Key, false)
	if !reflect.DeepEqual(res.AutoCompleted, []string{epic.Key}) || !reflect.DeepEqual(res.FlaggedStale, []string{afterEpic.Key}) {
		t.Fatalf("auto %v, flagged %v", res.AutoCompleted, res.FlaggedStale)
	}

	parent := add(t, s, ctx, CreateTaskInput{Title: "parent"})
	kid := add(t, s, ctx, CreateTaskInput{Title: "kid", ParentRef: parent.Key})
	dep := add(t, s, ctx, CreateTaskInput{Title: "downstream"})
	afterKid := add(t, s, ctx, CreateTaskInput{Title: "after kid"})
	if _, _, err := s.AddDependency(ctx, "", dep.Key, afterKid.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
	addRule(t, s, afterKid.Key, RuleInput{WhenRef: kid.Key, CascadeDependents: true})
	if res := complete(t, s, parent.Key, true); !reflect.DeepEqual(res.FlaggedStale, []string{afterKid.Key, dep.Key}) {
		t.Fatalf("flagged %v", res.FlaggedStale)
	}

	// Cancelling the last open subtask completes the parent, which also fires its rules.
	p2 := add(t, s, ctx, CreateTaskInput{Title: "p2"})
	k1 := add(t, s, ctx, CreateTaskInput{Title: "k1", ParentRef: p2.Key})
	k2 := add(t, s, ctx, CreateTaskInput{Title: "k2", ParentRef: p2.Key})
	late := add(t, s, ctx, CreateTaskInput{Title: "late"})
	addRule(t, s, late.Key, RuleInput{WhenRef: p2.Key})
	complete(t, s, k1.Key, false)
	if _, _, err := s.CancelTask(ctx, "", k2.Key, "", false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if !status(t, s, ctx, late.Key).NeedsUpdate {
		t.Error("rule did not fire when the parent completed through a cancel")
	}
}

func TestRuleCRUDAndExport(t *testing.T) {
	s, ctx := setupProject(t)
	a := add(t, s, ctx, CreateTaskInput{Title: "a"})
	b := add(t, s, ctx, CreateTaskInput{Title: "b"})
	if _, err := s.AddInvalidationRule(ctx, "", a.Key, RuleInput{WhenRef: a.Key}, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Errorf("self rule: %v", err)
	}
	addRule(t, s, b.Key, RuleInput{WhenRef: a.Key, Reason: "first"})
	addRule(t, s, b.Key, RuleInput{WhenRef: a.Key, Reason: "second", IncludeDone: true})
	rules, err := s.ListInvalidationRules(ctx, "RV", false)
	if err != nil || len(rules) != 1 || rules[0].Reason != "second" || !rules[0].IncludeDone {
		t.Fatalf("rules %+v, err %v", rules, err)
	}
	g, err := s.GetProjectGraph(ctx, "RV")
	if err != nil || len(g.Edges) != 1 || g.Edges[0].Type != "makes_stale" {
		t.Fatalf("graph edges %+v, err %v", g.Edges, err)
	}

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
	if rules, _ = s.ListInvalidationRules(ctx, "", true); len(rules) != 1 || rules[0].Reason != "second" {
		t.Fatalf("after import: %+v", rules)
	}

	if _, _, err := s.RemoveInvalidationRule(ctx, "", b.Key, a.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RemoveInvalidationRule(ctx, "", b.Key, a.Key, agent, ""); appCode(err) != model.ErrCodeNotFound {
		t.Errorf("second remove: %v", err)
	}
	complete(t, s, a.Key, false)
	if _, err := s.AddInvalidationRule(ctx, "", b.Key, RuleInput{WhenRef: a.Key}, agent, ""); err == nil || !strings.Contains(err.Error(), "already done") {
		t.Errorf("rule on a done task: %v", err)
	}
}
