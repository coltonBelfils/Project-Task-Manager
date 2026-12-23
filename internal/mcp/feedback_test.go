package mcp

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

// Tests for the agent-ergonomics epic (PTM-97): short write replies, side effects, batch
// status changes, bounded reads, search modes, why_blocked, review dates, file-ref checks,
// and for:user parents.

func feedbackServer(t *testing.T) (*Server, string) {
	t.Helper()
	st := newTestStore(t)
	srv := NewServer(st, Options{ActorRole: model.OwnerAgent, ActorName: "fb-agent"})
	root := t.TempDir()
	mustToolJSON(t, srv, "ptm_project_create", map[string]any{"key": "FB", "name": "Feedback", "root_path": root}, nil)
	return srv, root
}

func addTask(t *testing.T, srv *Server, args map[string]any) writeReply {
	t.Helper()
	args["project"] = "FB"
	var out writeReply
	mustToolJSON(t, srv, "ptm_add", args, &out)
	return out
}

func rawTool(t *testing.T, srv *Server, name string, args map[string]any) string {
	t.Helper()
	_, ctr := callTool(t, srv, 1, name, args)
	if ctr.IsError || len(ctr.Content) == 0 {
		t.Fatalf("%s failed: %+v", name, ctr)
	}
	return ctr.Content[0].Text
}

func TestWriteRepliesAreShortUnlessVerbose(t *testing.T) {
	srv, _ := feedbackServer(t)
	longDesc := strings.Repeat("plan detail ", 200)
	task := addTask(t, srv, map[string]any{"title": "Write parser", "description": longDesc})
	if task.Key == "" || task.Status != model.StatusTodo || task.EffectiveState != model.EffectiveReady || task.Task != nil {
		t.Fatalf("unexpected short add reply: %+v", task)
	}

	// ptm_start returns the task's context by default (saving a separate call); brief skips it.
	short := rawTool(t, srv, "ptm_start", map[string]any{"project": "FB", "task": task.Key, "brief": true})
	if strings.Contains(short, "plan detail") || len(short) > 400 {
		t.Fatalf("brief start reply should be short and omit the description, got %d bytes: %s", len(short), short)
	}
	if strings.Contains(short, "\n") {
		t.Fatalf("tool output should be compact JSON, got %q", short)
	}

	var verbose writeReply
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": task.Key, "title": "Write the parser", "verbose": true}, &verbose)
	if verbose.Task == nil || verbose.Task.Description != strings.TrimSpace(longDesc) || verbose.Title != "Write the parser" {
		t.Fatalf("verbose reply should carry the full task, got %+v", verbose)
	}
}

