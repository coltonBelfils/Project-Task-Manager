package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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
	return NewLocal(conn)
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
	if _, err := s.CompleteTask(ctx, "LOW", c2.Key, "yes", false, false, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected ExitGuardrail for user task complete, got %v", err)
	}

	// Complete c1, then complete c2 by user -> parent auto-completes!
	if _, err := s.CompleteTask(ctx, "LOW", c1.Key, "implemented", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	compRes, err := s.CompleteTask(ctx, "LOW", c2.Key, "chosen option A", true, false, false, model.OwnerAgent, "")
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

func TestTrivialAndEasyStoreFixes(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "PTM", Name: "Project Todo Manager", ActorRole: model.OwnerAgent, ActorName: "bot"}); err != nil {
		t.Fatal(err)
	}

	// PTM-22: UpdateProject rejects empty slug and records actor.
	emptySlug := "   "
	if _, err := s.UpdateProject(ctx, "PTM", UpdateProjectInput{Slug: &emptySlug, ActorRole: model.OwnerAgent, ActorName: "bot"}); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected validation error for empty slug, got %v", err)
	}
	newDesc := "Updated"
	if _, err := s.UpdateProject(ctx, "PTM", UpdateProjectInput{Description: &newDesc, ActorRole: model.OwnerAgent, ActorName: "bot"}); err != nil {
		t.Fatal(err)
	}

	// PTM-19: ActivityEvent.Payload serializes as JSON object, not double-encoded string.
	acts, err := s.ListActivity(ctx, "PTM", false, 10)
	if err != nil || len(acts) == 0 {
		t.Fatalf("ListActivity failed: err=%v acts=%+v", err, acts)
	}
	if acts[0].ActorRole != string(model.OwnerAgent) || acts[0].ActorName != "bot" {
		t.Fatalf("expected actor agent/bot in project_updated activity, got %s/%s", acts[0].ActorRole, acts[0].ActorName)
	}
	rawAct, err := json.Marshal(acts[0])
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawAct, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, ok := decoded["payload"].(map[string]any); !ok {
		t.Fatalf("expected activity payload to be JSON object, got %T (%s)", decoded["payload"], string(rawAct))
	}

	// PTM-11: for:user guardrails on UpdateTask, CancelTask, DeleteTask (direct & cascade).
	parent, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "Parent", Difficulty: model.DifficultyHard})
	uTask, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", ParentRef: parent.Key, Title: "User decision", OwnerRole: model.OwnerUser})
	agentRole := model.OwnerAgent
	if _, err := s.UpdateTask(ctx, "PTM", uTask.Key, UpdateTaskInput{OwnerRole: &agentRole, ActorRole: model.OwnerAgent}); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected guardrail on UpdateTask --for agent on user task, got %v", err)
	}
	if _, _, err := s.CancelTask(ctx, "PTM", uTask.Key, "nope", false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected guardrail on CancelTask user task, got %v", err)
	}
	if _, _, err := s.CancelTask(ctx, "PTM", parent.Key, "nope", false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected guardrail on CancelTask parent with user child, got %v", err)
	}
	if _, err := s.DeleteTask(ctx, "PTM", uTask.Key, false, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected guardrail on DeleteTask user task, got %v", err)
	}
	if _, err := s.DeleteTask(ctx, "PTM", parent.Key, true, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected guardrail on DeleteTask cascade with user child, got %v", err)
	}

	// PTM-14: DeleteTask ignores cancelled children and promotes orphaned stale origins.
	canParent, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "CanParent"})
	canChild, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", ParentRef: canParent.Key, Title: "CanChild"})
	if _, _, err := s.CancelTask(ctx, "PTM", canChild.Key, "obsolete", false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	delRes, err := s.DeleteTask(ctx, "PTM", canParent.Key, false, false, model.OwnerAgent, "")
	if err != nil || delRes.Deleted != canParent.Key {
		t.Fatalf("expected DeleteTask to succeed with only cancelled child, got key=%q err=%v", delRes.Deleted, err)
	}

	// PTM-15: SplitTask appends sort_order and inherits difficulty.
	splitParent, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "SplitMe", Difficulty: model.DifficultyHard})
	_, _ = s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", ParentRef: splitParent.Key, Title: "Existing"})
	kids, err := s.SplitTask(ctx, "PTM", splitParent.Key, []string{"Sub A", "Sub B"}, false, nil, model.OwnerAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	if kids[0].SortOrder <= 1 || kids[0].Difficulty != model.DifficultyHard {
		t.Fatalf("expected SplitTask sort_order>1 and difficulty=hard, got sort=%v diff=%q", kids[0].SortOrder, kids[0].Difficulty)
	}
}

