package mcp

import (
	"strings"
	"testing"

	"ptm/internal/model"
	"ptm/internal/store"
)

// A dispatched task stays where its run found it, also for the hidden alias of ptm_update.
func TestDispatchedTaskCannotBeMoved(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.CreateProject(t.Context(), store.CreateProjectInput{Key: "MV", Name: "Move"}); err != nil {
		t.Fatal(err)
	}
	s := NewServer(st, Options{})
	if out, isErr := fbCall(t, s, "ptm_add", map[string]any{"project": "MV", "title": "Work"}); isErr {
		t.Fatal(out)
	}
	if _, err := st.CreateDispatchRun(t.Context(), model.NewDispatchRun{ProjectKey: "MV", TaskKey: "MV-1", ExecutionMode: model.ExecScript}); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"ptm_move", "ptm_update"} {
		out, isErr := fbCall(t, s, tool, map[string]any{"task": "MV-1", "parent": "none"})
		if !isErr || !strings.Contains(out, "MV-1 is being worked by dispatch run") {
			t.Errorf("%s: %s", tool, out)
		}
	}
}
