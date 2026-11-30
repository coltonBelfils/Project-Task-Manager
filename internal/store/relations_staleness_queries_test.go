package store

import (
	"context"
	"testing"

	"ptm/internal/model"
)

func TestCombinedCycleAndDeadlockDetection(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "LOW", Name: "Lowlight"}); err != nil {
		t.Fatal(err)
	}

	p1, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Parent 1"})
	c1, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", ParentRef: p1.Key, Title: "Child 1"})
	p2, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Parent 2"})
	c2, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", ParentRef: p2.Key, Title: "Child 2"})
	a, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Leaf A"})
	b, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Leaf B"})

	// 1. Self dependency.
	if _, _, err := s.AddDependency(ctx, "LOW", a.Key, a.Key, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitConflict {
		t.Fatalf("expected cycle error on self-dep, got %v", err)
	}

	// 2. Direct cycle A -> B -> A.
	if _, _, err := s.AddDependency(ctx, "LOW", b.Key, a.Key, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddDependency(ctx, "LOW", a.Key, b.Key, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitConflict {
		t.Fatalf("expected cycle error on direct A<->B cycle, got %v", err)
	}

	// 3. Child depending on ancestor (c1 depends_on p1 -> deadlock).
	if _, _, err := s.AddDependency(ctx, "LOW", c1.Key, p1.Key, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitConflict {
		t.Fatalf("expected cycle error for child depending on parent, got %v", err)
	}

	// 4. Ancestor depending on descendant (p1 depends_on c1 -> redundant/invalid).
	if _, _, err := s.AddDependency(ctx, "LOW", p1.Key, c1.Key, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected validation error for parent depending on child, got %v", err)
	}

	// 5. Combined parent + dependency deadlock: P1 depends_on P2, then C2 depends_on C1!
	if _, _, err := s.AddDependency(ctx, "LOW", p1.Key, p2.Key, model.OwnerAgent, ""); err != nil {
		t.Fatalf("P1 -> P2 failed: %v", err)
	}
	if _, _, err := s.AddDependency(ctx, "LOW", c2.Key, c1.Key, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitConflict {
		t.Fatalf("expected combined parent+dep deadlock for C2 -> C1, got %v", err)
	}

	// 6. MoveTask deadlock prevention: moving a task depending on p1 under p1, or moving c1 under a node that p1 waits on.
	if _, err := s.MoveTask(ctx, "LOW", b.Key, b.Key, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitConflict {
		t.Fatalf("expected cycle on MoveTask self-parent, got %v", err)
	}
	// Create leaf d depending on c2, then try moving c2 under d -> deadlock!
	d, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Leaf D", DependsOn: []string{c2.Key}})
	if _, err := s.MoveTask(ctx, "LOW", c2.Key, d.Key, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitConflict {
		t.Fatalf("expected cycle on MoveTask c2 under dependent d, got %v", err)
	}

	// Verify top-down dependency inheritance: c1 is blocked because parent p1 depends on p2!
	c1Detail, err := s.GetTask(ctx, "LOW", c1.Key)
	if err != nil {
		t.Fatal(err)
	}
	if c1Detail.EffectiveState != model.EffectiveBlockedByDeps || len(c1Detail.BlockingDeps) != 1 || !c1Detail.BlockingDeps[0].Inherited || c1Detail.BlockingDeps[0].ViaKey != p1.Key {
		t.Fatalf("expected c1 inherited blocker %s via %s, got state=%s blockers=%+v", p2.Key, p1.Key, c1Detail.EffectiveState, c1Detail.BlockingDeps)
	}
}

func TestRecursiveNeedsUpdateAndSelectiveClear(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "LOW", Name: "Lowlight"}); err != nil {
		t.Fatal(err)
	}

	root, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Stdlib net"})
	mid, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", ParentRef: root.Key, Title: "TCP"})
	leaf1, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", ParentRef: mid.Key, Title: "TcpStream"})
	leaf2, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", ParentRef: mid.Key, Title: "TcpListener"})
	doneLeaf, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", ParentRef: mid.Key, Title: "Already done"})
	if _, err := s.CompleteTask(ctx, "LOW", doneLeaf.Key, "done", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	downstream, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "HTTP client", DependsOn: []string{root.Key}})

	// Pre-flag leaf2 directly with its own reason.
	if _, err := s.FlagNeedsUpdate(ctx, "LOW", leaf2.Key, "Own API change", false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	// Flag root: should flag root, mid, leaf1, skip doneLeaf, preserve leaf2's direct flag, and report downstream.
	res, err := s.FlagNeedsUpdate(ctx, "LOW", root.Key, "Syscall signature changed", false, false, model.OwnerAgent, "")
	if err != nil {
		t.Fatalf("FlagNeedsUpdate: %v", err)
	}
	if len(res.FlaggedKeys) != 3 { // root, mid, leaf1
		t.Fatalf("expected 3 newly flagged keys, got %v", res.FlaggedKeys)
	}
	if len(res.AlreadyDirectKeys) != 1 || res.AlreadyDirectKeys[0] != leaf2.Key {
		t.Fatalf("expected %s in AlreadyDirectKeys, got %v", leaf2.Key, res.AlreadyDirectKeys)
	}
	if len(res.ImpactedDependents) != 1 || res.ImpactedDependents[0].Key != downstream.Key {
		t.Fatalf("expected impacted dependent %s, got %+v", downstream.Key, res.ImpactedDependents)
	}

	// Guardrail: cannot start stale leaf1 without ackStale.
	if _, err := s.StartTask(ctx, "LOW", leaf1.Key, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected guardrail on stale task start, got %v", err)
	}

	// Recursive clear on root clears root, mid, leaf1, but skips leaf2 (independent direct flag).
	clr, err := s.ClearNeedsUpdate(ctx, "LOW", root.Key, true, false, "Updated specs", model.OwnerAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(clr.ClearedKeys) != 3 {
		t.Fatalf("expected 3 cleared keys, got %v", clr.ClearedKeys)
	}
	if len(clr.SkippedDirect) != 1 || clr.SkippedDirect[0] != leaf2.Key {
		t.Fatalf("expected %s skipped, got %v", leaf2.Key, clr.SkippedDirect)
	}

	// Test cascadeDependents: flag root with cascadeDependents=true -> downstream gets flagged too!
	res2, err := s.FlagNeedsUpdate(ctx, "LOW", root.Key, "Major refactor", false, true, model.OwnerAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	dsDetail, _ := s.GetTask(ctx, "LOW", downstream.Key)
	if !dsDetail.NeedsUpdate {
		t.Fatalf("expected %s to be flagged by cascadeDependents, res=%+v", downstream.Key, res2)
	}
}

func TestQueriesNextContextSearchLint(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "LOW", Name: "Lowlight"}); err != nil {
		t.Fatal(err)
	}

	dec, _ := s.CreateTask(ctx, CreateTaskInput{
		ProjectKey: "LOW",
		Title:      "Choose concurrency model",
		Kind:       model.KindDecision,
		OwnerRole:  model.OwnerUser,
	})
	epic, _ := s.CreateTask(ctx, CreateTaskInput{
		ProjectKey: "LOW",
		Title:      "Runtime threads",
		DependsOn:  []string{dec.Key},
	})
	leaf, _ := s.CreateTask(ctx, CreateTaskInput{
		ProjectKey: "LOW",
		ParentRef:  epic.Key,
		Title:      "Implement Mutex",
		FileRefs:   []string{"std/sync/mutex.ll"},
	})
	otherAgent, _ := s.CreateTask(ctx, CreateTaskInput{
		ProjectKey: "LOW",
		Title:      "Fix lexer bug",
		Kind:       model.KindBug,
	})
	if _, _, _, err := s.AddReference(ctx, "LOW", leaf.Key, otherAgent.Key, model.RelRelated, "Shares atomic helpers", model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	// Next report should surface dec as BlockingUser (unblocks epic + leaf = 2) and otherAgent as ReadyAgent.
	next, err := s.GetNext(ctx, "LOW", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.BlockingUser) != 1 || next.BlockingUser[0].Key != dec.Key || next.BlockingUser[0].UnblocksCount != 2 {
		t.Fatalf("unexpected BlockingUser: %+v", next.BlockingUser)
	}
	if len(next.ReadyAgent) != 1 || next.ReadyAgent[0].Key != otherAgent.Key {
		t.Fatalf("unexpected ReadyAgent: %+v", next.ReadyAgent)
	}

	// User resolves decision -> leaf becomes ready and context includes the decision's resolution!
	comp, err := s.CompleteTask(ctx, "LOW", dec.Key, "Use 1:1 OS threads + scoped spawn", true, false, false, model.OwnerUser, "colton")
	if err != nil {
		t.Fatal(err)
	}
	if len(comp.NewlyUnblocked) != 1 || comp.NewlyUnblocked[0].Key != leaf.Key {
		t.Fatalf("expected %s newly unblocked, got %+v", leaf.Key, comp.NewlyUnblocked)
	}

	dossier, err := s.GetContext(ctx, "LOW", leaf.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(dossier.Ancestors) != 1 || dossier.Ancestors[0].Key != epic.Key {
		t.Fatalf("unexpected ancestors: %+v", dossier.Ancestors)
	}
	if len(dossier.InheritedDeps) != 1 || dossier.InheritedDeps[0].Resolution != "Use 1:1 OS threads + scoped spawn" {
		t.Fatalf("expected inherited decision resolution in context, got %+v", dossier.InheritedDeps)
	}
	if len(dossier.References) != 1 || dossier.References[0].ToKey != otherAgent.Key {
		t.Fatalf("expected reference in context, got %+v", dossier.References)
	}

	// Search handles exact keys and keywords cleanly.
	hits, err := s.Search(ctx, "LOW", false, "Mutex")
	if err != nil || len(hits) != 1 || hits[0].Key != leaf.Key {
		t.Fatalf("search 'Mutex' failed: err=%v hits=%+v", err, hits)
	}
	keyHits, err := s.Search(ctx, "LOW", false, dec.Key)
	if err != nil || len(keyHits) != 1 || keyHits[0].Key != dec.Key {
		t.Fatalf("search by key failed: err=%v hits=%+v", err, keyHits)
	}

	// Lint flags empty user decision description? dec is done, so let's add an open one.
	_, _ = s.CreateTask(ctx, CreateTaskInput{
		ProjectKey: "LOW",
		Title:      "Decide syntax",
		Kind:       model.KindDecision,
		OwnerRole:  model.OwnerUser,
	})
	issues, err := s.Lint(ctx, "LOW", false)
	if err != nil || len(issues) == 0 {
		t.Fatalf("expected lint issue for empty user decision, err=%v issues=%+v", err, issues)
	}
}

func TestDepValidationStalePromotionAndSearchFixes(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "LOW", Name: "Lowlight"}); err != nil {
		t.Fatal(err)
	}

	// PTM-16: reject cancelled prerequisites and unfinished deps on done tasks.
	canTask, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Cancelled prereq"})
	if _, _, err := s.CancelTask(ctx, "LOW", canTask.Key, "nope", false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	openTask, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Open task", FileRefs: []string{"web/js/app.js"}, Tags: []string{"100%_tag"}})
	if _, _, err := s.AddDependency(ctx, "LOW", openTask.Key, canTask.Key, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected validation error adding cancelled dep, got %v", err)
	}
	if _, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Bad", DependsOn: []string{canTask.Key}}); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected validation error creating task with cancelled dep, got %v", err)
	}

	doneTask, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Already done"})
	if _, err := s.CompleteTask(ctx, "LOW", doneTask.Key, "done", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddDependency(ctx, "LOW", doneTask.Key, openTask.Key, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected validation error adding unfinished dep to done task, got %v", err)
	}

	// PTM-17: Search finds file_refs even when FTS matches another task, and escapes LIKE wildcards.
	_, _ = s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "web app router"})
	hits, err := s.Search(ctx, "LOW", false, "web/js/app.js")
	if err != nil || len(hits) == 0 || hits[0].Key != openTask.Key {
		// Ensure openTask is included even when FTS returns "web app router"
		found := false
		for _, h := range hits {
			if h.Key == openTask.Key {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected Search to find file_refs match %s alongside FTS hits, got %+v (err=%v)", openTask.Key, hits, err)
		}
	}
	pctHits, err := s.Search(ctx, "LOW", false, "100%_tag")
	if err != nil || len(pctHits) != 1 || pctHits[0].Key != openTask.Key {
		t.Fatalf("expected Search to match escaped tag 100%%_tag, got %+v (err=%v)", pctHits, err)
	}
	justPct, err := s.Search(ctx, "LOW", false, "%")
	if err != nil || len(justPct) != 1 || justPct[0].Key != openTask.Key {
		t.Fatalf("expected Search('%%') to match literal %% only, got %d hits (err=%v)", len(justPct), err)
	}

	// PTM-14: deleting stale origin promotes surviving propagated task.
	origParent, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", Title: "Origin"})
	propChild, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "LOW", ParentRef: origParent.Key, Title: "Propagated"})
	if _, err := s.FlagNeedsUpdate(ctx, "LOW", origParent.Key, "spec shifted", false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	// Move propChild out to top-level while still pointing to origParent, then delete origParent.
	if _, err := s.MoveTask(ctx, "LOW", propChild.Key, "none", model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DeleteTask(ctx, "LOW", origParent.Key, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	after, err := s.GetTask(ctx, "LOW", propChild.Key)
	if err != nil {
		t.Fatal(err)
	}
	if !after.NeedsUpdate || after.NeedsUpdateSource != model.StaleDirect || after.NeedsUpdateOriginKey != propChild.Key {
		t.Fatalf("expected promoted direct staleness on %s, got src=%q orig=%q", propChild.Key, after.NeedsUpdateSource, after.NeedsUpdateOriginKey)
	}
}