func TestWriteRepliesReportSideEffects(t *testing.T) {
	srv, _ := feedbackServer(t)

	// Completing the last child auto-completes the parent.
	parent := addTask(t, srv, map[string]any{"title": "Epic", "kind": "epic"})
	child := addTask(t, srv, map[string]any{"title": "Only child", "parent": parent.Key})
	var done writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": child.Key, "resolution": "ok"}, &done)
	if len(done.AutoCompleted) != 1 || done.AutoCompleted[0] != parent.Key {
		t.Fatalf("expected %s auto-completed, got %+v", parent.Key, done.WriteEffects)
	}

	// Adding a child under the done parent reopens it, and the reply says so.
	added := addTask(t, srv, map[string]any{"title": "Late child", "parent": parent.Key})
	if len(added.Reopened) != 1 || added.Reopened[0] != parent.Key {
		t.Fatalf("expected reopened [%s] in add reply, got %+v", parent.Key, added.WriteEffects)
	}

	// Same through ptm_batch_add.
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": added.Key, "resolution": "ok"}, nil)
	var batch multiWriteReply
	mustToolJSON(t, srv, "ptm_batch_add", map[string]any{"project": "FB", "tasks": []map[string]any{{"title": "Batch child", "parent": parent.Key}}}, &batch)
	if len(batch.Reopened) != 1 || batch.Reopened[0] != parent.Key {
		t.Fatalf("expected reopened [%s] in batch_add reply, got %+v", parent.Key, batch.WriteEffects)
	}

	// Completing a dependency reports the dependent as newly unblocked.
	dep := addTask(t, srv, map[string]any{"title": "Dependency"})
	waiter := addTask(t, srv, map[string]any{"title": "Waiter", "depends_on": []string{dep.Key}})
	if waiter.EffectiveState != model.EffectiveBlockedByDeps || len(waiter.BlockedBy) != 1 || waiter.BlockedBy[0] != dep.Key {
		t.Fatalf("expected waiter blocked by %s, got %+v", dep.Key, waiter.taskSummary)
	}
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": dep.Key, "resolution": "ok"}, &done)
	if len(done.NewlyUnblocked) != 1 || done.NewlyUnblocked[0].Key != waiter.Key {
		t.Fatalf("expected %s newly unblocked, got %+v", waiter.Key, done.WriteEffects)
	}

	// Moving a task under a parent that has an open dependency blocks it; the reply warns.
	blocker := addTask(t, srv, map[string]any{"title": "Crypto work"})
	area := addTask(t, srv, map[string]any{"title": "Crypto area", "depends_on": []string{blocker.Key}})
	exporter := addTask(t, srv, map[string]any{"title": "Exporter"})
	var moved writeReply
	mustToolJSON(t, srv, "ptm_move", map[string]any{"project": "FB", "task": exporter.Key, "parent": area.Key}, &moved)
	if moved.EffectiveState != model.EffectiveBlockedByDeps || len(moved.Warnings) == 0 || !strings.Contains(moved.Warnings[0], "inherited") {
		t.Fatalf("expected inherited-block warning on move, got %+v", moved)
	}
	if len(moved.BlockedBy) != 1 || moved.BlockedBy[0] != blocker.Key+" (via "+area.Key+")" {
		t.Fatalf("expected blocked_by to name the ancestor, got %+v", moved.BlockedBy)
	}
}

func TestBatchDoneAndUpdate(t *testing.T) {
	srv, _ := feedbackServer(t)
	a := addTask(t, srv, map[string]any{"title": "A"})
	b := addTask(t, srv, map[string]any{"title": "B", "depends_on": []string{a.Key}})
	c := addTask(t, srv, map[string]any{"title": "C"})

	// Order matters: A then B succeeds in one call.
	var res multiWriteReply
	mustToolJSON(t, srv, "ptm_batch_done", map[string]any{"project": "FB", "items": []map[string]any{
		{"task": a.Key, "resolution": "a done"},
		{"task": b.Key, "resolution": "b done"},
	}}, &res)
	if len(res.Tasks) != 2 || res.Tasks[0].Status != model.StatusDone || res.Tasks[1].Status != model.StatusDone {
		t.Fatalf("expected both done, got %+v", res.Tasks)
	}

	// A failing item rolls back the whole batch and names the item.
	d := addTask(t, srv, map[string]any{"title": "D", "depends_on": []string{c.Key}})
	appErr := expectToolAppError(t, srv, "ptm_batch_done", map[string]any{"project": "FB", "items": []map[string]any{
		{"task": c.Key, "resolution": "c"},
		{"task": "FB-999", "resolution": "nope"},
	}}, model.ErrCodeNotFound)
	if !strings.Contains(appErr.Message, "item 1 (FB-999)") || !strings.Contains(appErr.Message, "nothing in the batch was applied") {
		t.Fatalf("expected item-indexed message, got %q", appErr.Message)
	}
	var show model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": c.Key}, &show)
	if show.Status != model.StatusTodo {
		t.Fatalf("expected %s rolled back to todo, got %s", c.Key, show.Status)
	}
	// Guardrails still apply per item (D is blocked by C).
	expectToolAppError(t, srv, "ptm_batch_done", map[string]any{"project": "FB", "items": []map[string]any{{"task": d.Key}}}, model.ErrCodeGuardrailBlocked)

	// Batch update: replanning several tasks in one call.
	var upd multiWriteReply
	mustToolJSON(t, srv, "ptm_batch_update", map[string]any{"project": "FB", "items": []map[string]any{
		{"task": c.Key, "title": "C on Workers", "tags": []string{"workers"}},
		{"task": d.Key, "title": "D on Workers", "priority": 1},
	}}, &upd)
	if len(upd.Tasks) != 2 || upd.Tasks[0].Title != "C on Workers" || upd.Tasks[1].Title != "D on Workers" {
		t.Fatalf("unexpected batch update reply: %+v", upd.Tasks)
	}
	expectToolAppError(t, srv, "ptm_batch_update", map[string]any{"project": "FB", "items": []map[string]any{
		{"task": c.Key, "title": "Should roll back"},
		{"task": d.Key, "title": "  "},
	}}, model.ErrCodeValidation)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": c.Key}, &show)
	if show.Title != "C on Workers" {
		t.Fatalf("expected batch update rollback, title is %q", show.Title)
	}
}

