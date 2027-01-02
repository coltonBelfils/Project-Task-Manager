package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"ptm/docs"
	"ptm/internal/model"
	"ptm/internal/store"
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
	var eff struct {
		Efficiency *model.EfficiencyReport `json:"efficiency"`
		Lint       []model.LintIssue       `json:"lint"`
	}
	mustToolJSON(t, srv, "ptm_audit", map[string]any{"project": "FB", "include": []string{"efficiency"}}, &eff)
	if eff.Efficiency == nil || eff.Efficiency.Rows == nil || eff.Lint != nil {
		t.Fatalf("efficiency: %+v", eff)
	}
	mustToolJSON(t, srv, "ptm_audit", map[string]any{"all_projects": true, "include": []string{"efficiency"}}, &eff)
	var cost struct {
		Cost *model.CostReport `json:"cost"`
	}
	mustToolJSON(t, srv, "ptm_audit", map[string]any{"project": "FB", "include": []string{"cost"}}, &cost)
	if cost.Cost == nil || cost.Cost.Rows == nil || cost.Cost.Note == "" {
		t.Fatalf("cost: %+v", cost)
	}
	expectToolAppError(t, srv, "ptm_audit", map[string]any{"project": "FB", "include": []string{"bogus"}}, model.ErrCodeValidation)
	var created model.Project
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "create", "key": "NEW", "name": "New"}, &created)
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "update", "project": "NEW", "description": "d"}, nil)
	var list []model.ProjectSummary
	mustToolJSON(t, srv, "ptm_project", map[string]any{}, &list)
	if len(list) != 2 {
		t.Fatalf("project list: %+v", list)
	}
}

// A padded action must run the action it names: these used to fall through to delete (PTM-827).
func TestProjectLifecycleTrimsAction(t *testing.T) {
	srv, _ := feedbackServer(t)
	projectKeys := func() []string {
		var list []model.ProjectSummary
		mustToolJSON(t, srv, "ptm_project", map[string]any{"include_archived": true}, &list)
		var keys []string
		for _, p := range list {
			keys = append(keys, p.Key)
		}
		slices.Sort(keys)
		return keys
	}
	expectKeys := func(after string, want ...string) {
		t.Helper()
		if got := projectKeys(); !slices.Equal(got, want) {
			t.Fatalf("projects after %s: %v, want %v", after, got, want)
		}
	}
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "create", "key": "TMP", "name": "Tmp"}, nil)
	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "TMP", "title": "One"}, nil)

	var r model.ProjectRemoval
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": " reset ", "project": "TMP", "confirm": "TMP", "by_user": true}, &r)
	if r.DryRun || r.Counts.Tasks != 1 {
		t.Fatalf("padded reset: %+v", r)
	}
	expectKeys("reset", "FB", "TMP")

	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": " rename ", "project": "TMP", "key": "NEW"}, nil)
	expectKeys("rename", "FB", "NEW")

	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "NEW", "title": "Two"}, nil)
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": " merge ", "project": "NEW", "into": "FB"}, nil)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"task": "FB-1"}, nil)

	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": " delete ", "project": "NEW", "confirm": "NEW", "by_user": true}, nil)
	expectKeys("delete", "FB")

	// Nothing but "delete" may delete, even if the dispatch above it changes.
	for _, action := range []string{"", "bogus", " delete "} {
		_, err := srv.projectLifecycle(context.Background(), projectLifecycleArgs{Action: action, Project: "FB", Confirm: "FB", ByUser: true})
		var appErr *model.AppError
		if !errors.As(err, &appErr) || appErr.Code != model.ErrCodeValidation {
			t.Fatalf("projectLifecycle(%q): %v, want a validation error", action, err)
		}
	}
	expectKeys("unknown actions", "FB")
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

func TestUpdateReleaseReturnsStartedTaskToTodo(t *testing.T) {
	srv, _ := feedbackServer(t)
	a := addTask(t, srv, map[string]any{"project": "FB", "title": "Looked easy"})
	expectToolAppError(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key, "action": "release"}, model.ErrCodeValidation)
	var started struct {
		Agent string `json:"agent"`
	}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": a.Key}, &started)
	var r writeReply
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key, "action": "release", "reason": "needs a design change", "comment": "found X", "agent": started.Agent}, &r)
	if r.Status != model.StatusTodo {
		t.Fatalf("release: %+v", r)
	}
	var d model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": a.Key}, &d)
	if d.Status != model.StatusTodo || len(d.Comments) != 1 {
		t.Fatalf("after release: %+v comments=%d", d.Task, len(d.Comments))
	}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": a.Key}, nil)
}

