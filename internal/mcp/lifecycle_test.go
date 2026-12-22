package mcp

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestStaleWhenOverMCP(t *testing.T) {
	srv, _ := feedbackServer(t)
	for _, title := range []string{"Source", "Target"} {
		addTask(t, srv, map[string]any{"title": title})
	}
	rule := func(extra map[string]any) map[string]any {
		r := map[string]any{"task": "FB-1"}
		for k, v := range extra {
			r[k] = v
		}
		return map[string]any{"task": "FB-2", "stale_when": []any{r}}
	}
	var d model.TaskDetail
	mustToolJSON(t, srv, "ptm_update", rule(map[string]any{"reason": "API"}), nil)
	mustToolJSON(t, srv, "ptm_update", rule(map[string]any{"remove": true}), nil)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"task": "FB-2"}, &d)
	if len(d.StaleWhen) != 0 {
		t.Fatalf("rule not removed: %+v", d.StaleWhen)
	}
	mustToolJSON(t, srv, "ptm_update", rule(map[string]any{"reason": "API"}), nil)
	mustToolJSON(t, srv, "ptm_done", map[string]any{"task": "FB-1", "resolution": "ok"}, nil)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"task": "FB-2"}, &d)
	if !d.NeedsUpdate {
		t.Fatal("FB-2 not flagged after FB-1 was done")
	}
}

func TestProjectLifecycleOverMCP(t *testing.T) {
	srv, _ := feedbackServer(t)
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "create", "key": "TMP", "name": "Tmp"}, nil)
	for _, title := range []string{"One", "Two"} {
		mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "TMP", "title": title}, nil)
	}
	mustToolJSON(t, srv, "ptm_update", map[string]any{"task": "TMP-1", "to_project": "FB", "comment": "moved"}, nil)
	mustToolJSON(t, srv, "ptm_show", map[string]any{"task": "FB-1"}, nil)
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "rename", "project": "TMP", "key": "NEW"}, nil)
	expectToolAppError(t, srv, "ptm_project", map[string]any{"action": "delete"}, model.ErrCodeValidation)

	var r, reset model.ProjectRemoval
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "delete", "project": "NEW"}, &r)
	if !r.DryRun || r.Counts.Tasks != 1 {
		t.Fatalf("delete without confirm: %+v", r)
	}
	expectToolAppError(t, srv, "ptm_project", map[string]any{"action": "delete", "project": "NEW", "confirm": "FB"}, model.ErrCodeValidation)
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "merge", "project": "NEW", "into": "FB"}, nil)
	if !strings.Contains(r.Refused, "by_user") {
		t.Fatalf("the report does not say what is missing: %+v", r)
	}
	expectToolAppError(t, srv, "ptm_project", map[string]any{"action": "delete", "project": "NEW", "confirm": "NEW"}, model.ErrCodeGuardrailUserTask)
	expectToolAppError(t, srv, "ptm_project", map[string]any{"action": "reset", "project": "FB", "confirm": "fb"}, model.ErrCodeGuardrailUserTask)
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "delete", "project": "NEW", "confirm": "NEW", "by_user": true}, nil)
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "reset", "project": "FB", "confirm": "fb", "by_user": true}, &reset)
	if reset.Counts.Tasks != 2 || reset.DryRun {
		t.Fatalf("reset: %+v", reset)
	}
	var gone []model.ProjectRemovalRecord
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "removals"}, &gone)
	if len(gone) != 2 || gone[0].Action != "reset" || gone[1].Action != "delete" || gone[1].Key != "NEW" || !gone[1].ByUser {
		t.Fatalf("removals: %+v", gone)
	}

	// Archiving: an open question of the user's needs their word too (PTM-938).
	mustToolJSON(t, srv, "ptm_ask", map[string]any{"project": "FB", "question": "Blue?", "context": "The logo."}, nil)
	expectToolAppError(t, srv, "ptm_project", map[string]any{"action": "update", "project": "FB", "archived": true}, model.ErrCodeGuardrailUserTask)
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "update", "project": "FB", "archived": true, "by_user": true}, nil)
}
