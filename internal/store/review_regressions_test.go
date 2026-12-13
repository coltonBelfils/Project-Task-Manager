package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
)

// Regression tests for the 2026-11-28 code review findings.

const (
	agent = model.OwnerAgent
	user  = model.OwnerUser
)

func appCode(err error) string {
	var ae *model.AppError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

func setupProject(t *testing.T) (*Store, context.Context) {
	t.Helper()
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "RV", Name: "Review"}); err != nil {
		t.Fatal(err)
	}
	return s, ctx
}

func add(t *testing.T, s *Store, ctx context.Context, in CreateTaskInput) model.Task {
	t.Helper()
	if in.ProjectKey == "" {
		in.ProjectKey = "RV"
	}
	tk, err := s.CreateTask(ctx, in)
	if err != nil {
		t.Fatalf("CreateTask %q: %v", in.Title, err)
	}
	return tk
}

func status(t *testing.T, s *Store, ctx context.Context, key string) model.TaskDetail {
	t.Helper()
	d, err := s.GetTask(ctx, "", key)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDoneRejectsCancelledAndDoneTasks(t *testing.T) {
	s, ctx := setupProject(t)
	a := add(t, s, ctx, CreateTaskInput{Title: "A"})
	if _, _, err := s.CancelTask(ctx, "", a.Key, "nope", false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "", a.Key, "x", false, false, false, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("done on cancelled task: want validation error, got %v", err)
	}
	if got := status(t, s, ctx, a.Key).Status; got != model.StatusCancelled {
		t.Fatalf("status changed to %s", got)
	}

	b := add(t, s, ctx, CreateTaskInput{Title: "B"})
	if _, err := s.CompleteTask(ctx, "", b.Key, "first", false, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "", b.Key, "second", false, false, false, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("second done: want validation error, got %v", err)
	}
	if got := status(t, s, ctx, b.Key).Resolution; got != "first" {
		t.Fatalf("resolution overwritten: %q", got)
	}
}

func TestCancelRejectsTerminalTasks(t *testing.T) {
	s, ctx := setupProject(t)
	a := add(t, s, ctx, CreateTaskInput{Title: "A"})
	if _, err := s.CompleteTask(ctx, "", a.Key, "", false, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CancelTask(ctx, "", a.Key, "", false, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("cancel done task: want validation error, got %v", err)
	}
}

func TestReopenCancelledCannotCreateCycle(t *testing.T) {
	s, ctx := setupProject(t)
	x := add(t, s, ctx, CreateTaskInput{Title: "X"})
	y := add(t, s, ctx, CreateTaskInput{Title: "Y"})
	if _, _, err := s.AddDependency(ctx, "", y.Key, x.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CancelTask(ctx, "", x.Key, "", false, agent, ""); err != nil {
		t.Fatal(err)
	}
	// A cancelled task can no longer gain dependencies (PTM-92); simulate an edge left by an older version.
	if _, _, err := s.AddDependency(ctx, "", x.Key, y.Key, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("dependency onto cancelled task: want VALIDATION_ERROR, got %v", err)
	}
	if _, err := s.DB().Exec(`INSERT INTO task_dependencies(task_id, depends_on_id, created_at) VALUES (?, ?, 'x')`, x.ID, y.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReopenTask(ctx, "", x.Key, agent, ""); appCode(err) != model.ErrCodeCycle {
		t.Fatalf("reopen into cycle: want cycle error, got %v", err)
	}
	if got := status(t, s, ctx, x.Key).Status; got != model.StatusCancelled {
		t.Fatalf("reopen should have rolled back, status=%s", got)
	}
}

func TestExistingCycleDoesNotBlockUnrelatedDependencies(t *testing.T) {
	s, ctx := setupProject(t)
	x := add(t, s, ctx, CreateTaskInput{Title: "X"})
	y := add(t, s, ctx, CreateTaskInput{Title: "Y"})
	// Simulate a cycle left behind by an older version.
	for _, pair := range [][2]int64{{x.ID, y.ID}, {y.ID, x.ID}} {
		if _, err := s.DB().Exec(`INSERT INTO task_dependencies(task_id, depends_on_id, created_at) VALUES (?, ?, 'x')`, pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "OT", Name: "Other"}); err != nil {
		t.Fatal(err)
	}
	a := add(t, s, ctx, CreateTaskInput{ProjectKey: "OT", Title: "a"})
	if _, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "OT", Title: "b", DependsOn: []string{a.Key}}); err != nil {
		t.Fatalf("unrelated dependency blocked by existing cycle: %v", err)
	}
	issues, err := s.Lint(ctx, "RV", false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, is := range issues {
		if is.Code == "DEPENDENCY_CYCLE" {
			found = true
		}
	}
	if !found {
		t.Fatalf("lint should report the existing cycle, got %+v", issues)
	}
	// PTM-66: the cycle lives in RV, so linting OT (or a project dependent on it) must not report it.
	otIssues, err := s.Lint(ctx, "OT", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, is := range otIssues {
		if is.Code == "DEPENDENCY_CYCLE" {
			t.Fatalf("lint -p OT reported RV's cycle: %+v", is)
		}
	}
}

func TestResolveOnBehalfOfUserIsAudited(t *testing.T) {
	s, ctx := setupProject(t)
	d := add(t, s, ctx, CreateTaskInput{Title: "Decide", OwnerRole: user, Kind: model.KindDecision})
	if _, err := s.CompleteTask(ctx, "", d.Key, "x", false, false, false, agent, "bot"); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("agent done on user task: want guardrail, got %v", err)
	}
	if _, err := s.CompleteTask(ctx, "", d.Key, "user said yes", true, false, false, agent, "bot"); err != nil {
		t.Fatal(err)
	}
	evs, err := s.ListActivity(ctx, "RV", false, 5)
	if err != nil {
		t.Fatal(err)
	}
	raw, ok := evs[0].Payload.(json.RawMessage)
	if !ok {
		t.Fatalf("payload should be raw JSON, got %T", evs[0].Payload)
	}
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if evs[0].ActorRole != "user" || p["recorded_by"] != "agent" {
		t.Fatalf("want actor user recorded_by agent, got actor=%s payload=%v", evs[0].ActorRole, p)
	}
}

func TestCompleteChildrenGuardrails(t *testing.T) {
	s, ctx := setupProject(t)
	p := add(t, s, ctx, CreateTaskInput{Title: "Parent"})
	add(t, s, ctx, CreateTaskInput{Title: "Child", ParentRef: p.Key})
	q := add(t, s, ctx, CreateTaskInput{Title: "UserQ", ParentRef: p.Key, OwnerRole: user})
	if _, err := s.CompleteTask(ctx, "", p.Key, "", false, true, false, agent, ""); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("agent complete-children over user task: want guardrail, got %v", err)
	}
	if got := status(t, s, ctx, q.Key).Status; got != model.StatusTodo {
		t.Fatalf("user task touched: %s", got)
	}

	// A descendant blocked by an outside dependency cannot be swept to done.
	ext := add(t, s, ctx, CreateTaskInput{Title: "External"})
	p2 := add(t, s, ctx, CreateTaskInput{Title: "Parent2"})
	add(t, s, ctx, CreateTaskInput{Title: "Waits", ParentRef: p2.Key, DependsOn: []string{ext.Key}})
	if _, err := s.CompleteTask(ctx, "", p2.Key, "", false, true, false, agent, ""); appCode(err) != model.ErrCodeGuardrailBlocked {
		t.Fatalf("complete-children over blocked subtask: want guardrail, got %v", err)
	}

	// The user may complete the whole subtree, and dependents of descendants are reported.
	dep := add(t, s, ctx, CreateTaskInput{Title: "AfterChild", DependsOn: []string{q.Key}})
	res, err := s.CompleteTask(ctx, "", p.Key, "", true, true, false, user, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, u := range res.NewlyUnblocked {
		if u.Key == dep.Key {
			found = true
		}
	}
	if !found {
		t.Fatalf("newly_unblocked should include %s, got %+v", dep.Key, res.NewlyUnblocked)
	}
}

func TestAgentCannotCancelDeleteOrReassignUserTasks(t *testing.T) {
	s, ctx := setupProject(t)
	d := add(t, s, ctx, CreateTaskInput{Title: "Decide", OwnerRole: user})
	if _, _, err := s.CancelTask(ctx, "", d.Key, "", false, agent, ""); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := s.DeleteTask(ctx, "", d.Key, false, false, agent, ""); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("delete: %v", err)
	}
	ag := agent
	if _, err := s.UpdateTask(ctx, "", d.Key, UpdateTaskInput{OwnerRole: &ag, ActorRole: agent}); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("reassign: %v", err)
	}
	p := add(t, s, ctx, CreateTaskInput{Title: "P"})
	add(t, s, ctx, CreateTaskInput{Title: "UQ", ParentRef: p.Key, OwnerRole: user})
	if _, _, err := s.CancelTask(ctx, "", p.Key, "", false, agent, ""); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("cancel subtree: %v", err)
	}
	if _, err := s.DeleteTask(ctx, "", p.Key, true, false, agent, ""); appCode(err) != model.ErrCodeGuardrailUserTask {
		t.Fatalf("delete subtree: %v", err)
	}
	if _, _, err := s.CancelTask(ctx, "", d.Key, "", false, user, ""); err != nil {
		t.Fatalf("user cancel should work: %v", err)
	}
}

