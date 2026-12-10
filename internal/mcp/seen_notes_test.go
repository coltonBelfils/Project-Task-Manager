package mcp

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

// TestStartOmitsPinnedNotesAlreadyShown: feedback #18. After ptm_next gave an agent the pinned
// notes in full, its ptm_start returns them as titles; an edited note, another agent, or a call
// without agent gets the full body.
func TestStartOmitsPinnedNotesAlreadyShown(t *testing.T) {
	srv, _ := feedbackServer(t)
	for _, name := range []string{"red", "blue"} {
		mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "join", "name": name}, nil)
	}
	var note model.Note
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add", "title": "Rules", "body": "long body", "pinned": true}, &note)
	a := addTask(t, srv, map[string]any{"title": "a"})
	b := addTask(t, srv, map[string]any{"title": "b"})
	c := addTask(t, srv, map[string]any{"title": "c"})

	type startReply struct {
		Context shapedContext `json:"context"`
	}
	start := func(task, agent string) shapedContext {
		args := map[string]any{"project": "FB", "task": task}
		if agent != "" {
			args["agent"] = agent
		}
		var out startReply
		mustToolJSON(t, srv, "ptm_start", args, &out)
		return out.Context
	}

	mustToolJSON(t, srv, "ptm_next", map[string]any{"project": "FB", "agent": "red"}, nil)
	got := start(a.Key, "red")
	if len(got.Notes) != 0 || len(got.NoteTitles) != 1 || !strings.Contains(got.NoteTitles[0], "shown earlier") {
		t.Fatalf("red already saw the note: want title only, got notes=%+v titles=%+v", got.Notes, got.NoteTitles)
	}
	if got := start(b.Key, "blue"); len(got.Notes) != 1 {
		t.Fatalf("blue never saw the note: want full body, got %+v", got)
	}
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "update", "id": note.ID, "body": "changed"}, nil)
	if got := start(c.Key, "red"); len(got.Notes) != 1 || got.Notes[0].Body != "changed" {
		t.Fatalf("an edited note is shown in full again, got %+v", got)
	}
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": c.Key, "action": "release", "agent": "red"}, nil)
	if got := start(c.Key, ""); len(got.Notes) != 1 {
		t.Fatalf("without agent there is no session: want full body, got %+v", got)
	}
}
