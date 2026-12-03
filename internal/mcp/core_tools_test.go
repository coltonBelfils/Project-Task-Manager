package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"ptm/internal/model"
)

// Tests for the consolidated tool surface (PTM-130).

func TestOldNamesStillWorkWithDeprecationNote(t *testing.T) {
	srv, _ := feedbackServer(t)
	task := addTask(t, srv, map[string]any{"title": "Parse"})
	_, ctr := callTool(t, srv, 1, "ptm_context", map[string]any{"project": "FB", "task": task.Key})
	if ctr.IsError || len(ctr.Content) != 2 {
		t.Fatalf("legacy call: %+v", ctr)
	}
	var dossier model.ContextDossier
	if err := json.Unmarshal([]byte(ctr.Content[0].Text), &dossier); err != nil || dossier.Task.Key != task.Key {
		t.Fatalf("legacy result changed: %v %s", err, ctr.Content[0].Text)
	}
	if !strings.Contains(ctr.Content[1].Text, "ptm_context is deprecated") || !strings.Contains(ctr.Content[1].Text, "ptm_show") {
		t.Fatalf("missing deprecation note: %q", ctr.Content[1].Text)
	}
	// Core tools carry no note.
	_, ctr = callTool(t, srv, 1, "ptm_show", map[string]any{"project": "FB", "task": task.Key})
	if len(ctr.Content) != 1 {
		t.Fatalf("core tool got extra content: %+v", ctr.Content)
	}
}

func TestNextIncludesSummaryNotesAndUserSection(t *testing.T) {
	srv, _ := feedbackServer(t)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add", "title": "Run make test", "pinned": true}, nil)
	var ask writeReply
	mustToolJSON(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "Which DB?", "options": []string{"SQLite", "Postgres"}}, &ask)

	var next compactNext
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, &next)
	if next.Summary == nil || next.Summary.Key != "FB" || len(next.Notes) != 1 || next.Notes[0].Title != "Run make test" {
		t.Fatalf("next: summary=%+v notes=%+v", next.Summary, next.Notes)
	}
	var queue []model.UserQueueItem
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB", "section": "user"}, &queue)
	if len(queue) != 1 || queue[0].Key != ask.Key {
		t.Fatalf("user section: %+v", queue)
	}
	var all map[string]json.RawMessage
	mustToolJSON(t, srv, "ptm_next", map[string]any{"all_projects": true}, &all)
	if all["projects"] == nil || all["next"] == nil {
		t.Fatalf("all_projects next: %v", all)
	}
}

func TestShowBriefFullAndDeps(t *testing.T) {
	srv, _ := feedbackServer(t)
	pre := addTask(t, srv, map[string]any{"title": "Lexer"})
	dep := addTask(t, srv, map[string]any{"title": "Parser", "depends_on": []string{pre.Key}})

	var brief model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": dep.Key}, &brief)
	if brief.Key != dep.Key || len(brief.Dependencies) != 1 {
		t.Fatalf("brief: %+v", brief)
	}
	var full struct {
		Context    model.ContextDossier    `json:"context"`
		WhyBlocked *model.BlockExplanation `json:"why_blocked"`
		DepTree    *model.DepTreeNode      `json:"dep_tree"`
	}
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": dep.Key, "detail": "full", "deps": "up"}, &full)
	if full.Context.Task.Key != dep.Key || full.WhyBlocked == nil || full.DepTree == nil {
		t.Fatalf("full: %+v", full)
	}
	expectToolAppError(t, srv, "ptm_show", map[string]any{"project": "FB", "task": dep.Key, "detail": "huge"}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_show", map[string]any{"project": "FB", "task": dep.Key, "bogus": 1}, model.ErrCodeValidation)
}

func TestFindModes(t *testing.T) {
	srv, _ := feedbackServer(t)
	epic := addTask(t, srv, map[string]any{"title": "Compiler epic", "kind": "epic"})
	a := addTask(t, srv, map[string]any{"title": "Tokenizer work", "parent": epic.Key})
	addTask(t, srv, map[string]any{"title": "Grammar work", "parent": epic.Key, "depends_on": []string{a.Key}})
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key, "flag_stale": "lexer API changed"}, nil)

	var page struct {
		Tasks []model.CompactTask `json:"tasks"`
		Total int                 `json:"total"`
	}
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB", "query": "tokenizer"}, &page)
	if page.Total != 1 || page.Tasks[0].Key != a.Key {
		t.Fatalf("search: %+v", page)
	}
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB", "parent": epic.Key}, &page)
	if page.Total != 2 {
		t.Fatalf("list under parent: %+v", page)
	}
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB", "ready": true}, &page)
	for _, tk := range page.Tasks {
		if tk.Key == a.Key {
			t.Fatalf("stale task listed as ready: %+v", page)
		}
	}
	var groups []compactStaleGroup
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB", "stale": true}, &groups)
	if len(groups) != 1 || groups[0].Tasks[0].Key != a.Key {
		t.Fatalf("stale: %+v", groups)
	}
	var tree []map[string]any
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB", "view": "tree", "max_depth": 0}, &tree)
	if len(tree) != 1 || tree[0]["key"] != epic.Key {
		t.Fatalf("tree: %+v", tree)
	}
	expectToolAppError(t, srv, "ptm_find", map[string]any{"project": "FB", "query": "x", "ready": true}, model.ErrCodeValidation)
}