func TestResolveAmendsAnsweredDecision(t *testing.T) {
	srv, _ := feedbackServer(t)
	var ask writeReply
	mustToolJSON(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "Ship it?", "context": "c"}, &ask)
	dep := addTask(t, srv, map[string]any{"title": "Ship", "depends_on": []string{ask.Key}})
	mustToolJSON(t, srv, "ptm_resolve", map[string]any{"project": "FB", "task": ask.Key, "resolution": "Yes", "by_user": true}, nil)
	expectToolAppError(t, srv, "ptm_resolve", map[string]any{"project": "FB", "task": ask.Key, "resolution": "No"}, model.ErrCodeGuardrailUserTask)
	var r writeReply
	mustToolJSON(t, srv, "ptm_resolve", map[string]any{"project": "FB", "task": ask.Key, "resolution": "Yes, but Friday", "by_user": true}, &r)
	if len(r.FlaggedStale) != 1 || r.FlaggedStale[0] != dep.Key {
		t.Fatalf("flagged: %+v", r)
	}
	var d model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": ask.Key}, &d)
	if !strings.HasPrefix(d.Resolution, "Yes\n\nAmended ") || !strings.HasSuffix(d.Resolution, "Yes, but Friday") {
		t.Fatalf("resolution: %q", d.Resolution)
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

func TestGlobalNotesAndCraftGuideMCP(t *testing.T) {
	srv, _ := feedbackServer(t)
	if err := srv.store.EnsureBuiltinNotes(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Agent cannot create a global note without by_user.
	expectToolAppError(t, srv, "ptm_note", map[string]any{"action": "add", "global": true, "title": "Std"}, model.ErrCodeForbidden)
	var g model.Note
	mustToolJSON(t, srv, "ptm_note", map[string]any{
		"action": "add", "global": true, "by_user": true,
		"title": "Team style", "body": "global-style-body", "audience": "lead", "pinned": true,
	}, &g)
	if !g.Global || g.Audience != model.NoteAudienceLead || !g.Pinned {
		t.Fatalf("unexpected global note: %+v", g)
	}
	var list struct {
		Notes []model.Note `json:"notes"`
	}
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "include_global": true}, &list)
	if len(list.Notes) < 4 {
		t.Fatalf("expected built-ins + added global note, got %d", len(list.Notes))
	}
	// Find seeded engineering-craft note, customize, then reset via MCP.
	mustToolJSON(t, srv, "ptm_note", map[string]any{"global": true}, &list)
	var craft model.Note
	for _, n := range list.Notes {
		if n.BuiltinKey == "engineering-craft" {
			craft = n
		}
	}
	if craft.ID == 0 {
		t.Fatalf("missing engineering-craft built-in in %+v", list.Notes)
	}
	// Global notes stay reachable even when project is passed without global: true.
	var shownGlobal model.Note
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "show", "id": craft.ID}, &shownGlobal)
	if !shownGlobal.Global || shownGlobal.ID != craft.ID {
		t.Fatalf("show global note with project scope: %+v", shownGlobal)
	}
	expectToolAppError(t, srv, "ptm_note", map[string]any{"action": "update", "id": craft.ID, "body": "no"}, model.ErrCodeForbidden)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"action": "update", "id": craft.ID, "body": "custom", "by_user": true}, &craft)
	if !craft.Customized {
		t.Fatalf("expected customized=true: %+v", craft)
	}
	expectToolAppError(t, srv, "ptm_note", map[string]any{"action": "reset", "id": craft.ID}, model.ErrCodeForbidden)
	var reset model.Note
	mustToolJSON(t, srv, "ptm_note", map[string]any{"action": "reset", "id": craft.ID, "by_user": true}, &reset)
	if reset.Customized || reset.Body == "custom" {
		t.Fatalf("expected reset built-in: %+v", reset)
	}
	// Archive & restore with by_user.
	var archived model.Note
	mustToolJSON(t, srv, "ptm_note", map[string]any{"action": "archive", "id": g.ID, "by_user": true}, &archived)
	if !archived.Archived {
		t.Fatalf("expected archived: %+v", archived)
	}
	var restored model.Note
	mustToolJSON(t, srv, "ptm_note", map[string]any{"action": "restore", "id": g.ID, "by_user": true}, &restored)
	if restored.Archived {
		t.Fatalf("expected restored: %+v", restored)
	}
	// Mute/unmute for FB.
	var muted model.Note
	mustToolJSON(t, srv, "ptm_note", map[string]any{"action": "mute", "project": "FB", "id": g.ID, "by_user": true}, &muted)
	if !muted.Muted {
		t.Fatalf("expected muted: %+v", muted)
	}
	var unmuted model.Note
	mustToolJSON(t, srv, "ptm_note", map[string]any{"action": "unmute", "project": "FB", "id": g.ID, "by_user": true}, &unmuted)
	if unmuted.Muted {
		t.Fatalf("expected unmuted: %+v", unmuted)
	}

	// ptm_next shows lead craft note (not worker/review); ptm_start collapses it via SeenNotes.
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "join", "name": "tester"}, nil)
	tk := addTask(t, srv, map[string]any{"title": "Check notes"})
	var next struct {
		Notes []model.Note `json:"notes"`
	}
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB", "agent": "tester"}, &next)
	var sawCraft bool
	for _, n := range next.Notes {
		if n.Title == "Engineering Craft & Ownership" {
			sawCraft = true
		}
		if n.Title == "Worker Craft Standard" || n.Title == "Review Craft Rubric" {
			t.Errorf("ptm_next leaked non-lead note %q", n.Title)
		}
	}
	if !sawCraft {
		t.Fatalf("ptm_next missing Engineering Craft & Ownership: %+v", next.Notes)
	}
	var started struct {
		Context struct {
			Notes      []model.Note `json:"notes"`
			NoteTitles []string     `json:"note_titles"`
		} `json:"context"`
	}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": tk.Key, "agent": "tester"}, &started)
	for _, n := range started.Context.Notes {
		if n.Title == "Engineering Craft & Ownership" || n.Title == "Worker Craft Standard" || n.Title == "Review Craft Rubric" {
			t.Errorf("ptm_start repeated or leaked note %q in full", n.Title)
		}
	}
	titles := strings.Join(started.Context.NoteTitles, "\n")
	if !strings.Contains(titles, "Engineering Craft & Ownership") || !strings.Contains(titles, "shown earlier this session") {
		t.Fatalf("ptm_start should collapse craft note to title: %v", started.Context.NoteTitles)
	}
	if strings.Contains(titles, "Worker Craft Standard") || strings.Contains(titles, "Review Craft Rubric") {
		t.Fatalf("ptm_start leaked worker/review note titles: %v", started.Context.NoteTitles)
	}

	// ptm_guide {topic: "craft"} serves compact playbook index without frontmatter.
	var guide struct {
		Topic   string `json:"topic"`
		Skill   string `json:"skill"`
		Content string `json:"content"`
	}
	mustToolJSON(t, srv, "ptm_guide", map[string]any{"topic": "craft"}, &guide)
	if guide.Topic != "craft" || strings.HasPrefix(guide.Content, "---") || !strings.Contains(guide.Content, "ptm_guide {skill:") {
		t.Fatalf("unexpected craft guide index: %+v", guide)
	}
	for _, name := range docs.CraftSkillNames() {
		if !strings.Contains(guide.Content, "`"+name+"`") {
			t.Errorf("craft guide index missing skill %q:\n%s", name, guide.Content)
		}
		var sg struct {
			Skill   string `json:"skill"`
			Content string `json:"content"`
		}
		mustToolJSON(t, srv, "ptm_guide", map[string]any{"skill": name}, &sg)
		if sg.Skill != name || strings.TrimSpace(sg.Content) == "" || strings.HasPrefix(sg.Content, "---") {
			t.Errorf("ptm_guide {skill: %q} returned invalid response: %+v", name, sg)
		}
	}
	expectToolAppError(t, srv, "ptm_guide", map[string]any{"skill": "bogus"}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_guide", map[string]any{"topic": "craft", "skill": "testing-craft"}, model.ErrCodeValidation)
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

func TestGHWaitTargetValidationMCP(t *testing.T) {
	srv, _ := feedbackServer(t)
	task := addTask(t, srv, map[string]any{"title": "Wait on GH"})

	invalid := []string{"--web", "o/r#--help", "-1", "evil repo#1", "--repo/x#1"}
	valid := []string{"123", "owner/repo#123"}

	for _, kind := range []string{"gh_pr", "gh_run"} {
		for _, target := range invalid {
			expectToolAppError(t, srv, "ptm_update", map[string]any{
				"project":     "FB",
				"task":        task.Key,
				"action":      "block",
				"wait_kind":   kind,
				"wait_target": target,
			}, model.ErrCodeValidation)
		}
		for _, target := range valid {
			mustToolJSON(t, srv, "ptm_update", map[string]any{
				"project":     "FB",
				"task":        task.Key,
				"action":      "block",
				"wait_kind":   kind,
				"wait_target": target,
			}, nil)
			var d model.TaskDetail
			mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": task.Key}, &d)
			if d.Status != model.StatusBlocked || d.WaitKind != model.WaitKind(kind) || d.WaitTarget != target {
				t.Fatalf("kind=%s target=%q: got status=%s wait=(%q,%q)", kind, target, d.Status, d.WaitKind, d.WaitTarget)
			}
			mustToolJSON(t, srv, "ptm_update", map[string]any{
				"project": "FB",
				"task":    task.Key,
				"action":  "unblock",
			}, nil)
		}
	}
}

func TestGHWaitTerminalFailureMCP(t *testing.T) {
	srv, _ := feedbackServer(t)
	prTask := addTask(t, srv, map[string]any{"title": "Wait on closed PR"})
	runTask := addTask(t, srv, map[string]any{"title": "Wait on failed run"})

	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"project":     "FB",
		"task":        prTask.Key,
		"action":      "block",
		"wait_kind":   "gh_pr",
		"wait_target": "owner/repo#77",
	}, nil)
	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"project":     "FB",
		"task":        runTask.Key,
		"action":      "block",
		"wait_kind":   "gh_run",
		"wait_target": "888",
	}, nil)

	srv.store.SetWaitChecker(store.LocalWaitChecker{
		RunGH: func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) < 3 {
				return nil, errors.New("unexpected gh args")
			}
			switch args[0] {
			case "pr":
				if args[2] == "77" {
					return []byte(`{"state":"CLOSED","mergedAt":""}`), nil
				}
			case "run":
				if args[2] == "888" {
					return []byte(`{"status":"completed","conclusion":"failure"}`), nil
				}
			}
			return nil, errors.New("unexpected gh target")
		},
	})

	type nextResp struct {
		ReadyAgent   []model.CompactTask `json:"ready_agent"`
		DueForReview []struct {
			model.CompactTask
			BlockedReason string `json:"blocked_reason,omitempty"`
		} `json:"due_for_review"`
	}

	var next1 nextResp
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, &next1)
	if len(next1.ReadyAgent) != 0 {
		t.Fatalf("expected 0 ready_agent tasks, got %+v", next1.ReadyAgent)
	}
	if len(next1.DueForReview) != 2 {
		t.Fatalf("expected 2 due_for_review tasks, got %+v", next1.DueForReview)
	}
	dueByKey := map[string]string{}
	for _, d := range next1.DueForReview {
		dueByKey[d.Key] = d.BlockedReason
	}
	if dueByKey[prTask.Key] != "GitHub PR owner/repo#77 closed without merging" {
		t.Fatalf("PR blocked_reason=%q", dueByKey[prTask.Key])
	}
	if dueByKey[runTask.Key] != "GitHub Actions run 888 completed with conclusion failure" {
		t.Fatalf("run blocked_reason=%q", dueByKey[runTask.Key])
	}

	// Second ptm_next call must not add duplicate comments.
	var next2 nextResp
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, &next2)
	if len(next2.DueForReview) != 2 {
		t.Fatalf("expected 2 due_for_review tasks on second ptm_next, got %+v", next2.DueForReview)
	}

	for _, key := range []string{prTask.Key, runTask.Key} {
		var d model.TaskDetail
		mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": key}, &d)
		if d.Status != model.StatusBlocked {
			t.Fatalf("%s: expected blocked, got %s", key, d.Status)
		}
		if len(d.Comments) != 1 {
			t.Fatalf("%s: expected 1 comment, got %+v", key, d.Comments)
		}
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

func TestCompactUserItemsAndIncludeNotes(t *testing.T) {
	srv, _ := feedbackServer(t)
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "update", "project": "FB", "description": "secret-project-desc"}, nil)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add", "title": "Pinned rule", "body": "pinned-body-text", "pinned": true}, nil)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add", "title": "Lexer gotcha", "body": "lexer-body-text", "file_refs": []string{"lex/"}}, nil)

	var ask writeReply
	mustToolJSON(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "Which DB?", "context": "verbose-decision-context", "options": []string{"SQLite", "Postgres"}}, &ask)
	for i := range 7 {
		addTask(t, srv, map[string]any{"title": "Waiter " + string(rune('A'+i)), "depends_on": []string{ask.Key}})
	}

	// Default compact ptm_next omits user-task descriptions and caps waiting_tasks at 5.
	compactRaw := rawTool(t, srv, "ptm_next", map[string]any{"project": "FB"})
	if strings.Contains(compactRaw, "verbose-decision-context") {
		t.Fatalf("compact ptm_next should omit user-task description: %s", compactRaw)
	}
	if !strings.Contains(compactRaw, "pinned-body-text") {
		t.Fatalf("default ptm_next should include pinned notes: %s", compactRaw)
	}
	var next compactNext
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, &next)
	if len(next.BlockingUser) != 1 || next.BlockingUser[0].WaitingCount != 7 || len(next.BlockingUser[0].WaitingTasks) != 5 {
		t.Fatalf("expected waiting_count=7 and waiting_tasks capped at 5, got %+v", next.BlockingUser)
	}

	// ptm_next {include_notes: false} omits notes; compact:false and section:user retain description.
	noNotesNext := rawTool(t, srv, "ptm_next", map[string]any{"project": "FB", "include_notes": false})
	if strings.Contains(noNotesNext, "pinned-body-text") {
		t.Fatalf("ptm_next include_notes:false should omit notes: %s", noNotesNext)
	}
	if got := rawTool(t, srv, "ptm_next", map[string]any{"project": "FB", "compact": false}); !strings.Contains(got, "verbose-decision-context") {
		t.Fatalf("ptm_next compact:false should include description: %s", got)
	}
	if got := rawTool(t, srv, "ptm_next", map[string]any{"project": "FB", "section": "user"}); !strings.Contains(got, "verbose-decision-context") {
		t.Fatalf("ptm_next section:user should include description: %s", got)
	}

	// ptm_show detail:full trims project metadata and supports include_notes:false -> note_titles.
	work := addTask(t, srv, map[string]any{"title": "Lexer fix", "file_refs": []string{"lex/scan.go"}})
	showFullRaw := rawTool(t, srv, "ptm_show", map[string]any{"project": "FB", "task": work.Key, "detail": "full"})
	if strings.Contains(showFullRaw, "secret-project-desc") || strings.Contains(showFullRaw, "root_path") {
		t.Fatalf("ptm_show full should trim project metadata: %s", showFullRaw)
	}
	if !strings.Contains(showFullRaw, "pinned-body-text") || !strings.Contains(showFullRaw, "lexer-body-text") {
		t.Fatalf("ptm_show full should include notes by default: %s", showFullRaw)
	}

	showNoNotesRaw := rawTool(t, srv, "ptm_show", map[string]any{"project": "FB", "task": work.Key, "detail": "full", "include_notes": false})
	if strings.Contains(showNoNotesRaw, "pinned-body-text") || strings.Contains(showNoNotesRaw, "lexer-body-text") {
		t.Fatalf("ptm_show include_notes:false should omit note bodies: %s", showNoNotesRaw)
	}
	var showNoNotes struct {
		Context shapedContext `json:"context"`
	}
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": work.Key, "detail": "full", "include_notes": false}, &showNoNotes)
	if showNoNotes.Context.Project.Key != "FB" || len(showNoNotes.Context.NoteTitles) != 2 ||
		!strings.Contains(strings.Join(showNoNotes.Context.NoteTitles, "\n"), "Pinned rule (pinned)") ||
		!strings.Contains(strings.Join(showNoNotes.Context.NoteTitles, "\n"), "Lexer gotcha") {
		t.Fatalf("unexpected shaped context without notes: %+v", showNoNotes.Context)
	}

	// ptm_start respects include_notes:false and trims context.project too.
	startNoNotesRaw := rawTool(t, srv, "ptm_start", map[string]any{"project": "FB", "task": work.Key, "include_notes": false})
	if strings.Contains(startNoNotesRaw, "secret-project-desc") || strings.Contains(startNoNotesRaw, "pinned-body-text") || !strings.Contains(startNoNotesRaw, `"note_titles"`) {
		t.Fatalf("ptm_start include_notes:false unexpected reply: %s", startNoNotesRaw)
	}
}