func TestReadToolsStaySmall(t *testing.T) {
	srv, _ := feedbackServer(t)
	for i := 0; i < 30; i++ {
		addTask(t, srv, map[string]any{"title": "Task", "description": strings.Repeat("long text ", 100)})
	}

	listRaw := rawTool(t, srv, "ptm_list", map[string]any{"project": "FB", "limit": 10})
	if strings.Contains(listRaw, "long text") || strings.Contains(listRaw, "created_at") {
		t.Fatalf("default list should be compact, got %s", listRaw[:200])
	}
	var page compactPage
	mustToolJSON(t, srv, "ptm_list", map[string]any{"project": "FB", "limit": 10, "offset": 25}, &page)
	if page.Total != 30 || page.Returned != 5 || page.Truncated {
		t.Fatalf("unexpected paging: %+v", page)
	}
	mustToolJSON(t, srv, "ptm_list", map[string]any{"project": "FB", "limit": 10}, &page)
	if page.Returned != 10 || !page.Truncated {
		t.Fatalf("expected truncated page of 10, got %+v", page)
	}

	var fields struct {
		Tasks []map[string]any `json:"tasks"`
	}
	mustToolJSON(t, srv, "ptm_list", map[string]any{"project": "FB", "limit": 1, "fields": []string{"description"}}, &fields)
	if len(fields.Tasks) != 1 || len(fields.Tasks[0]) != 2 || fields.Tasks[0]["description"] == nil || fields.Tasks[0]["key"] == nil {
		t.Fatalf("fields should return key + description only, got %+v", fields.Tasks)
	}
	expectToolAppError(t, srv, "ptm_list", map[string]any{"project": "FB", "fields": []string{"nope"}}, model.ErrCodeValidation)

	var full struct {
		Tasks []model.Task `json:"tasks"`
	}
	mustToolJSON(t, srv, "ptm_list", map[string]any{"project": "FB", "limit": 1, "compact": false}, &full)
	if len(full.Tasks) != 1 || !strings.Contains(full.Tasks[0].Description, "long text") {
		t.Fatalf("compact=false should return full tasks, got %+v", full.Tasks)
	}

	treeRaw := rawTool(t, srv, "ptm_tree", map[string]any{"project": "FB"})
	if strings.Contains(treeRaw, "long text") {
		t.Fatal("ptm_tree should be compact by default")
	}
	nextRaw := rawTool(t, srv, "ptm_next", map[string]any{"project": "FB"})
	if strings.Contains(nextRaw, "long text") {
		t.Fatal("ptm_next should be compact by default")
	}
}

