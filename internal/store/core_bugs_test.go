package store

import (
	"testing"

	"ptm/internal/model"
)

// Acceptance tests for the core graph and for:user guardrail bugs
// PTM-7, 8, 9, 10, 12, 13, 58, 77 and 85.

func strp(s string) *string { return &s }

// PTM-58: an agent cannot rewrite or wipe a resolution the user recorded.
func TestAgentCannotRewriteUserResolution(t *testing.T) {
	s, ctx := setupProject(t)
	d := add(t, s, ctx, CreateTaskInput{Title: "Pick DB", Kind: model.KindDecision, OwnerRole: user, Description: "1) a 2) b"})
	if _, err := s.CompleteTask(ctx, "", d.Key, "Use a", true, false, false, user, ""); err != nil {
		t.Fatal(err)
	}
	_, err := s.UpdateTask(ctx, "", d.Key, UpdateTaskInput{Resolution: strp("Use b"), ActorRole: agent})
	if appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("agent resolution edit: want guardrail, got %v", err)
	}
	if _, err := s.ReopenTask(ctx, "", d.Key, agent, ""); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("agent reopen: want guardrail, got %v", err)
	}
	if got := status(t, s, ctx, d.Key); got.Resolution != "Use a" || got.Status != model.StatusDone {
		t.Fatalf("user resolution changed: %+v", got.Task)
	}
	// Agents may still edit descriptive fields, and the user may do anything.
	if _, err := s.UpdateTask(ctx, "", d.Key, UpdateTaskInput{Description: strp("1) a 2) b 3) c"), ActorRole: agent}); err != nil {
		t.Fatalf("agent description edit: %v", err)
	}
	if _, err := s.UpdateTask(ctx, "", d.Key, UpdateTaskInput{Resolution: strp("Use b"), ActorRole: user}); err != nil {
		t.Fatalf("user resolution edit: %v", err)
	}
	if _, err := s.ReopenTask(ctx, "", d.Key, user, ""); err != nil {
		t.Fatalf("user reopen: %v", err)
	}
}

// PTM-77: an agent cannot bypass an open user decision by deleting the edge.
func TestAgentCannotRemoveDepOnOpenUserTask(t *testing.T) {
	s, ctx := setupProject(t)
	d := add(t, s, ctx, CreateTaskInput{Title: "Decide", Kind: model.KindDecision, OwnerRole: user})
	a := add(t, s, ctx, CreateTaskInput{Title: "Agent prereq"})
	w := add(t, s, ctx, CreateTaskInput{Title: "Work", DependsOn: []string{d.Key, a.Key}})

	if _, _, err := s.RemoveDependency(ctx, "", w.Key, d.Key, agent, ""); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("agent removing open user dep: want guardrail, got %v", err)
	}
	if _, _, err := s.RemoveDependency(ctx, "", w.Key, a.Key, agent, ""); err != nil {
		t.Fatalf("agent removing agent dep: %v", err)
	}
	if _, err := s.CompleteTask(ctx, "", d.Key, "ok", true, false, false, user, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RemoveDependency(ctx, "", w.Key, d.Key, agent, ""); err != nil {
		t.Fatalf("agent removing done user dep: %v", err)
	}

	d2 := add(t, s, ctx, CreateTaskInput{Title: "Decide 2", Kind: model.KindDecision, OwnerRole: user})
	w2 := add(t, s, ctx, CreateTaskInput{Title: "Work 2", DependsOn: []string{d2.Key}})
	if _, _, err := s.RemoveDependency(ctx, "", w2.Key, d2.Key, user, ""); err != nil {
		t.Fatalf("user removing open user dep: %v", err)
	}
}