func TestAuditAndProject(t *testing.T) {
	srv, _ := feedbackServer(t)
	addTask(t, srv, map[string]any{"title": "Something"})
	var audit struct {
		Lint     []model.LintIssue     `json:"lint"`
		Activity []model.ActivityEvent `json:"activity"`
	}
	mustToolJSON(t, srv, "ptm_audit", map[string]any{"project": "FB", "include": []string{"lint", "activity"}}, &audit)
	if audit.Lint == nil || len(audit.Activity) == 0 {
		t.Fatalf("audit: %+v", audit)
	}
	var created model.Project
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "create", "key": "NEW", "name": "New"}, &created)
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "update", "project": "NEW", "description": "d"}, nil)
	var list []model.ProjectSummary
	mustToolJSON(t, srv, "ptm_project", map[string]any{}, &list)
	if len(list) != 2 {
		t.Fatalf("project list: %+v", list)
	}
}

func TestAddSingleBatchAndSplit(t *testing.T) {
	srv, _ := feedbackServer(t)
	one := addTask(t, srv, map[string]any{"title": "Single"})
	var batch multiWriteReply
	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "FB", "tasks": []map[string]any{
		{"tmp_id": "e", "title": "Epic", "kind": "epic"},
		{"title": "Step", "parent": "@e", "depends_on": []string{one.Key}},
	}}, &batch)
	if len(batch.Tasks) != 2 {
		t.Fatalf("batch: %+v", batch)
	}
	var split multiWriteReply
	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "FB", "split": one.Key, "tasks": []string{"A", "B"}, "chain": true}, &split)
	if len(split.Tasks) != 2 {
		t.Fatalf("split: %+v", split)
	}
	expectToolAppError(t, srv, "ptm_add", map[string]any{"project": "FB", "title": "x", "tasks": []string{"y"}}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_add", map[string]any{"project": "FB", "split": one.Key}, model.ErrCodeValidation)
}

func TestAskCreatesDecisionAndBlocks(t *testing.T) {
	srv, _ := feedbackServer(t)
	work := addTask(t, srv, map[string]any{"title": "Implement storage"})
	var ask writeReply
	mustToolJSON(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "Which storage engine?",
		"context": "Affects deployment.", "options": []string{"SQLite", "Postgres"}, "blocks": []string{work.Key}}, &ask)
	var d model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": ask.Key}, &d)
	if d.OwnerRole != model.OwnerUser || d.Kind != model.KindDecision || !strings.Contains(d.Description, "1) SQLite") ||
		!strings.Contains(d.Description, "Affects deployment.") || len(d.Dependents) != 1 {
		t.Fatalf("decision: %+v", d.Task)
	}
	var w model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": work.Key}, &w)
	if w.EffectiveState != model.EffectiveBlockedByDeps {
		t.Fatalf("blocked work: %s", w.EffectiveState)
	}
	// The agent cannot answer it, and an empty question is refused.
	expectToolAppError(t, srv, "ptm_done", map[string]any{"project": "FB", "task": ask.Key, "resolution": "SQLite"}, model.ErrCodeGuardrailUserTask)
	expectToolAppError(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "Bare?"}, model.ErrCodeValidation)
	// A bad blocks entry rolls the whole call back.
	expectToolAppError(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "Q2", "context": "c", "blocks": []string{"FB-999"}}, model.ErrCodeNotFound)
	var page struct{ Total int }
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB", "query": "Q2"}, &page)
	if page.Total != 0 {
		t.Fatal("failed ptm_ask left a task behind")
	}
}