func TestSearchMatchModes(t *testing.T) {
	srv, _ := feedbackServer(t)
	goTask := addTask(t, srv, map[string]any{"title": "Port the service to Go"})
	addTask(t, srv, map[string]any{"title": "Good algorithm", "file_refs": []string{"internal/store/tasks.go"}, "tags": []string{"gotcha"}})
	pathTask := addTask(t, srv, map[string]any{"title": "Exporter", "file_refs": []string{"src/export.ts:render"}})

	var page compactPage
	mustToolJSON(t, srv, "ptm_search", map[string]any{"project": "FB", "query": "Go"}, &page)
	if page.Total != 1 || page.Tasks[0].Key != goTask.Key {
		t.Fatalf("word search for Go should only match the whole word, got %+v", page.Tasks)
	}
	mustToolJSON(t, srv, "ptm_search", map[string]any{"project": "FB", "query": "go", "match": "substring"}, &page)
	if page.Total != 2 {
		t.Fatalf("substring search should match inside words and paths, got %+v", page.Tasks)
	}
	mustToolJSON(t, srv, "ptm_search", map[string]any{"project": "FB", "query": "algo", "match": "prefix"}, &page)
	if page.Total != 1 {
		t.Fatalf("prefix search should match word starts, got %+v", page.Tasks)
	}
	mustToolJSON(t, srv, "ptm_search", map[string]any{"project": "FB", "query": "export"}, &page)
	if page.Total != 1 || page.Tasks[0].Key != pathTask.Key {
		t.Fatalf("word search should match a file stem, got %+v", page.Tasks)
	}
	mustToolJSON(t, srv, "ptm_search", map[string]any{"project": "FB", "query": "Task", "match": "substring", "limit": 1}, &page)
	if page.Returned > 1 {
		t.Fatalf("limit not applied: %+v", page)
	}
	expectToolAppError(t, srv, "ptm_search", map[string]any{"project": "FB", "query": "x", "match": "fuzzy"}, model.ErrCodeValidation)
}

func TestWhyBlockedAndInheritedLint(t *testing.T) {
	srv, _ := feedbackServer(t)
	workerPkg := addTask(t, srv, map[string]any{"title": "Worker package", "kind": "epic"})
	workerLeaf := addTask(t, srv, map[string]any{"title": "Deferred worker bits", "parent": workerPkg.Key})
	decision := addTask(t, srv, map[string]any{"title": "Pick runtime", "kind": "decision", "owner_role": "user"})
	addTask(t, srv, map[string]any{"title": "More worker bits", "parent": workerPkg.Key, "depends_on": []string{decision.Key}})
	domain := addTask(t, srv, map[string]any{"title": "Domain code", "kind": "epic", "depends_on": []string{workerPkg.Key}})
	leaf := addTask(t, srv, map[string]any{"title": "Domain model", "parent": domain.Key})

	var exp model.BlockExplanation
	mustToolJSON(t, srv, "ptm_why_blocked", map[string]any{"project": "FB", "task": leaf.Key}, &exp)
	if !exp.Blocked || !exp.OnlyInherited {
		t.Fatalf("expected inherited-only block, got %+v", exp)
	}
	if len(exp.Reasons) != 1 || exp.Reasons[0].Kind != "inherited_dependency" || exp.Reasons[0].Via != domain.Key || exp.Reasons[0].Key != workerPkg.Key {
		t.Fatalf("unexpected reasons: %+v", exp.Reasons)
	}
	if !strings.Contains(exp.Reasons[0].Detail, "composite") {
		t.Fatalf("expected composite detail, got %q", exp.Reasons[0].Detail)
	}
	kinds := map[string]string{}
	for _, rb := range exp.RootBlockers {
		kinds[rb.Key] = rb.Kind
	}
	if kinds[workerLeaf.Key] != "ready" || kinds[decision.Key] != "for_user" {
		t.Fatalf("expected root blockers %s=ready and %s=for_user, got %+v", workerLeaf.Key, decision.Key, exp.RootBlockers)
	}
	if !strings.Contains(exp.Summary, "only because of where it sits") {
		t.Fatalf("summary should flag placement: %s", exp.Summary)
	}

	var free model.BlockExplanation
	mustToolJSON(t, srv, "ptm_why_blocked", map[string]any{"project": "FB", "task": workerLeaf.Key}, &free)
	if free.Blocked || len(free.RootBlockers) != 0 {
		t.Fatalf("expected unblocked task, got %+v", free)
	}

	var issues []model.LintIssue
	mustToolJSON(t, srv, "ptm_lint", map[string]any{"project": "FB"}, &issues)
	found := 0
	for _, is := range issues {
		if is.Code == "INHERITED_BLOCK" {
			found++
			if is.TaskKey != domain.Key || !strings.Contains(is.Message, leaf.Key) {
				t.Fatalf("unexpected INHERITED_BLOCK issue: %+v", is)
			}
		}
	}
	if found != 1 {
		t.Fatalf("expected one grouped INHERITED_BLOCK issue, got %d in %+v", found, issues)
	}
}

