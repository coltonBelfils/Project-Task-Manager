package mcp

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

// PTM-847: values the schema forbids are refused by the server too, since not every client
// checks a schema: a negative offset used to panic, and an unknown section or view was ignored.
func TestReadToolsRefuseInvalidPagingAndModes(t *testing.T) {
	srv, _ := feedbackServer(t)
	addTask(t, srv, map[string]any{"title": "One task"})
	for _, args := range []map[string]any{
		{"offset": -1}, {"offset": -1, "ready": true}, {"offset": -1, "query": "task"}, {"view": "graph"},
	} {
		args["project"] = "FB"
		expectToolAppError(t, srv, "ptm_find", args, model.ErrCodeValidation)
	}
	expectToolAppError(t, srv, "ptm_next", map[string]any{"project": "FB", "section": "users"}, model.ErrCodeValidation)

	var page compactPage
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "FB", "view": "list", "offset": 5}, &page)
	if page.Total != 1 || page.Returned != 0 {
		t.Fatalf("offset past the end = %+v", page)
	}
}

// PTM-847: ptm_done with title says what is wrong with an argument of the wrong type, and
// names the ones that do not go with title.
func TestDoneTitleErrors(t *testing.T) {
	srv, _ := feedbackServer(t)
	_, res := callTool(t, srv, 1, "ptm_done", map[string]any{"project": "FB", "title": "Did it", "resolution": "done", "tags": "one"})
	if msg := res.Content[0].Text; !res.IsError || !strings.Contains(msg, "tags") || strings.Contains(msg, "with title") {
		t.Fatalf("wrong type = %s", msg)
	}
	_, res = callTool(t, srv, 2, "ptm_done", map[string]any{"project": "FB", "title": "Did it", "resolution": "done", "by_user": true})
	if msg := res.Content[0].Text; !res.IsError || !strings.Contains(msg, "by_user") || !strings.Contains(msg, "with title") {
		t.Fatalf("argument that needs task = %s", msg)
	}
}