// PTM-85: agents cannot block or unblock user-owned tasks.
func TestAgentCannotBlockOrUnblockUserTask(t *testing.T) {
	s, ctx := setupProject(t)
	d := add(t, s, ctx, CreateTaskInput{Title: "Buy domain", OwnerRole: user})
	if _, err := s.BlockTask(ctx, "", d.Key, "later", agent, ""); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("agent block: want guardrail, got %v", err)
	}
	if _, err := s.BlockTask(ctx, "", d.Key, "later", user, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UnblockTask(ctx, "", d.Key, agent, ""); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("agent unblock: want guardrail, got %v", err)
	}
	if _, err := s.UnblockTask(ctx, "", d.Key, user, ""); err != nil {
		t.Fatal(err)
	}
}

// PTM-7: a composite parent with an unfinished dependency must not auto-complete.
func TestDepBlockedParentNotAutoCompleted(t *testing.T) {
	s, ctx := setupProject(t)
	pre := add(t, s, ctx, CreateTaskInput{Title: "Prereq"})
	p := add(t, s, ctx, CreateTaskInput{Title: "P", DependsOn: []string{pre.Key}})
	c := add(t, s, ctx, CreateTaskInput{Title: "C", ParentRef: p.Key})
	// The child inherits the parent's blocker, so it cannot be completed directly;
	// cancel-free path: complete it as the parent's child via complete_children on the parent.
	if _, err := s.CompleteTask(ctx, "", c.Key, "", false, false, false, agent, ""); appCode(err) != model.ErrCodeGuardrailBlocked {
		t.Fatalf("child of dep-blocked parent should be blocked: %v", err)
	}
	if got := status(t, s, ctx, p.Key).Status; got == model.StatusDone {
		t.Fatal("dep-blocked parent auto-completed")
	}
}

// PTM-8: reopening must not resurrect a cycle built while a task was cancelled.
func TestReopenRejectsCycleFormedWhileCancelled(t *testing.T) {
	s, ctx := setupProject(t)
	a := add(t, s, ctx, CreateTaskInput{Title: "A"})
	b := add(t, s, ctx, CreateTaskInput{Title: "B", DependsOn: []string{a.Key}})
	if _, _, err := s.CancelTask(ctx, "", a.Key, "", false, agent, ""); err != nil {
		t.Fatal(err)
	}
	// While A is cancelled, A -> B may be refused or accepted; either way reopen must not leave a cycle.
	_, _, addErr := s.AddDependency(ctx, "", a.Key, b.Key, agent, "")
	_, reopenErr := s.ReopenTask(ctx, "", a.Key, agent, "")
	if addErr == nil && reopenErr == nil {
		t.Fatal("reopen activated a dependency cycle A <-> B")
	}
}