func TestReviewAfterDeferral(t *testing.T) {
	srv, _ := feedbackServer(t)
	past := addTask(t, srv, map[string]any{"title": "Postponed (past)"})
	future := addTask(t, srv, map[string]any{"title": "Postponed (future)"})
	open := addTask(t, srv, map[string]any{"title": "Not blocked"})
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	nextMonth := time.Now().AddDate(0, 1, 0).Format("2006-01-02")

	var blocked writeReply
	mustToolJSON(t, srv, "ptm_block", map[string]any{"project": "FB", "task": past.Key, "reason": "after v2", "review_after": yesterday}, &blocked)
	if blocked.ReviewAfter != yesterday || blocked.BlockedReason != "after v2" {
		t.Fatalf("unexpected block reply: %+v", blocked)
	}
	mustToolJSON(t, srv, "ptm_block", map[string]any{"project": "FB", "task": future.Key, "reason": "after launch", "review_after": nextMonth}, nil)
	expectToolAppError(t, srv, "ptm_block", map[string]any{"project": "FB", "task": open.Key, "reason": "x", "review_after": "next week"}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_update", map[string]any{"project": "FB", "task": open.Key, "review_after": nextMonth}, model.ErrCodeValidation)

	var next compactNext
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, &next)
	if len(next.DueForReview) != 1 || next.DueForReview[0].Key != past.Key || next.DueForReview[0].BlockedReason != "after v2" {
		t.Fatalf("expected only %s due for review, got %+v", past.Key, next.DueForReview)
	}
	var sum model.ProjectSummary
	mustToolJSON(t, srv, "ptm_status", map[string]any{"project": "FB"}, &sum)
	if sum.DueForReview != 1 {
		t.Fatalf("expected due_for_review=1 in status, got %d", sum.DueForReview)
	}

	// Pushing the date takes it out of the review section.
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": past.Key, "review_after": nextMonth}, nil)
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, &next)
	if len(next.DueForReview) != 0 {
		t.Fatalf("expected nothing due after pushing the date, got %+v", next.DueForReview)
	}
	// Unblocking clears the date.
	var unblocked writeReply
	mustToolJSON(t, srv, "ptm_unblock", map[string]any{"project": "FB", "task": past.Key}, &unblocked)
	if unblocked.ReviewAfter != "" {
		t.Fatalf("unblock should clear review_after, got %q", unblocked.ReviewAfter)
	}

	// Lint nudges blocks without a review date.
	mustToolJSON(t, srv, "ptm_block", map[string]any{"project": "FB", "task": open.Key, "reason": "vendor"}, nil)
	var issues []model.LintIssue
	mustToolJSON(t, srv, "ptm_lint", map[string]any{"project": "FB"}, &issues)
	hasNoReview := false
	for _, is := range issues {
		if is.Code == "BLOCKED_NO_REVIEW_DATE" && is.TaskKey == open.Key {
			hasNoReview = true
		}
	}
	if !hasNoReview {
		t.Fatalf("expected BLOCKED_NO_REVIEW_DATE for %s, got %+v", open.Key, issues)
	}
}