func TestCompleteTaskGuardrailsAndCompleteChildren(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "PTM", Name: "PTM"}); err != nil {
		t.Fatal(err)
	}

	// 1. Cancelled & already done tasks reject CompleteTask with ExitValidation.
	tCan, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "Cancelled"})
	if _, _, err := s.CancelTask(ctx, "PTM", tCan.Key, "drop", false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "PTM", tCan.Key, "done", false, false, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected ExitValidation completing cancelled task, got %v", err)
	}

	tDone, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "AlreadyDone"})
	if _, err := s.CompleteTask(ctx, "PTM", tDone.Key, "first", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "PTM", tDone.Key, "second", false, false, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected ExitValidation completing already done task, got %v", err)
	}

	// 2. Externally blocked self and ancestor block CompleteTask.
	blkParent, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "BlockedParent"})
	blkChild, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", ParentRef: blkParent.Key, Title: "ChildOfBlocked"})
	if _, err := s.BlockTask(ctx, "PTM", blkParent.Key, "waiting on vendor", model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "PTM", blkParent.Key, "done", false, true, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected ExitGuardrail completing blocked parent, got %v", err)
	}
	if _, err := s.CompleteTask(ctx, "PTM", blkChild.Key, "done", false, false, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected ExitGuardrail completing child of blocked parent, got %v", err)
	}

	// 3. Stale task requires ackStale=true.
	staleTask, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "StaleLeaf"})
	if _, err := s.FlagNeedsUpdate(ctx, "PTM", staleTask.Key, "spec changed", false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "PTM", staleTask.Key, "done", false, false, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected ExitGuardrail completing stale task without ackStale, got %v", err)
	}
	if _, err := s.CompleteTask(ctx, "PTM", staleTask.Key, "done", false, false, true, model.OwnerAgent, ""); err != nil {
		t.Fatalf("expected CompleteTask with ackStale=true to succeed, got %v", err)
	}

	// 4. completeChildren enforces descendant guardrails (for:user, blocked, stale, external deps)
	//    while allowing internal subtree deps and reporting NewlyUnblocked from descendants!
	root, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "SubtreeRoot"})
	subA, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", ParentRef: root.Key, Title: "SubA"})
	subB, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", ParentRef: root.Key, Title: "SubB", DependsOn: []string{subA.Key}})
	downstream, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "Downstream", DependsOn: []string{subB.Key}})

	// Add an external blocker on subA -> completeChildren must refuse!
	extPrereq, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "ExtPrereq"})
	if _, _, err := s.AddDependency(ctx, "PTM", subA.Key, extPrereq.Key, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "PTM", root.Key, "done", false, true, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected ExitGuardrail when child has external unfinished dep, got %v", err)
	}
	if _, err := s.CompleteTask(ctx, "PTM", extPrereq.Key, "done", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}

	// Add a for:user child under root -> agent completeChildren must refuse!
	userChild, _ := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", ParentRef: root.Key, Title: "UserChild", OwnerRole: model.OwnerUser})
	if _, err := s.CompleteTask(ctx, "PTM", root.Key, "done", false, true, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected ExitGuardrail when child is for:user, got %v", err)
	}
	// Resolve userChild, then flag root stale -> completeChildren refuses without ackStale.
	if _, err := s.CompleteTask(ctx, "PTM", userChild.Key, "ok", true, false, false, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FlagNeedsUpdate(ctx, "PTM", root.Key, "refresh", false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "PTM", root.Key, "done", false, true, false, model.OwnerAgent, ""); model.ExitCodeFor(err) != model.ExitGuardrail {
		t.Fatalf("expected ExitGuardrail when subtree is stale without ackStale, got %v", err)
	}

	// With ackStale=true and only internal subA -> subB dep remaining, completeChildren succeeds and unblocks downstream!
	res, err := s.CompleteTask(ctx, "PTM", root.Key, "all done", false, true, true, model.OwnerAgent, "")
	if err != nil {
		t.Fatalf("expected CompleteTask completeChildren with ackStale=true to succeed, got %v", err)
	}
	foundDownstream := false
	for _, u := range res.NewlyUnblocked {
		if u.Key == downstream.Key {
			foundDownstream = true
		}
	}
	if !foundDownstream {
		t.Fatalf("expected NewlyUnblocked to include %s (unblocked by completed descendant %s), got %+v", downstream.Key, subB.Key, res.NewlyUnblocked)
	}
}