func TestStartReturnsContext(t *testing.T) {
	srv, _ := feedbackServer(t)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add", "title": "Lexer gotcha", "file_refs": []string{"lex/"}}, nil)
	task := addTask(t, srv, map[string]any{"title": "Fix lexer", "file_refs": []string{"lex/scan.go"}})
	var out struct {
		writeReply
		Context model.ContextDossier `json:"context"`
	}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": task.Key}, &out)
	if out.Key != task.Key || out.Status != model.StatusInProgress || out.Context.Task.Key != task.Key ||
		len(out.Context.Notes) != 1 || out.Context.Notes[0].Title != "Lexer gotcha" {
		t.Fatalf("start: %+v", out)
	}
}

func TestDoneLogsWorkAndReportsPossiblyStale(t *testing.T) {
	srv, _ := feedbackServer(t)
	later := addTask(t, srv, map[string]any{"title": "Extend config loader", "file_refs": []string{"internal/config/config.go"}})
	var logged writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "title": "Fix config typo",
		"resolution": "Fixed default path in config.go", "file_refs": []string{"internal/config/config.go:Load"}}, &logged)
	if logged.Status != model.StatusDone || len(logged.PossiblyStale) != 1 || logged.PossiblyStale[0].Key != later.Key {
		t.Fatalf("logged: %+v", logged)
	}
	expectToolAppError(t, srv, "ptm_done", map[string]any{"project": "FB", "title": "No resolution"}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_done", map[string]any{"project": "FB", "title": "x", "task": later.Key, "resolution": "r"}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_done", map[string]any{"project": "FB"}, model.ErrCodeValidation)

	var batch multiWriteReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "items": []map[string]any{{"task": later.Key, "resolution": "done"}}}, &batch)
	if len(batch.Tasks) != 1 || batch.Tasks[0].Status != model.StatusDone {
		t.Fatalf("batch done: %+v", batch)
	}
}

func TestUpdateCombinedIsAtomic(t *testing.T) {
	srv, _ := feedbackServer(t)
	a := addTask(t, srv, map[string]any{"title": "A"})
	b := addTask(t, srv, map[string]any{"title": "B"})
	parent := addTask(t, srv, map[string]any{"title": "Parent"})

	var r writeReply
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": b.Key, "title": "B2", "parent": parent.Key,
		"add_deps": []string{a.Key}, "comment": "rewired", "action": "block", "reason": "vendor", "review_after": "2030-01-01"}, &r)
	var d model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": b.Key}, &d)
	if d.Title != "B2" || d.ParentKey != parent.Key || len(d.Dependencies) != 1 || d.Status != model.StatusBlocked ||
		d.ReviewAfter != "2030-01-01" || len(d.Comments) != 1 {
		t.Fatalf("combined update: %+v", d.Task)
	}

	// A failing part (unknown dependency) leaves everything as it was.
	expectToolAppError(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key, "title": "A2", "add_deps": []string{"FB-999"}}, model.ErrCodeNotFound)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": a.Key}, &d)
	if d.Title != "A" {
		t.Fatalf("partial update applied: %+v", d.Task)
	}
	// Same across items.
	expectToolAppError(t, srv, "ptm_update", map[string]any{"project": "FB", "items": []map[string]any{
		{"task": a.Key, "title": "A3"}, {"task": "FB-999", "title": "nope"}}}, model.ErrCodeNotFound)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": a.Key}, &d)
	if d.Title != "A" {
		t.Fatalf("partial batch applied: %+v", d.Task)
	}

	expectToolAppError(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key, "action": "explode"}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key, "action": "block"}, model.ErrCodeValidation)

	// Staleness round trip and cancel/reopen.
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key, "flag_stale": "API changed"}, nil)
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key, "description": "new plan", "clear_stale": true}, nil)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": a.Key}, &d)
	if d.NeedsUpdate || d.Description != "new plan" {
		t.Fatalf("flag/clear: %+v", d.Task)
	}
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key, "action": "cancel", "reason": "dropped"}, &r)
	if len(r.Warnings) == 0 {
		t.Fatalf("cancel should warn that %s still waits on it: %+v", b.Key, r)
	}
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key, "action": "reopen"}, nil)
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": b.Key, "remove_deps": []string{a.Key}, "action": "unblock"}, nil)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": b.Key}, &d)
	if len(d.Dependencies) != 0 || d.Status != model.StatusTodo {
		t.Fatalf("remove dep + unblock: %+v", d.Task)
	}
}