func TestDoneWarnsAboutMissingFileRefs(t *testing.T) {
	srv, root := feedbackServer(t)
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src", "export.ts"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	stale := addTask(t, srv, map[string]any{"title": "Exporters", "file_refs": []string{"src/json.ts", "src/export.ts:render", "renderAll"}})
	var done writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": stale.Key, "resolution": "ok"}, &done)
	if len(done.Warnings) != 1 || !strings.Contains(done.Warnings[0], "src/json.ts") || strings.Contains(done.Warnings[0], "export.ts") {
		t.Fatalf("expected a warning naming only src/json.ts, got %+v", done.Warnings)
	}

	fixed := addTask(t, srv, map[string]any{"title": "Exporters v2", "file_refs": []string{"src/markdown.ts"}})
	var fixedDone writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": fixed.Key, "resolution": "ok", "file_refs": []string{"src/export.ts"}, "verbose": true}, &fixedDone)
	if len(fixedDone.Warnings) != 0 || fixedDone.Task == nil || len(fixedDone.Task.FileRefs) != 1 || fixedDone.Task.FileRefs[0] != "src/export.ts" {
		t.Fatalf("expected file_refs replaced with no warning, got %+v", fixedDone)
	}

	// Remote non-loopback HTTP requests skip server-local file checks even when root exists locally.
	srv.opts.ClientAddr = "100.64.0.1"
	remoteTask := addTask(t, srv, map[string]any{"title": "Remote work", "file_refs": []string{"does/not/exist.go"}})
	var remoteDone writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": remoteTask.Key, "resolution": "ok"}, &remoteDone)
	if len(remoteDone.Warnings) != 0 {
		t.Fatalf("expected no missing-file warning for remote client, got %+v", remoteDone.Warnings)
	}
	srv.opts.ClientAddr = ""

	// Projects whose root_path does not exist on the server host skip missing-file warnings too.
	missingRoot := filepath.Join(t.TempDir(), "mac-only-checkout")
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "update", "project": "FB", "root_path": missingRoot}, nil)
	nonLocalTask := addTask(t, srv, map[string]any{"title": "Mac work", "file_refs": []string{"editors/nvim/init.lua"}})
	var nonLocalDone writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": nonLocalTask.Key, "resolution": "ok"}, &nonLocalDone)
	if len(nonLocalDone.Warnings) != 0 {
		t.Fatalf("expected no missing-file warning when root_path does not exist on host, got %+v", nonLocalDone.Warnings)
	}
}

func TestUserParentIsNotAutoCompleted(t *testing.T) {
	srv, _ := feedbackServer(t)
	// Planned together: agent work added later would take the decision out of the queue (PTM-965).
	var plan struct {
		Tasks []model.Task `json:"tasks"`
	}
	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "FB", "tasks": []map[string]any{
		{"tmp_id": "name", "title": "Name, short name and icon", "kind": "decision", "owner_role": "user"},
		{"title": "Research name options", "parent": "@name", "owner_role": "agent"},
	}}, &plan)
	if len(plan.Tasks) != 2 {
		t.Fatalf("ptm_add: %+v", plan)
	}
	decision, research := plan.Tasks[0], plan.Tasks[1]

	var done writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": research.Key, "resolution": "3 options"}, &done)
	if len(done.AutoCompleted) != 0 {
		t.Fatalf("agent completing the last child must not close the user's decision, got %+v", done.WriteEffects)
	}
	var queue []model.UserQueueItem
	mustToolJSON(t, srv, "ptm_user_queue", map[string]any{"project": "FB"}, &queue)
	if len(queue) != 1 || queue[0].Key != decision.Key || queue[0].EffectiveState != model.EffectiveReady {
		t.Fatalf("expected the decision in the user queue as ready, got %+v", queue)
	}
	expectToolAppError(t, srv, "ptm_done", map[string]any{"project": "FB", "task": decision.Key}, model.ErrCodeGuardrailUserTask)
	var resolved writeReply
	mustToolJSON(t, srv, "ptm_resolve", map[string]any{"project": "FB", "task": decision.Key, "resolution": "Name: Nimbus", "by_user": true}, &resolved)
	if resolved.Status != model.StatusDone {
		t.Fatalf("expected decision resolved, got %+v", resolved)
	}
}

func TestServeExitsWhenContextCancelledOnIdleStdin(t *testing.T) {
	srv := NewServer(newTestStore(t), Options{})
	pr, pw := io.Pipe() // never written: simulates an idle client
	defer pw.Close()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ctx, pr, io.Discard) }()
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after context cancellation while stdin was idle")
	}
}