func TestVerifyCmdsAndFileScopePolicyRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "VRF", Name: "Verify"}); err != nil {
		t.Fatal(err)
	}

	// 1. CreateTask preserves command order, trims/dedups empty entries, normalizes policy.
	created, err := s.CreateTask(ctx, CreateTaskInput{
		ProjectKey:      "VRF",
		Title:           "Run checks",
		FileRefs:        []string{"internal/store/tasks.go"},
		VerifyCmds:      []string{"  go vet ./... ", "", "go test ./internal/store", "go vet ./..."},
		FileScopePolicy: "  STRICT ",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	wantCmds := []string{"go vet ./...", "go test ./internal/store"}
	if !slices.Equal(created.VerifyCmds, wantCmds) || created.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("CreateTask got cmds=%v policy=%q, want %v %q", created.VerifyCmds, created.FileScopePolicy, wantCmds, model.FileScopeStrict)
	}

	// Invalid policy on CreateTask fails with ExitValidation.
	if _, err := s.CreateTask(ctx, CreateTaskInput{
		ProjectKey:      "VRF",
		Title:           "Bad policy",
		FileScopePolicy: "always",
	}); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected ExitValidation on CreateTask, got %v", err)
	}

	// GetTask & GetContext round-trip.
	detail, err := s.GetTask(ctx, "VRF", created.Key)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(detail.VerifyCmds, wantCmds) || detail.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("GetTask got cmds=%v policy=%q", detail.VerifyCmds, detail.FileScopePolicy)
	}
	dossier, err := s.GetContext(ctx, "VRF", created.Key)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dossier.Task.VerifyCmds, wantCmds) || dossier.Task.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("GetContext got cmds=%v policy=%q", dossier.Task.VerifyCmds, dossier.Task.FileScopePolicy)
	}

	// 2. UpdateTask replaces, rejects invalid policy, and clears via empty slice / "none".
	warn := model.FileScopeWarn
	updated, err := s.UpdateTask(ctx, "VRF", created.Key, UpdateTaskInput{
		VerifyCmds:      &[]string{"make vet", "make test"},
		FileScopePolicy: &warn,
	})
	if err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	if !slices.Equal(updated.VerifyCmds, []string{"make vet", "make test"}) || updated.FileScopePolicy != model.FileScopeWarn {
		t.Fatalf("UpdateTask got cmds=%v policy=%q", updated.VerifyCmds, updated.FileScopePolicy)
	}

	bad := model.FileScopePolicy("bogus")
	if _, err := s.UpdateTask(ctx, "VRF", created.Key, UpdateTaskInput{FileScopePolicy: &bad}); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected ExitValidation on UpdateTask, got %v", err)
	}

	none := model.FileScopePolicy("none")
	cleared, err := s.UpdateTask(ctx, "VRF", created.Key, UpdateTaskInput{
		VerifyCmds:      &[]string{},
		FileScopePolicy: &none,
	})
	if err != nil {
		t.Fatalf("UpdateTask clear: %v", err)
	}
	if len(cleared.VerifyCmds) != 0 || cleared.FileScopePolicy != model.FileScopeUnset {
		t.Fatalf("UpdateTask clear got cmds=%v policy=%q", cleared.VerifyCmds, cleared.FileScopePolicy)
	}

	// 3. BatchCreateTasks round-trips verify_cmds and file_scope_policy.
	batchRes, err := s.BatchCreateTasks(ctx, BatchCreateTasksInput{
		ProjectKey: "VRF",
		Tasks: []BatchTaskItem{
			{
				TmpID:           "a",
				Title:           "Batch A",
				VerifyCmds:      []string{"go test ./internal/db"},
				FileScopePolicy: model.FileScopeOff,
			},
			{
				Title:     "Batch B",
				DependsOn: []string{"@a"},
			},
		},
	})
	if err != nil {
		t.Fatalf("BatchCreateTasks: %v", err)
	}
	if !slices.Equal(batchRes.Tasks[0].VerifyCmds, []string{"go test ./internal/db"}) || batchRes.Tasks[0].FileScopePolicy != model.FileScopeOff {
		t.Fatalf("Batch[0] got cmds=%v policy=%q", batchRes.Tasks[0].VerifyCmds, batchRes.Tasks[0].FileScopePolicy)
	}
	if len(batchRes.Tasks[1].VerifyCmds) != 0 || batchRes.Tasks[1].FileScopePolicy != model.FileScopeUnset {
		t.Fatalf("Batch[1] got cmds=%v policy=%q", batchRes.Tasks[1].VerifyCmds, batchRes.Tasks[1].FileScopePolicy)
	}

	// 4. SplitTaskRich (including JSON unmarshaling with DisallowUnknownFields) does not inherit verify fields.
	parent, err := s.CreateTask(ctx, CreateTaskInput{
		ProjectKey:      "VRF",
		Title:           "Parent",
		VerifyCmds:      []string{"make test"},
		FileScopePolicy: model.FileScopeStrict,
	})
	if err != nil {
		t.Fatal(err)
	}
	var splitItems []SplitSubtaskInput
	rawJSON := `[
		{"title":"Sub 1","verify_cmds":["go vet ./internal/store","go test ./internal/store"],"file_scope_policy":"warn"},
		{"title":"Sub 2"}
	]`
	if err := json.Unmarshal([]byte(rawJSON), &splitItems); err != nil {
		t.Fatalf("unmarshal SplitSubtaskInput: %v", err)
	}
	children, err := s.SplitTaskRich(ctx, "VRF", parent.Key, splitItems, false, nil, model.OwnerAgent, "")
	if err != nil {
		t.Fatalf("SplitTaskRich: %v", err)
	}
	if !slices.Equal(children[0].VerifyCmds, []string{"go vet ./internal/store", "go test ./internal/store"}) || children[0].FileScopePolicy != model.FileScopeWarn {
		t.Fatalf("split child[0] got cmds=%v policy=%q", children[0].VerifyCmds, children[0].FileScopePolicy)
	}
	if len(children[1].VerifyCmds) != 0 || children[1].FileScopePolicy != model.FileScopeUnset {
		t.Fatalf("split child[1] should not inherit verify fields, got cmds=%v policy=%q", children[1].VerifyCmds, children[1].FileScopePolicy)
	}
}