func TestDeleteReportsImpactedDependents(t *testing.T) {
	s, ctx := setupProject(t)
	pre := add(t, s, ctx, CreateTaskInput{Title: "Pre"})
	post := add(t, s, ctx, CreateTaskInput{Title: "Post", DependsOn: []string{pre.Key}})
	// PTM-78: an agent may not silently drop an open dependent's prerequisite.
	if _, err := s.DeleteTask(ctx, "", pre.Key, false, false, agent, ""); appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), post.Key) {
		t.Fatalf("agent delete without force: want CONFLICT naming %s, got %v", post.Key, err)
	}
	if got := status(t, s, ctx, pre.Key).Status; got != model.StatusTodo {
		t.Fatalf("refused delete must leave the task, got %s", got)
	}
	delRes, err := s.DeleteTask(ctx, "", pre.Key, false, true, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	if impacted := delRes.ImpactedDependents; len(impacted) != 1 || impacted[0].Key != post.Key {
		t.Fatalf("want %s impacted, got %+v", post.Key, impacted)
	}
	var payload string
	if err := s.db.QueryRowContext(ctx, `SELECT payload_json FROM activity_log WHERE action = 'task_deleted' ORDER BY id DESC LIMIT 1`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, post.Key) || !strings.Contains(payload, `"force":true`) {
		t.Fatalf("task_deleted payload should list the dropped dependent and force: %s", payload)
	}
	// A user may delete without force; they still get the dependents back.
	pre2 := add(t, s, ctx, CreateTaskInput{Title: "Pre2"})
	add(t, s, ctx, CreateTaskInput{Title: "Post2", DependsOn: []string{pre2.Key}})
	if res, err := s.DeleteTask(ctx, "", pre2.Key, false, false, user, ""); err != nil || len(res.ImpactedDependents) != 1 {
		t.Fatalf("user delete: err=%v res=%+v", err, res)
	}
}