// TestDoneSkipsFileCheckForAgentOnAnotherMachine: feedback #17. When the calling agent's
// checkout is on another machine, the server's own copy of root_path is not that checkout,
// so ptm_done must not report files as missing from it.
func TestDoneSkipsFileCheckForAgentOnAnotherMachine(t *testing.T) {
	srv, _ := feedbackServer(t)
	if _, err := srv.store.JoinTeam(context.Background(), model.JoinRequest{Project: "FB", Name: "red", Machine: "MacBookPro", Worktree: "/Users/someone/Developer/Lowlight"}); err != nil {
		t.Fatal(err)
	}
	task := addTask(t, srv, map[string]any{"title": "std/flag", "file_refs": []string{"std/flag/flag.ll", "SPECIFICATION.md"}})
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": task.Key, "agent": "red"}, nil)
	var done writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": task.Key, "resolution": "ok", "agent": "red"}, &done)
	if len(done.Warnings) != 0 {
		t.Fatalf("agent's checkout is not on this host; expected no missing-file warning, got %+v", done.Warnings)
	}
}

// TestPossiblyStaleSkipsHubFiles: feedback #18. Sharing only a file most tasks reference
// (a spec) does not make a task possibly stale; sharing a specific file still does.
func TestPossiblyStaleSkipsHubFiles(t *testing.T) {
	srv, _ := feedbackServer(t)
	for i := 0; i < 10; i++ {
		addTask(t, srv, map[string]any{"title": fmt.Sprintf("Spec row %d", i), "file_refs": []string{"SPECIFICATION.md"}})
	}
	done := addTask(t, srv, map[string]any{"title": "std/flag", "file_refs": []string{"SPECIFICATION.md", "std/flag/flag.ll"}})
	sibling := addTask(t, srv, map[string]any{"title": "flag docs", "file_refs": []string{"SPECIFICATION.md:Flags", "std/flag/flag.ll"}})
	var reply writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": done.Key, "resolution": "ok"}, &reply)
	if len(reply.PossiblyStale) != 1 || reply.PossiblyStale[0].Key != sibling.Key {
		t.Fatalf("only the task sharing std/flag/flag.ll should be listed, got %+v", reply.PossiblyStale)
	}
	if len(reply.SkippedHubFiles) != 1 || reply.SkippedHubFiles[0] != "SPECIFICATION.md" {
		t.Fatalf("expected SPECIFICATION.md reported as a skipped hub, got %+v", reply.SkippedHubFiles)
	}

	// In a small project the same file is not a hub.
	small, _ := feedbackServer(t)
	a := addTask(t, small, map[string]any{"title": "a", "file_refs": []string{"SPECIFICATION.md"}})
	b := addTask(t, small, map[string]any{"title": "b", "file_refs": []string{"SPECIFICATION.md"}})
	var smallReply writeReply
	mustToolJSON(t, small, "ptm_done", map[string]any{"project": "FB", "task": a.Key, "resolution": "ok"}, &smallReply)
	if len(smallReply.PossiblyStale) != 1 || smallReply.PossiblyStale[0].Key != b.Key || len(smallReply.SkippedHubFiles) != 0 {
		t.Fatalf("small project: expected %s listed and no hubs, got %+v / %+v", b.Key, smallReply.PossiblyStale, smallReply.SkippedHubFiles)
	}
}

// TestPossiblyStaleSkipsTasksPlannedAfterStart: feedback #18. A task created after the
// completed task was started (e.g. the agent's own follow-up) is not listed.
func TestPossiblyStaleSkipsTasksPlannedAfterStart(t *testing.T) {
	srv, _ := feedbackServer(t)
	older := addTask(t, srv, map[string]any{"title": "older", "file_refs": []string{"std/process/process.ll"}})
	work := addTask(t, srv, map[string]any{"title": "std/process", "file_refs": []string{"std/process/process.ll"}})
	var started struct{ Agent string }
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": work.Key}, &started)
	addTask(t, srv, map[string]any{"title": "follow-up", "file_refs": []string{"std/process/process.ll"}})
	var reply writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": work.Key, "resolution": "ok", "agent": started.Agent}, &reply)
	if len(reply.PossiblyStale) != 1 || reply.PossiblyStale[0].Key != older.Key {
		t.Fatalf("only %s (planned before the work started) should be listed, got %+v", older.Key, reply.PossiblyStale)
	}
}