func TestUpdateActionsKeepUserGuardrails(t *testing.T) {
	srv, _ := feedbackServer(t)
	var ask writeReply
	mustToolJSON(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "Ship it?", "context": "c"}, &ask)
	for _, args := range []map[string]any{
		{"action": "cancel"}, {"action": "block", "reason": "r"}, {"resolution": "yes"}, {"owner_role": "agent"},
	} {
		args["project"], args["task"] = "FB", ask.Key
		expectToolAppError(t, srv, "ptm_update", args, model.ErrCodeGuardrailUserTask)
	}
	expectToolAppError(t, srv, "ptm_delete", map[string]any{"project": "FB", "task": ask.Key}, model.ErrCodeGuardrailUserTask)
}

func TestNoteTool(t *testing.T) {
	srv, _ := feedbackServer(t)
	var n model.Note
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add", "title": "Use t.TempDir", "body": "never the real DB", "tags": []string{"testing"}}, &n)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"action": "update", "id": n.ID, "pinned": true}, &n)
	if !n.Pinned {
		t.Fatalf("update: %+v", n)
	}
	var list struct {
		Notes []model.Note `json:"notes"`
	}
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "query": "real db"}, &list)
	if len(list.Notes) != 1 {
		t.Fatalf("list: %+v", list)
	}
	mustToolJSON(t, srv, "ptm_note", map[string]any{"action": "archive", "id": n.ID}, &n)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB"}, &list)
	if len(list.Notes) != 0 {
		t.Fatalf("archived note listed: %+v", list)
	}
	expectToolAppError(t, srv, "ptm_note", map[string]any{"action": "show"}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add"}, model.ErrCodeValidation)
}

func TestDiscoveredFromMCP(t *testing.T) {
	srv, _ := feedbackServer(t)
	t1 := addTask(t, srv, map[string]any{"title": "Task one"})
	t2 := addTask(t, srv, map[string]any{"title": "Task two"})

	// Zero in-progress -> no discovered_from.
	noInProg := addTask(t, srv, map[string]any{"title": "Added early"})
	var d model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": noInProg.Key}, &d)
	if len(d.References) != 0 {
		t.Fatalf("expected 0 refs with 0 in-progress, got %+v", d.References)
	}

	// One in-progress -> ptm_add, ptm_ask, ptm_done {title} all auto-link discovered_from.
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": t1.Key, "brief": true}, nil)

	added := addTask(t, srv, map[string]any{"title": "Found mid-task"})
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": added.Key}, &d)
	if len(d.References) != 1 || d.References[0].RelationType != model.RelDiscoveredFrom || d.References[0].ToKey != t1.Key {
		t.Fatalf("ptm_add expected discovered_from -> %s, got %+v", t1.Key, d.References)
	}

	var ask writeReply
	mustToolJSON(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "Which flag?", "context": "Found edge case"}, &ask)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": ask.Key}, &d)
	if len(d.References) != 1 || d.References[0].RelationType != model.RelDiscoveredFrom || d.References[0].ToKey != t1.Key {
		t.Fatalf("ptm_ask expected discovered_from -> %s, got %+v", t1.Key, d.References)
	}

	var logged writeReply
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "title": "Quick cleanup", "resolution": "Cleaned up"}, &logged)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": logged.Key}, &d)
	if len(d.References) != 1 || d.References[0].RelationType != model.RelDiscoveredFrom || d.References[0].ToKey != t1.Key {
		t.Fatalf("ptm_done{title} expected discovered_from -> %s, got %+v", t1.Key, d.References)
	}

	// Two in-progress -> no auto-link, explicit still works.
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": t2.Key, "brief": true}, nil)
	ambig := addTask(t, srv, map[string]any{"title": "Two active"})
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": ambig.Key}, &d)
	if len(d.References) != 0 {
		t.Fatalf("expected 0 refs with 2 in-progress, got %+v", d.References)
	}
	explicit := addTask(t, srv, map[string]any{
		"title": "Explicit ref",
		"refs":  []map[string]any{{"to": t2.Key, "relation_type": "discovered_from"}},
	})
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": explicit.Key}, &d)
	if len(d.References) != 1 || d.References[0].RelationType != model.RelDiscoveredFrom || d.References[0].ToKey != t2.Key {
		t.Fatalf("expected explicit discovered_from -> %s, got %+v", t2.Key, d.References)
	}
}