// PTM-9: tasks created, moved or split under a stale parent inherit the flag.
func TestChildrenUnderStaleParentInheritFlag(t *testing.T) {
	s, ctx := setupProject(t)
	p := add(t, s, ctx, CreateTaskInput{Title: "P"})
	add(t, s, ctx, CreateTaskInput{Title: "Existing", ParentRef: p.Key})
	if _, err := s.FlagNeedsUpdate(ctx, "", p.Key, "api changed", false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	created := add(t, s, ctx, CreateTaskInput{Title: "New child", ParentRef: p.Key})
	if got := status(t, s, ctx, created.Key); !got.NeedsUpdate || got.NeedsUpdateOriginKey != p.Key {
		t.Fatalf("created child not flagged from %s: %+v", p.Key, got.Task)
	}

	loose := add(t, s, ctx, CreateTaskInput{Title: "Loose"})
	if _, err := s.MoveTask(ctx, "", loose.Key, p.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, loose.Key); !got.NeedsUpdate {
		t.Fatalf("moved child not flagged: %+v", got.Task)
	}

	// Moving a propagated task out of the stale subtree clears the inherited flag.
	if _, err := s.MoveTask(ctx, "", loose.Key, "", agent, ""); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, loose.Key); got.NeedsUpdate {
		t.Fatalf("task moved out of stale subtree still flagged: %+v", got.Task)
	}

	leaf := add(t, s, ctx, CreateTaskInput{Title: "Leaf", ParentRef: p.Key})
	subs, err := s.SplitTask(ctx, "", leaf.Key, []string{"S1", "S2"}, false, nil, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range subs {
		if got := status(t, s, ctx, st.Key); !got.NeedsUpdate {
			t.Fatalf("split child %s not flagged", st.Key)
		}
	}
}

// PTM-12: flagging skips cancelled tasks, keeps direct flags on cascade, and reports no duplicates.
func TestFlagSkipsCancelledAndKeepsDirectOnCascade(t *testing.T) {
	s, ctx := setupProject(t)
	p := add(t, s, ctx, CreateTaskInput{Title: "P"})
	add(t, s, ctx, CreateTaskInput{Title: "Open", ParentRef: p.Key})
	cx := add(t, s, ctx, CreateTaskInput{Title: "Cancelled", ParentRef: p.Key})
	if _, _, err := s.CancelTask(ctx, "", cx.Key, "", false, agent, ""); err != nil {
		t.Fatal(err)
	}
	dep := add(t, s, ctx, CreateTaskInput{Title: "Dependent", DependsOn: []string{p.Key}})
	if _, err := s.FlagNeedsUpdate(ctx, "", dep.Key, "own reason", false, false, agent, ""); err != nil {
		t.Fatal(err)
	}

	res, err := s.FlagNeedsUpdate(ctx, "", p.Key, "root reason", true, true, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, cx.Key); got.NeedsUpdate {
		t.Fatal("cancelled child was flagged")
	}
	seen := map[string]bool{}
	for _, k := range res.FlaggedKeys {
		if seen[k] {
			t.Fatalf("duplicate flagged key %s in %v", k, res.FlaggedKeys)
		}
		seen[k] = true
	}
	if got := status(t, s, ctx, dep.Key); got.NeedsUpdateSource != model.StaleDirect || got.NeedsUpdateReason != "own reason" {
		t.Fatalf("cascade overwrote dependent's direct flag: %+v", got.Task)
	}
}

// PTM-13: recursive clear on an intermediate propagated node clears its subtree.
func TestRecursiveClearFromIntermediateNode(t *testing.T) {
	s, ctx := setupProject(t)
	root := add(t, s, ctx, CreateTaskInput{Title: "Root"})
	mid := add(t, s, ctx, CreateTaskInput{Title: "Mid", ParentRef: root.Key})
	leaf := add(t, s, ctx, CreateTaskInput{Title: "Leaf", ParentRef: mid.Key})
	if _, err := s.FlagNeedsUpdate(ctx, "", root.Key, "r", false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	res, err := s.ClearNeedsUpdate(ctx, "", mid.Key, true, false, "", agent, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, leaf.Key); got.NeedsUpdate {
		t.Fatalf("leaf still flagged after recursive clear of %s: cleared=%v skipped=%v", mid.Key, res.ClearedKeys, res.SkippedDirect)
	}
	if len(res.SkippedDirect) != 0 {
		t.Fatalf("propagated children reported as skipped direct: %v", res.SkippedDirect)
	}
}

// PTM-10: a user decision under an epic that others depend on counts those dependents.
func TestUserSubtaskBlockingEpicDependents(t *testing.T) {
	s, ctx := setupProject(t)
	epic := add(t, s, ctx, CreateTaskInput{Title: "Epic", Kind: model.KindEpic})
	d := add(t, s, ctx, CreateTaskInput{Title: "Decide", Kind: model.KindDecision, OwnerRole: user, ParentRef: epic.Key})
	add(t, s, ctx, CreateTaskInput{Title: "After epic", DependsOn: []string{epic.Key}})

	rep, err := s.GetNext(ctx, "RV", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range rep.BlockingUser {
		if it.Key == d.Key {
			found = true
			if it.UnblocksCount < 1 || len(it.WaitingTasks) == 0 {
				t.Fatalf("decision should report waiting work: unblocks=%d waiting=%v", it.UnblocksCount, it.WaitingTasks)
			}
		}
	}
	if !found {
		t.Fatalf("%s missing from blocking_user: %+v", d.Key, rep.BlockingUser)
	}
}