func TestVerifyCmdsAndFileScopePolicyMCP(t *testing.T) {
	srv, _ := feedbackServer(t)

	// 1. Single ptm_add round-trips via ptm_show (brief and full) and ptm_start.
	t1 := addTask(t, srv, map[string]any{
		"title":             "Single verify task",
		"file_refs":         []string{"internal/mcp/tools.go"},
		"verify_cmds":       []string{"go vet ./...", "go test ./internal/mcp"},
		"file_scope_policy": "strict",
	})

	var brief model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": t1.Key}, &brief)
	if !slices.Equal(brief.VerifyCmds, []string{"go vet ./...", "go test ./internal/mcp"}) || brief.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("ptm_show brief got cmds=%v policy=%q", brief.VerifyCmds, brief.FileScopePolicy)
	}

	var full struct {
		Context shapedContext `json:"context"`
	}
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": t1.Key, "detail": "full"}, &full)
	if !slices.Equal(full.Context.Task.VerifyCmds, []string{"go vet ./...", "go test ./internal/mcp"}) || full.Context.Task.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("ptm_show full got cmds=%v policy=%q", full.Context.Task.VerifyCmds, full.Context.Task.FileScopePolicy)
	}

	var started struct {
		Task    model.Task    `json:"task"`
		Context shapedContext `json:"context"`
	}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": t1.Key, "verbose": true}, &started)
	if !slices.Equal(started.Task.VerifyCmds, []string{"go vet ./...", "go test ./internal/mcp"}) || started.Task.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("ptm_start verbose task got cmds=%v policy=%q", started.Task.VerifyCmds, started.Task.FileScopePolicy)
	}
	if !slices.Equal(started.Context.Task.VerifyCmds, []string{"go vet ./...", "go test ./internal/mcp"}) || started.Context.Task.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("ptm_start context.task got cmds=%v policy=%q", started.Context.Task.VerifyCmds, started.Context.Task.FileScopePolicy)
	}

	// 2. ptm_update edits verify_cmds alone, file_scope_policy alone, items:[], clears, and rejects invalid policy.
	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"project":     "FB",
		"task":        t1.Key,
		"verify_cmds": []string{"make test"},
	}, nil)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": t1.Key}, &brief)
	if !slices.Equal(brief.VerifyCmds, []string{"make test"}) || brief.FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("after verify_cmds update got cmds=%v policy=%q", brief.VerifyCmds, brief.FileScopePolicy)
	}

	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"project":           "FB",
		"task":              t1.Key,
		"file_scope_policy": "warn",
	}, nil)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": t1.Key}, &brief)
	if !slices.Equal(brief.VerifyCmds, []string{"make test"}) || brief.FileScopePolicy != model.FileScopeWarn {
		t.Fatalf("after file_scope_policy update got cmds=%v policy=%q", brief.VerifyCmds, brief.FileScopePolicy)
	}

	expectToolAppError(t, srv, "ptm_update", map[string]any{
		"project":           "FB",
		"task":              t1.Key,
		"file_scope_policy": "always",
	}, model.ErrCodeValidation)

	// 3. ptm_add batch and split rich objects, plus ptm_find fields projection.
	var batchReply multiWriteReply
	mustToolJSON(t, srv, "ptm_add", map[string]any{
		"project": "FB",
		"verbose": true,
		"tasks": []any{
			map[string]any{"tmp_id": "p", "title": "Parent epic", "kind": "epic"},
			map[string]any{
				"title":             "Batch verify",
				"parent":            "@p",
				"verify_cmds":       []string{"go test ./internal/store"},
				"file_scope_policy": "off",
			},
		},
	}, &batchReply)
	if !slices.Equal(batchReply.Full[1].VerifyCmds, []string{"go test ./internal/store"}) || batchReply.Full[1].FileScopePolicy != model.FileScopeOff {
		t.Fatalf("batch add got cmds=%v policy=%q", batchReply.Full[1].VerifyCmds, batchReply.Full[1].FileScopePolicy)
	}

	splitParent := addTask(t, srv, map[string]any{"title": "Split target"})
	var splitReply multiWriteReply
	mustToolJSON(t, srv, "ptm_add", map[string]any{
		"project": "FB",
		"split":   splitParent.Key,
		"verbose": true,
		"tasks": []any{
			map[string]any{
				"title":             "Split A",
				"verify_cmds":       []string{"go vet ./internal/mcp"},
				"file_scope_policy": "strict",
			},
			map[string]any{"title": "Split B"},
		},
	}, &splitReply)
	if !slices.Equal(splitReply.Full[0].VerifyCmds, []string{"go vet ./internal/mcp"}) || splitReply.Full[0].FileScopePolicy != model.FileScopeStrict {
		t.Fatalf("split[0] got cmds=%v policy=%q", splitReply.Full[0].VerifyCmds, splitReply.Full[0].FileScopePolicy)
	}
	if len(splitReply.Full[1].VerifyCmds) != 0 || splitReply.Full[1].FileScopePolicy != model.FileScopeUnset {
		t.Fatalf("split[1] got cmds=%v policy=%q", splitReply.Full[1].VerifyCmds, splitReply.Full[1].FileScopePolicy)
	}

	// Clear t1 and update split child via items:[...].
	mustToolJSON(t, srv, "ptm_update", map[string]any{
		"project": "FB",
		"items": []any{
			map[string]any{"task": t1.Key, "verify_cmds": []string{}, "file_scope_policy": "none"},
			map[string]any{"task": splitReply.Tasks[1].Key, "verify_cmds": []string{"make vet"}, "file_scope_policy": "warn"},
		},
	}, nil)
	var clearedBrief model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": t1.Key}, &clearedBrief)
	if len(clearedBrief.VerifyCmds) != 0 || clearedBrief.FileScopePolicy != model.FileScopeUnset {
		t.Fatalf("after items clear got cmds=%v policy=%q", clearedBrief.VerifyCmds, clearedBrief.FileScopePolicy)
	}

	var found struct {
		Tasks []map[string]any `json:"tasks"`
	}
	mustToolJSON(t, srv, "ptm_find", map[string]any{
		"project": "FB",
		"fields":  []string{"verify_cmds", "file_scope_policy"},
	}, &found)
	var sawSplitB bool
	for _, row := range found.Tasks {
		if row["key"] == splitReply.Tasks[1].Key {
			sawSplitB = true
			if row["file_scope_policy"] != "warn" {
				t.Fatalf("ptm_find fields missing file_scope_policy: %+v", row)
			}
		}
	}
	if !sawSplitB {
		t.Fatalf("ptm_find did not include %s", splitReply.Tasks[1].Key)
	}

	// 4. ptm://schema has every enum.
	res, rpcErr := srv.readResource(t.Context(), "ptm://schema")
	if rpcErr != nil {
		t.Fatalf("readResource ptm://schema: %v", rpcErr)
	}
	for _, enum := range []string{"file_scope_policy", "effective_state", "wait_kind"} {
		if !strings.Contains(res.Text, `"`+enum+`"`) {
			t.Errorf("ptm://schema has no %s enum: %s", enum, res.Text)
		}
	}
}