func TestSelfClearingWaitMCP(t *testing.T) {
	srv, _ := feedbackServer(t)
	task := addTask(t, srv, map[string]any{"title": "Wait on date"})

	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"project":     "FB",
		"task":        task.Key,
		"action":      "block",
		"wait_kind":   "date",
		"wait_target": "2020-01-01",
	}, nil)

	var found struct {
		Tasks []taskSummary `json:"tasks"`
	}
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB", "ready": true}, &found)
	if len(found.Tasks) != 1 || found.Tasks[0].Key != task.Key {
		t.Fatalf("expected %s to auto-clear and appear in ptm_find ready, got %+v", task.Key, found.Tasks)
	}
}

func TestRollupMCP(t *testing.T) {
	srv, _ := feedbackServer(t)
	epic := addTask(t, srv, map[string]any{"title": "Epic", "kind": "epic"})
	c1 := addTask(t, srv, map[string]any{"title": "Child 1", "parent": epic.Key})
	c2 := addTask(t, srv, map[string]any{"title": "Child 2", "parent": epic.Key})
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": c1.Key, "resolution": "did 1"}, nil)
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": c2.Key, "resolution": "did 2"}, nil)

	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": epic.Key, "action": "rollup"}, nil)

	var d model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": epic.Key}, &d)
	if !strings.Contains(d.Resolution, c1.Key) || !strings.Contains(d.Resolution, c2.Key) {
		t.Fatalf("expected rolled-up summary on epic, got %q", d.Resolution)
	}

	var defList, allList struct {
		Tasks []taskSummary `json:"tasks"`
	}
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB"}, &defList)
	if len(defList.Tasks) != 1 || defList.Tasks[0].Key != epic.Key {
		t.Fatalf("expected only epic in default ptm_find, got %+v", defList.Tasks)
	}
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB", "include_rolled_up": true}, &allList)
	if len(allList.Tasks) != 3 {
		t.Fatalf("expected 3 tasks with include_rolled_up:true, got %+v", allList.Tasks)
	}
}

// PTM-153: writes to an archived project fail with PROJECT_ARCHIVED; unarchiving restores them.
func TestArchivedProjectRefusesWritesOverMCP(t *testing.T) {
	srv, _ := feedbackServer(t)
	addTask(t, srv, map[string]any{"title": "Before archive"})
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "update", "project": "FB", "archived": true}, nil)
	ae := expectToolAppError(t, srv, "ptm_add", map[string]any{"project": "FB", "title": "After archive"}, model.ErrCodeProjectArchived)
	if !strings.Contains(ae.Hint, "archived: false") {
		t.Fatalf("hint should explain how to unarchive over MCP: %+v", ae)
	}
	expectToolAppError(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add", "title": "N"}, model.ErrCodeProjectArchived)
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "update", "project": "FB", "archived": false}, nil)
	addTask(t, srv, map[string]any{"title": "After unarchive"})
}
