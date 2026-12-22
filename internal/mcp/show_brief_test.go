package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"ptm/internal/model"
)

type briefShow struct {
	model.Task
	Children      []map[string]any `json:"children"`
	Truncated     bool             `json:"truncated"`
	Hint          string           `json:"hint"`
	Comments      []model.Comment  `json:"comments"`
	OlderComments int              `json:"older_comments"`
}

// The default ptm_show of a big parent is an overview, not its whole subtree's text (PTM-894).
func TestShowBriefOfABigParentIsSmall(t *testing.T) {
	srv, _ := feedbackServer(t)
	long := strings.Repeat("words ", 350)
	parent := addTask(t, srv, map[string]any{"title": "Epic", "description": "The whole plan"})
	var children []map[string]any
	for i := range 100 {
		children = append(children, map[string]any{"title": fmt.Sprintf("Child %d", i), "description": long, "parent": parent.Key})
	}
	var added struct {
		Tasks []writeReply `json:"tasks"`
	}
	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "FB", "tasks": children}, &added)
	var done []map[string]any
	for _, c := range added.Tasks[:70] {
		done = append(done, map[string]any{"task": c.Key, "resolution": long})
	}
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "items": done}, nil)
	for range 12 {
		mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": parent.Key, "comment": long}, nil)
	}

	text := allText(t, srv, "ptm_show", map[string]any{"project": "FB", "task": parent.Key})
	if len(text) > 20_000 {
		t.Fatalf("brief reply is %d bytes", len(text))
	}
	var d briefShow
	if err := json.Unmarshal([]byte(text), &d); err != nil {
		t.Fatal(err)
	}
	if d.Description != "The whole plan" || d.ChildrenTotal != 100 || len(d.Children) != 50 || !d.Truncated || !strings.Contains(d.Hint, "ptm_find") {
		t.Fatalf("total %d, shown %d, truncated %v, hint %q", d.ChildrenTotal, len(d.Children), d.Truncated, d.Hint)
	}
	for i, c := range d.Children {
		if want := map[bool]string{true: "todo", false: "done"}[i < 30]; c["status"] != want {
			t.Fatalf("child %d is %v, want %s: open ones come first", i, c["status"], want)
		}
		if c["description"] != nil || c["resolution"] != nil || c["key"] == nil || c["title"] == nil {
			t.Fatalf("child row: %+v", c)
		}
	}
	if len(d.Comments)+d.OlderComments != 12 || d.OlderComments == 0 {
		t.Fatalf("%d comments shown, %d older", len(d.Comments), d.OlderComments)
	}
	// Everything is still there on request.
	if full := allText(t, srv, "ptm_show", map[string]any{"project": "FB", "task": parent.Key, "detail": "full"}); strings.Count(full, long[:1000]) < 100 {
		t.Fatal("detail full lost text")
	}
}

func TestShowBriefOfSmallTasks(t *testing.T) {
	srv, _ := feedbackServer(t)
	long := strings.TrimSpace(strings.Repeat("words ", 1000))
	parent := addTask(t, srv, map[string]any{"title": "Small epic"})
	leaf := addTask(t, srv, map[string]any{"title": "Leaf", "description": long, "parent": parent.Key})
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": leaf.Key, "comment": long}, nil)
	var d briefShow
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": parent.Key}, &d)
	if len(d.Children) != 1 || d.Children[0]["key"] != leaf.Key || d.Truncated || d.Hint != "" {
		t.Fatalf("small parent: %+v", d)
	}
	d = briefShow{}
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": leaf.Key}, &d)
	if d.Description != long || len(d.Comments) != 1 || d.Comments[0].Body != long || d.Truncated || d.Children == nil {
		t.Fatalf("a leaf's reply lost text: %+v", d)
	}
}