// An action bumps the task's version, so expected_version is checked once, before it (PTM-900).
func TestUpdateChecksExpectedVersionBeforeItsAction(t *testing.T) {
	srv, _ := feedbackServer(t)
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "join", "name": "alice"}, nil)
	show := func(key string) model.TaskDetail {
		t.Helper()
		var d model.TaskDetail
		mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": key}, &d)
		return d
	}
	update := func(key, action string, version int64, title string) map[string]any {
		return map[string]any{"project": "FB", "task": key, "agent": "alice", "action": action, "expected_version": version, "title": title}
	}
	for _, c := range []struct {
		action string
		setup  func(key string)
		before model.Status
		after  model.Status
	}{
		{"reopen", func(key string) {
			mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": key, "resolution": "did it"}, nil)
		}, model.StatusDone, model.StatusTodo},
		{"unblock", func(key string) {
			mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": key, "action": "block", "reason": "vendor"}, nil)
		}, model.StatusBlocked, model.StatusTodo},
		{"release", func(key string) {
			mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": key, "agent": "alice", "brief": true}, nil)
		}, model.StatusInProgress, model.StatusTodo},
	} {
		key := addTask(t, srv, map[string]any{"title": "Task to " + c.action}).Key
		c.setup(key)
		was := show(key)
		if was.Task.Status != c.before {
			t.Fatalf("%s: set up as %s", c.action, was.Task.Status)
		}
		expectToolAppError(t, srv, "ptm_update", update(key, c.action, was.Task.Version-1, "from an old version"), model.ErrCodeVersionMismatch)
		if d := show(key); d.Task.Status != c.before || d.Task.Version != was.Task.Version || d.Task.Title != was.Task.Title {
			t.Fatalf("%s with an old version changed the task: %+v", c.action, d.Task)
		}
		mustToolJSON(t, srv, "ptm_update", update(key, c.action, was.Task.Version, "after "+c.action), nil)
		if d := show(key); d.Task.Status != c.after || d.Task.Title != "after "+c.action {
			t.Fatalf("%s with the current version: %+v", c.action, d.Task)
		}
	}

	// It guards every kind of change, not only field edits.
	key := addTask(t, srv, map[string]any{"title": "Commented"}).Key
	stale := map[string]any{"project": "FB", "task": key, "comment": "late", "expected_version": 99}
	expectToolAppError(t, srv, "ptm_update", stale, model.ErrCodeVersionMismatch)
	if d := show(key); len(d.Comments) != 0 {
		t.Fatalf("a refused update left its comment: %+v", d.Comments)
	}
}

