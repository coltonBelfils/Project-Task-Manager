package mcp

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestReadinessLintAndWarnings(t *testing.T) {
	srv, _ := feedbackServer(t)

	vague := addTask(t, srv, map[string]any{"title": "Tweak store", "difficulty": "easy", "file_refs": []string{"internal/store"}})
	if len(vague.Warnings) != 1 || !strings.Contains(vague.Warnings[0], vague.Key+" is easy but not ready") ||
		!strings.Contains(vague.Warnings[0], "specific file_refs") {
		t.Fatalf("expected a readiness warning, got %+v", vague.Warnings)
	}
	ready := addTask(t, srv, map[string]any{"title": "Rename flag", "difficulty": "trivial", "description": "Rename --foo to --bar.",
		"file_refs": []string{"internal/cli/task.go"}, "verify_cmds": []string{"go test ./internal/cli"}})
	if len(ready.Warnings) != 0 {
		t.Fatalf("ready task should not warn, got %+v", ready.Warnings)
	}
	hard := addTask(t, srv, map[string]any{"title": "Redesign scheduler", "difficulty": "hard"})
	if len(hard.Warnings) != 0 {
		t.Fatalf("hard task is not small-model eligible, got %+v", hard.Warnings)
	}

	var batch multiWriteReply
	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "FB", "tasks": []map[string]any{
		{"tmp_id": "epic", "title": "Coarse epic", "kind": "epic", "difficulty": "medium"},
		{"tmp_id": "parent", "title": "Parent step", "difficulty": "medium"},
		{"title": "Child step", "parent": "@parent", "difficulty": "medium"},
	}}, &batch)
	if len(batch.Warnings) != 1 || !strings.Contains(batch.Warnings[0], batch.Tasks[2].Key) {
		t.Fatalf("batch: expected one warning for the child leaf only, got %+v", batch.Warnings)
	}

	var issues []model.LintIssue
	mustToolJSON(t, srv, "ptm_lint", map[string]any{"project": "FB"}, &issues)
	flagged := map[string]bool{}
	for _, is := range issues {
		if is.Code == "NOT_WORKER_READY" {
			flagged[is.TaskKey] = true
		}
	}
	if !flagged[vague.Key] || !flagged[batch.Tasks[2].Key] {
		t.Fatalf("expected NOT_WORKER_READY for %s and %s, got %+v", vague.Key, batch.Tasks[2].Key, issues)
	}
	for _, k := range []string{ready.Key, hard.Key, batch.Tasks[0].Key, batch.Tasks[1].Key} {
		if flagged[k] {
			t.Fatalf("%s should not be flagged NOT_WORKER_READY", k)
		}
	}

	var found struct {
		Tasks []model.CompactTask `json:"tasks"`
	}
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB", "ready": true}, &found)
	marked := map[string]bool{}
	for _, c := range found.Tasks {
		marked[c.Key] = c.WorkerReady
	}
	if !marked[ready.Key] || marked[vague.Key] {
		t.Fatalf("ptm_find: expected worker_ready only on %s, got %+v", ready.Key, found.Tasks)
	}
}
