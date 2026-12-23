package mcp

import (
	"testing"

	"ptm/internal/model"
)

func TestDoneAndUpdateRefuseATaskAnotherAgentHolds(t *testing.T) {
	srv, _ := feedbackServer(t)
	a := addTask(t, srv, map[string]any{"project": "FB", "title": "Held"})
	var started, other struct {
		Agent string `json:"agent"`
	}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": a.Key}, &started)
	b := addTask(t, srv, map[string]any{"project": "FB", "title": "Other"})
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": b.Key}, &other)

	for _, name := range []string{other.Agent, ""} {
		with := func(args map[string]any) map[string]any {
			args["project"] = "FB"
			if name != "" {
				args["agent"] = name
			}
			return args
		}
		expectToolAppError(t, srv, "ptm_done", with(map[string]any{"task": a.Key, "resolution": "x"}), model.ErrCodeConflict)
		expectToolAppError(t, srv, "ptm_done", with(map[string]any{"items": []map[string]any{{"task": a.Key, "resolution": "x"}}}), model.ErrCodeConflict)
		expectToolAppError(t, srv, "ptm_update", with(map[string]any{"task": a.Key, "action": "cancel", "reason": "x"}), model.ErrCodeConflict)
		expectToolAppError(t, srv, "ptm_update", with(map[string]any{"task": a.Key, "action": "block", "reason": "x"}), model.ErrCodeConflict)
		expectToolAppError(t, srv, "ptm_add", with(map[string]any{"split": a.Key, "tasks": []map[string]any{{"title": "1"}, {"title": "2"}}}), model.ErrCodeConflict)
	}
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": a.Key, "resolution": "x", "agent": started.Agent}, nil)
}