func TestReopenUnderCancelledParentRejected(t *testing.T) {
	s, ctx := setupProject(t)
	p := add(t, s, ctx, CreateTaskInput{Title: "P"})
	c := add(t, s, ctx, CreateTaskInput{Title: "C", ParentRef: p.Key})
	if _, _, err := s.CancelTask(ctx, "", p.Key, "", false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReopenTask(ctx, "", c.Key, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("want validation error, got %v", err)
	}
	if _, err := s.ReopenTask(ctx, "", p.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, p.Key); got.Resolution != "" || got.Status != model.StatusTodo {
		t.Fatalf("reopen should clear resolution: %+v", got.Task)
	}
}

func TestReadyIncludeStaleSkipsBlocked(t *testing.T) {
	s, ctx := setupProject(t)
	base := add(t, s, ctx, CreateTaskInput{Title: "Base"})
	dep := add(t, s, ctx, CreateTaskInput{Title: "Dep", DependsOn: []string{base.Key}})
	if _, err := s.FlagNeedsUpdate(ctx, "", dep.Key, "r", false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	ready, err := s.GetReady(ctx, ReadyOptions{ProjectKey: "RV", IncludeStale: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range ready {
		if r.Key == dep.Key {
			t.Fatalf("%s is blocked by %s but was listed as ready", dep.Key, base.Key)
		}
	}
	if got := status(t, s, ctx, dep.Key); got.EffectiveState != model.EffectiveBlockedByDeps || !got.NeedsUpdate {
		t.Fatalf("want blocked_by_deps with needs_update flag, got %s %v", got.EffectiveState, got.NeedsUpdate)
	}
}

func TestRollupKeepsBlockedParentAndRevertsInProgress(t *testing.T) {
	s, ctx := setupProject(t)
	p := add(t, s, ctx, CreateTaskInput{Title: "P"})
	c1 := add(t, s, ctx, CreateTaskInput{Title: "C1", ParentRef: p.Key})
	c2 := add(t, s, ctx, CreateTaskInput{Title: "C2", ParentRef: p.Key})
	if _, err := s.StartTask(ctx, "", c1.Key, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, p.Key).Status; got != model.StatusInProgress {
		t.Fatalf("parent should bubble to in_progress, got %s", got)
	}
	if _, err := s.BlockTask(ctx, "", c1.Key, "waiting", agent, ""); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, p.Key).Status; got != model.StatusTodo {
		t.Fatalf("parent should revert to todo once no child is in progress, got %s", got)
	}

	if _, err := s.BlockTask(ctx, "", p.Key, "vendor", agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTask(ctx, "", c2.Key, false, agent, ""); appCode(err) != model.ErrCodeGuardrailBlocked {
		t.Fatalf("child of blocked parent should not start: %v", err)
	}
	if _, err := s.UnblockTask(ctx, "", c1.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, p.Key).Status; got != model.StatusBlocked {
		t.Fatalf("rollup overwrote the parent's block: %s", got)
	}
}

func TestSearchFileRefsAndLiteralWildcards(t *testing.T) {
	s, ctx := setupProject(t)
	tk := add(t, s, ctx, CreateTaskInput{Title: "Refactor", FileRefs: []string{"internal/codegen/llvmgen.go"}})
	add(t, s, ctx, CreateTaskInput{Title: "Plain task"})
	res, err := s.Search(ctx, "RV", false, "llvmgen")
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Key != tk.Key {
		t.Fatalf("file_refs search: %+v", res)
	}
	res, err = s.Search(ctx, "RV", false, "%")
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 0 {
		t.Fatalf("%% should match literally, got %d tasks", len(res))
	}
	res, err = s.Search(ctx, "RV", false, fmt.Sprint(tk.TaskNum))
	if err != nil {
		t.Fatal(err)
	}
	if len(res) == 0 || res[0].Key != tk.Key {
		t.Fatalf("bare number search should find %s first, got %+v", tk.Key, res)
	}
}

func TestProjectLookupSlugAndConflicts(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	// Project B's slug "aa" equals project A's key "AA" (case-insensitively).
	a, err := s.CreateProject(ctx, CreateProjectInput{Key: "ZZ", Name: "aa"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateProject(ctx, CreateProjectInput{Key: "AA", Name: "Bee"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetProject(ctx, "AA")
	if err != nil {
		t.Fatal(err)
	}
	if got.Key != b.Key {
		t.Fatalf("key match should win over %s's slug, got %s", a.Key, got.Key)
	}

	jp, err := s.CreateProject(ctx, CreateProjectInput{Key: "JP", Name: "日本語"})
	if err != nil {
		t.Fatal(err)
	}
	if jp.Slug != "jp" {
		t.Fatalf("non-ASCII name should fall back to key slug, got %q", jp.Slug)
	}
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "KR", Name: "한국어"}); err != nil {
		t.Fatalf("second non-ASCII project should not collide: %v", err)
	}

	root := t.TempDir()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "OLD", Name: "Old", RootPath: root}); err != nil {
		t.Fatal(err)
	}
	arch := true
	if _, err := s.UpdateProject(ctx, "OLD", UpdateProjectInput{Archived: &arch}); err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateProject(ctx, CreateProjectInput{Key: "NEW", Name: "New", RootPath: root})
	if appCode(err) != model.ErrCodeConflict || !strings.Contains(err.Error(), "OLD (archived)") {
		t.Fatalf("conflict should name the archived project, got %v", err)
	}
}

func TestUnblockCounterMatchesBFS(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	byID := map[int64]lightTask{}
	childrenOf := map[int64][]int64{}
	dependentsOf := map[int64][]int64{}
	statuses := []model.Status{model.StatusTodo, model.StatusTodo, model.StatusInProgress, model.StatusDone, model.StatusCancelled}
	const n = 300
	for i := int64(1); i <= n; i++ {
		lt := lightTask{id: i, status: statuses[r.Intn(len(statuses))]}
		if i > 1 && r.Intn(3) == 0 {
			p := 1 + r.Int63n(i-1)
			lt.parentID = &p
			childrenOf[p] = append(childrenOf[p], i)
		}
		byID[i] = lt
		// Dependencies only point "forward" so the graph stays acyclic.
		for k := 0; k < 2; k++ {
			if i > 1 && r.Intn(2) == 0 {
				d := 1 + r.Int63n(i-1)
				dependentsOf[d] = append(dependentsOf[d], i)
			}
		}
	}
	uc := newUnblockCounter(byID, childrenOf, dependentsOf)
	for i := int64(1); i <= n; i++ {
		if want, got := countTransitiveUnblocked(i, byID, childrenOf, dependentsOf), uc.count(i); want != got {
			t.Fatalf("task %d: bitset=%d bfs=%d", i, got, want)
		}
		// unblocks_count and the user queue's waiting_tasks come from the same walk.
		if refs, want := collectWaitingTaskRefs(i, byID, childrenOf, dependentsOf), uc.count(i); len(refs) != want {
			t.Fatalf("task %d: waiting refs=%d count=%d", i, len(refs), want)
		}
	}
}

func TestConcurrentWritersAcrossConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.db")
	first, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := NewLocal(first).CreateProject(context.Background(), CreateProjectInput{Key: "CC", Name: "C"}); err != nil {
		t.Fatal(err)
	}
	const writers, each = 6, 10
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for w := 0; w < writers; w++ {
		conn, err := db.Open(path) // separate connection, like separate CLI processes
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		st := NewLocal(conn)
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for j := 0; j < each; j++ {
				if _, err := st.CreateTask(context.Background(), CreateTaskInput{ProjectKey: "CC", Title: fmt.Sprintf("t%d-%d", w, j)}); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent write failed: %v", err)
	}
	tasks, err := NewLocal(first).ListTasks(context.Background(), ListTasksFilter{ProjectKey: "CC"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != writers*each {
		t.Fatalf("want %d tasks, got %d", writers*each, len(tasks))
	}
}

// PTM-84: a root_path collision on update must name the other project, not the
// project's own unchanged slug.
func TestUpdateProjectRootPathConflictNamesOtherProject(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	rootA, rootB := t.TempDir(), t.TempDir()
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "AAA", Name: "Alpha", RootPath: rootA}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "BBB", Name: "Beta", RootPath: rootB}); err != nil {
		t.Fatal(err)
	}
	_, err := s.UpdateProject(ctx, "BBB", UpdateProjectInput{RootPath: &rootA})
	if appCode(err) != model.ErrCodeConflict {
		t.Fatalf("want conflict, got %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "AAA") || !strings.Contains(msg, "root_path") || strings.Contains(msg, "BBB") {
		t.Fatalf("conflict should name AAA and root_path, got %q", msg)
	}
	p, err := s.GetProject(ctx, "BBB")
	if err != nil {
		t.Fatal(err)
	}
	if p.RootPath == "" || p.RootPath == rootA {
		t.Fatalf("BBB root_path changed despite conflict: %q", p.RootPath)
	}
}

// PTM-61: unblocking a started leaf puts it back to in_progress (and its parent with it);
// a leaf that was todo stays todo; re-blocking keeps the original status; a self-clearing
// wait restores the same way.
func TestUnblockRestoresPreBlockStatus(t *testing.T) {
	s, ctx := setupProject(t)
	p := add(t, s, ctx, CreateTaskInput{Title: "P"})
	started := add(t, s, ctx, CreateTaskInput{Title: "Started", ParentRef: p.Key})
	idle := add(t, s, ctx, CreateTaskInput{Title: "Idle"})
	waiting := add(t, s, ctx, CreateTaskInput{Title: "Waiting"})

	if _, err := s.StartTask(ctx, "", started.Key, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTask(ctx, "", started.Key, "vendor", agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTask(ctx, "", started.Key, "still vendor", agent, ""); err != nil { // re-block
		t.Fatal(err)
	}
	if got := status(t, s, ctx, p.Key).Status; got != model.StatusTodo {
		t.Fatalf("parent while child blocked: want todo, got %s", got)
	}
	if _, err := s.UnblockTask(ctx, "", started.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, started.Key).Status; got != model.StatusInProgress {
		t.Fatalf("started leaf after unblock: want in_progress, got %s", got)
	}
	if got := status(t, s, ctx, p.Key).Status; got != model.StatusInProgress {
		t.Fatalf("parent after unblock: want in_progress, got %s", got)
	}

	if _, err := s.BlockTask(ctx, "", idle.Key, "later", agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UnblockTask(ctx, "", idle.Key, agent, ""); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, idle.Key).Status; got != model.StatusTodo {
		t.Fatalf("todo leaf after unblock: want todo, got %s", got)
	}

	if _, err := s.StartTask(ctx, "", waiting.Key, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BlockTaskWithOptions(ctx, "", waiting.Key, BlockOptions{Reason: "date", WaitKind: model.WaitDate, WaitTarget: "2000-01-01"}, agent, ""); err != nil {
		t.Fatal(err)
	}
	s.SetWaitChecker(DateOnlyWaitChecker{})
	if _, err := s.EvaluateWaits(ctx, "RV", false); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s, ctx, waiting.Key).Status; got != model.StatusInProgress {
		t.Fatalf("started leaf after wait cleared: want in_progress, got %s", got)
	}
}

// PTM-63: an oversized activity limit is capped at 200, not reset to the default 50.
func TestListActivityCapsLimit(t *testing.T) {
	s, ctx := setupProject(t)
	for i := 0; i < 70; i++ {
		add(t, s, ctx, CreateTaskInput{Title: fmt.Sprintf("T%d", i)})
	}
	events, err := s.ListActivity(ctx, "RV", false, 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) <= 50 {
		t.Fatalf("limit 500 should be capped at 200, got %d events (reset to default?)", len(events))
	}
	if def, _ := s.ListActivity(ctx, "RV", false, 0); len(def) != 50 {
		t.Fatalf("default limit: want 50, got %d", len(def))
	}
}

// PTM-74: next's limit applies to blocking_user and in_progress as well.
func TestGetNextLimitAppliesToEverySection(t *testing.T) {
	s, ctx := setupProject(t)
	for i := 0; i < 3; i++ {
		tk := add(t, s, ctx, CreateTaskInput{Title: fmt.Sprintf("Work %d", i)})
		if _, err := s.StartTask(ctx, "", tk.Key, false, agent, ""); err != nil {
			t.Fatal(err)
		}
		d := add(t, s, ctx, CreateTaskInput{Title: fmt.Sprintf("Decide %d", i), OwnerRole: user, Kind: model.KindDecision})
		add(t, s, ctx, CreateTaskInput{Title: fmt.Sprintf("After %d", i), DependsOn: []string{d.Key}})
	}
	rep, err := s.GetNext(ctx, "RV", false, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.InProgress) != 1 || len(rep.BlockingUser) != 1 {
		t.Fatalf("limit 1: in_progress=%d blocking_user=%d", len(rep.InProgress), len(rep.BlockingUser))
	}
	if rep.Summary == nil || rep.Summary.InProgressCount != 3 {
		t.Fatalf("summary counts should stay untruncated: %+v", rep.Summary)
	}
}

// PTM-92: a cancelled task cannot gain new prerequisites.
func TestAddDependencyRejectsCancelledDependent(t *testing.T) {
	s, ctx := setupProject(t)
	pre := add(t, s, ctx, CreateTaskInput{Title: "Pre"})
	dropped := add(t, s, ctx, CreateTaskInput{Title: "Dropped"})
	if _, _, err := s.CancelTask(ctx, "", dropped.Key, "no", false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddDependency(ctx, "", dropped.Key, pre.Key, agent, ""); appCode(err) != model.ErrCodeValidation {
		t.Fatalf("want VALIDATION_ERROR, got %v", err)
	}
}

// PTM-94: a stale group's origin that is no longer stale still gets tags and effective state.
func TestListStaleEnrichesNonStaleOrigin(t *testing.T) {
	s, ctx := setupProject(t)
	p := add(t, s, ctx, CreateTaskInput{Title: "Origin", Tags: []string{"core"}})
	add(t, s, ctx, CreateTaskInput{Title: "Child", ParentRef: p.Key})
	if _, err := s.FlagNeedsUpdate(ctx, "", p.Key, "plan changed", false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClearNeedsUpdate(ctx, "", p.Key, false, false, "", agent, ""); err != nil {
		t.Fatal(err)
	}
	groups, err := s.ListStale(ctx, "RV", false, false)
	if err != nil {
		t.Fatal(err)
	}
	var origin *model.Task
	for _, g := range groups {
		if g.Origin != nil && g.Origin.Key == p.Key {
			origin = g.Origin
		}
	}
	if origin == nil {
		t.Fatalf("no group with origin %s: %+v", p.Key, groups)
	}
	if origin.NeedsUpdate {
		t.Fatalf("test setup: origin should no longer be stale")
	}
	if origin.EffectiveState == "" || len(origin.Tags) != 1 {
		t.Fatalf("non-stale origin missing computed fields: state=%q tags=%v", origin.EffectiveState, origin.Tags)
	}
}

// PTM-68: store helpers propagate errors instead of discarding them.
func TestPTM68StoreHelperErrorPropagation(t *testing.T) {
	t.Run("scanTask malformed file_refs", func(t *testing.T) {
		s, ctx := setupProject(t)
		tk := add(t, s, ctx, CreateTaskInput{Title: "Bad refs"})
		if _, err := s.db.ExecContext(ctx, `UPDATE tasks SET file_refs = '{bad' WHERE id = ?`, tk.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetTask(ctx, "", tk.Key); err == nil {
			t.Fatalf("expected GetTask to fail on malformed file_refs JSON")
		}
	})

	t.Run("GetContext ancestor walk error", func(t *testing.T) {
		s, ctx := setupProject(t)
		parent := add(t, s, ctx, CreateTaskInput{Title: "Parent"})
		child := add(t, s, ctx, CreateTaskInput{Title: "Child", ParentRef: parent.Key})
		if _, err := s.db.ExecContext(ctx, `UPDATE tasks SET file_refs = '{bad' WHERE id = ?`, parent.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetContext(ctx, "", child.Key); err == nil {
			t.Fatalf("expected GetContext to propagate ancestor scan error")
		}
	})

	t.Run("syncAncestorsTx logActivityTx error", func(t *testing.T) {
		s, ctx := setupProject(t)
		parent := add(t, s, ctx, CreateTaskInput{Title: "Parent"})
		child := add(t, s, ctx, CreateTaskInput{Title: "Child", ParentRef: parent.Key})

		createTrigger := `CREATE TRIGGER fail_auto_activity BEFORE INSERT ON activity_log
			WHEN NEW.action IN ('auto_completed', 'auto_reopened')
			BEGIN SELECT RAISE(ABORT, 'activity_log_fail'); END;`
		dropTrigger := `DROP TRIGGER IF EXISTS fail_auto_activity`

		if _, err := s.db.ExecContext(ctx, createTrigger); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CompleteTask(ctx, "", child.Key, "done", false, false, false, agent, ""); err == nil {
			t.Fatalf("expected CompleteTask to fail when auto_completed logActivityTx fails")
		}
		if got := status(t, s, ctx, parent.Key).Status; got != model.StatusTodo {
			t.Fatalf("expected parent rollback to todo, got %s", got)
		}

		if _, err := s.db.ExecContext(ctx, dropTrigger); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CompleteTask(ctx, "", child.Key, "done", false, false, false, agent, ""); err != nil {
			t.Fatal(err)
		}
		if got := status(t, s, ctx, parent.Key).Status; got != model.StatusDone {
			t.Fatalf("expected parent to auto-complete to done, got %s", got)
		}

		if _, err := s.db.ExecContext(ctx, createTrigger); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ReopenTask(ctx, "", child.Key, agent, ""); err == nil {
			t.Fatalf("expected ReopenTask to fail when auto_reopened logActivityTx fails")
		}
		if got := status(t, s, ctx, parent.Key).Status; got != model.StatusDone {
			t.Fatalf("expected parent rollback to done, got %s", got)
		}
	})
}

// PTM-18: summary counters agree with the lists they summarize.
func TestSummaryCountersMatchQueueAndStale(t *testing.T) {
	s, ctx := setupProject(t)
	u := model.OwnerUser
	ready := add(t, s, ctx, CreateTaskInput{Title: "Ready decision", OwnerRole: u})
	started := add(t, s, ctx, CreateTaskInput{Title: "Started by user", OwnerRole: u})
	stale := add(t, s, ctx, CreateTaskInput{Title: "Stale decision", OwnerRole: u})
	add(t, s, ctx, CreateTaskInput{Title: "Blocked decision", OwnerRole: u, DependsOn: []string{ready.Key}})
	add(t, s, ctx, CreateTaskInput{Title: "Waits on started", DependsOn: []string{started.Key}})
	doneTask := add(t, s, ctx, CreateTaskInput{Title: "Finished"})
	if _, err := s.StartTask(ctx, "", started.Key, false, u, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteTask(ctx, "", doneTask.Key, "ok", false, false, false, agent, ""); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{stale.Key, doneTask.Key} {
		if _, err := s.FlagNeedsUpdate(ctx, "", k, "changed", true, false, u, ""); err != nil {
			t.Fatal(err)
		}
	}

	next, err := s.GetNext(ctx, "review", false, 50)
	if err != nil {
		t.Fatal(err)
	}
	if next.ProjectKey != "RV" {
		t.Fatalf("project_key from slug: want RV, got %q", next.ProjectKey)
	}
	queue, err := s.GetUserQueue(ctx, "RV", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(queue) != 3 || next.Summary.ReadyUser != 3 {
		t.Fatalf("want 3 queued user tasks and ready_user=3, got %d and %d", len(queue), next.Summary.ReadyUser)
	}
	if len(next.BlockingUser) != 2 || next.Summary.UserBlocking != 2 {
		t.Fatalf("want 2 blocking user tasks and user_blocking=2, got %d and %d", len(next.BlockingUser), next.Summary.UserBlocking)
	}
	groups, err := s.ListStale(ctx, "RV", false, false)
	if err != nil {
		t.Fatal(err)
	}
	listed := 0
	for _, g := range groups {
		listed += len(g.Tasks)
	}
	if listed != 2 || next.Summary.NeedsUpdateCount != 2 || len(next.NeedsUpdate) != 2 {
		t.Fatalf("stale: want 2 everywhere, got list=%d count=%d next=%d", listed, next.Summary.NeedsUpdateCount, len(next.NeedsUpdate))
	}
}

// PTM-18: every section of GetNext comes from the same snapshot, even while another
// connection is writing.
func TestGetNextUsesOneSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.db")
	open := func() *Store {
		conn, err := db.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return NewLocal(conn)
	}
	reader, writer, ctx := open(), open(), context.Background()
	if _, err := reader.CreateProject(ctx, CreateProjectInput{Key: "RV", Name: "Review"}); err != nil {
		t.Fatal(err)
	}
	tk := add(t, reader, ctx, CreateTaskInput{Title: "Flips"})

	stop, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				finished <- nil
				return
			default:
			}
			if _, err := writer.StartTask(ctx, "", tk.Key, false, agent, ""); err != nil {
				finished <- err
				return
			}
			if _, err := writer.CompleteTask(ctx, "", tk.Key, "x", false, false, false, agent, ""); err != nil {
				finished <- err
				return
			}
			if _, err := writer.ReopenTask(ctx, "", tk.Key, agent, ""); err != nil {
				finished <- err
				return
			}
		}
	}()
	mismatches := 0
	for i := 0; i < 150; i++ {
		next, err := reader.GetNext(ctx, "RV", false, 10)
		if err != nil {
			t.Error(err)
			break
		}
		if len(next.InProgress) != next.Summary.InProgressCount || len(next.ReadyAgent) != next.Summary.ReadyAgent {
			mismatches++
		}
	}
	close(stop)
	if err := <-finished; err != nil {
		t.Fatalf("writer: %v", err)
	}
	if mismatches > 0 {
		t.Fatalf("%d of 150 reports mixed two snapshots", mismatches)
	}
}

// PTM-93: JSON punctuation in the stored file_refs never matches, and a tag/file hit does
// not hide text matches. PTM-72: prefix mode finds partial words next to exact hits.
func TestSearchPunctuationMergeAndPrefix(t *testing.T) {
	s, ctx := setupProject(t)
	add(t, s, ctx, CreateTaskInput{Title: "No files"})
	add(t, s, ctx, CreateTaskInput{Title: "Has files", FileRefs: []string{"a.go", "b.go"}})
	add(t, s, ctx, CreateTaskInput{Title: "Authentication flow"})
	add(t, s, ctx, CreateTaskInput{Title: "auth helper"})
	add(t, s, ctx, CreateTaskInput{Title: "Tagged", Tags: []string{"auth"}})
	for _, mode := range []string{SearchWord, SearchPrefix, SearchSubstring} {
		for _, q := range []string{"[", "]", `"`, `","`} {
			res, err := s.SearchWithOptions(ctx, SearchOptions{ProjectKey: "RV", Query: q, Mode: mode})
			if err != nil {
				t.Fatalf("%s %q: %v", mode, q, err)
			}
			if len(res) != 0 {
				t.Errorf("%s search for %q matched %d task(s)", mode, q, len(res))
			}
		}
	}
	for _, mode := range []string{SearchPrefix, SearchSubstring} {
		res, err := s.SearchWithOptions(ctx, SearchOptions{ProjectKey: "RV", Query: "auth", Mode: mode})
		if err != nil || len(res) != 3 {
			t.Errorf("%s search for auth: want 3 tasks, got %d (err %v)", mode, len(res), err)
		}
	}
}

// PTM-79: deleting a parent reports the cancelled subtasks that go with it.
func TestDeleteReportsRemovedSubtasks(t *testing.T) {
	s, ctx := setupProject(t)
	parent := add(t, s, ctx, CreateTaskInput{Title: "Parent"})
	child := add(t, s, ctx, CreateTaskInput{Title: "Child", ParentRef: parent.Key})
	grand := add(t, s, ctx, CreateTaskInput{Title: "Grandchild", ParentRef: child.Key})
	if _, _, err := s.CancelTask(ctx, "", child.Key, "", false, agent, ""); err != nil {
		t.Fatal(err)
	}
	res, err := s.DeleteTask(ctx, "", parent.Key, false, false, agent, "")
	if err != nil {
		t.Fatal(err)
	}
	want := child.Key + "," + grand.Key
	if res.Deleted != parent.Key || strings.Join(res.RemovedSubtasks, ",") != want {
		t.Fatalf("want %s with removed %s, got %+v", parent.Key, want, res)
	}
	var payload string
	if err := s.db.QueryRowContext(ctx, `SELECT payload_json FROM activity_log WHERE action = 'task_deleted'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, `"removed_subtasks":["`+child.Key+`","`+grand.Key+`"]`) {
		t.Fatalf("activity payload does not name removed subtasks: %s", payload)
	}
}

func TestNoOpenWorkBelowCancelledAncestor(t *testing.T) {
	s, ctx := setupProject(t)
	epic := add(t, s, ctx, CreateTaskInput{Title: "epic"})
	done := add(t, s, ctx, CreateTaskInput{Title: "done", ParentRef: epic.Key})
	add(t, s, ctx, CreateTaskInput{Title: "open", ParentRef: epic.Key})
	free := add(t, s, ctx, CreateTaskInput{Title: "free"})
	complete(t, s, done.Key, false)
	if _, _, err := s.CancelTask(ctx, "", epic.Key, "no", false, agent, ""); err != nil {
		t.Fatal(err)
	}
	_, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "RV", Title: "late", ParentRef: done.Key})
	wantCode(t, err, model.ErrCodeValidation)
	_, err = s.BatchCreateTasks(ctx, BatchCreateTasksInput{ProjectKey: "RV", Tasks: []BatchTaskItem{{Title: "late", ParentRef: done.Key}}})
	wantCode(t, err, model.ErrCodeValidation)
	_, err = s.MoveTask(ctx, "", free.Key, done.Key, agent, "")
	wantCode(t, err, model.ErrCodeValidation)
}