// PTM-897: reopening says which tasks were built on the old outcome, and can flag them.
func TestReopenNamesOrFlagsDependents(t *testing.T) {
	srv, _ := feedbackServer(t)
	a := addTask(t, srv, map[string]any{"title": "A"})
	b := addTask(t, srv, map[string]any{"title": "B", "depends_on": []string{a.Key}})
	c := addTask(t, srv, map[string]any{"title": "C", "depends_on": []string{a.Key}})
	done := func(key string) {
		mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": key, "resolution": "port 80"}, nil)
	}
	done(a.Key)
	done(b.Key)
	type reply struct {
		Warnings     []string `json:"warnings"`
		FlaggedStale []string `json:"flagged_stale"`
	}
	for _, tool := range []string{"ptm_update", "ptm_reopen"} {
		args := map[string]any{"project": "FB", "task": a.Key}
		if tool == "ptm_update" {
			args["action"] = "reopen"
		}
		var got reply
		mustToolJSON(t, srv, tool, args, &got)
		if w := strings.Join(got.Warnings, " "); !strings.Contains(w, "old outcome: "+b.Key) || !strings.Contains(w, "again: "+c.Key) || len(got.FlaggedStale) != 0 {
			t.Errorf("%s: %+v", tool, got)
		}
		done(a.Key)
	}
	var got reply
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": a.Key, "action": "reopen", "flag_dependents": true}, &got)
	slices.Sort(got.FlaggedStale)
	if !slices.Equal(got.FlaggedStale, []string{b.Key, c.Key}) || strings.Contains(strings.Join(got.Warnings, " "), "outcome") {
		t.Errorf("flag_dependents: %+v", got)
	}
	var detail model.TaskDetail
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": a.Key}, &detail)
	if len(detail.Comments) == 0 || !strings.Contains(detail.Comments[len(detail.Comments)-1].Body, "port 80") {
		t.Errorf("the old resolution is not shown: %+v", detail.Comments)
	}
}

// PTM-950: ptm_next keeps a decision below a blocked epic and says what blocks the epic.
func TestNextShowsADecisionUnderABlockedEpic(t *testing.T) {
	srv, _ := feedbackServer(t)
	epic := addTask(t, srv, map[string]any{"title": "Epic"})
	d := addTask(t, srv, map[string]any{"title": "Which one?", "description": "1 or 2", "kind": "decision", "owner_role": "user", "parent": epic.Key})
	addTask(t, srv, map[string]any{"title": "Work", "parent": epic.Key, "depends_on": []string{d.Key}})
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": epic.Key, "action": "block", "reason": "vendor"}, nil)
	var next struct {
		BlockingUser []struct {
			Key        string             `json:"key"`
			UnderBlock *model.ParentBlock `json:"under_block"`
		} `json:"blocking_user"`
	}
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, &next)
	if len(next.BlockingUser) != 1 || next.BlockingUser[0].Key != d.Key || next.BlockingUser[0].UnderBlock == nil ||
		*next.BlockingUser[0].UnderBlock != (model.ParentBlock{Key: epic.Key, Reason: "vendor"}) {
		t.Fatalf("blocking_user = %+v", next.BlockingUser)
	}
}

// PTM-903: ptm_show and the audit say why a wait stays blocked, in every detail level.
func TestShowSaysWhyAWaitIsNotChecked(t *testing.T) {
	srv, _ := feedbackServer(t)
	task := addTask(t, srv, map[string]any{"title": "Waits on a PR"})
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": task.Key, "action": "block", "wait_kind": "gh_pr", "wait_target": "o/r#9"}, nil)
	srv.store.SetWaitChecker(store.LocalWaitChecker{RunGH: func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("gh is signed out")
	}})
	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB"}, nil)
	for _, detail := range []string{"brief", "full", "compact"} {
		if got := rawTool(t, srv, "ptm_show", map[string]any{"project": "FB", "task": task.Key, "detail": detail}); !strings.Contains(got, "gh is signed out") {
			t.Errorf("detail %s: %s", detail, got)
		}
	}
}
