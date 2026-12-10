package mcp

import (
	"testing"

	"ptm/internal/model"
)

// TestAuditRecordsCallingAgent: feedback #16. Audit events record the agent named in the
// call, not the server-wide actor name; calls without agent keep the server's name.
func TestAuditRecordsCallingAgent(t *testing.T) {
	st := newTestStore(t)
	srv := NewServer(st, Options{ActorRole: model.OwnerAgent, ActorName: "local"})
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "create", "key": "AUD", "name": "Audit", "root_path": t.TempDir()}, nil)

	var joined struct {
		Agent string `json:"agent"`
	}
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "AUD", "action": "join", "name": "amber"}, &joined)
	if joined.Agent != "amber" {
		t.Fatalf("join gave %q", joined.Agent)
	}
	var note struct {
		ID int64 `json:"id"`
	}
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "AUD", "action": "add", "title": "Rules", "body": "x", "pinned": true}, &note)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "AUD", "action": "update", "id": note.ID, "body": "y", "agent": "amber"}, nil)
	mustToolJSON(t, srv, "ptm_add", map[string]any{"project": "AUD", "title": "Task one"}, nil)
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "AUD", "task": "AUD-1", "priority": 1, "agent": "amber"}, nil)

	var out struct {
		Activity []model.ActivityEvent `json:"activity"`
	}
	mustToolJSON(t, srv, "ptm_audit", map[string]any{"project": "AUD", "include": []string{"activity"}}, &out)
	got := map[string]string{}
	for _, ev := range out.Activity {
		got[ev.Action] = ev.ActorName
	}
	if got["note_updated"] != "amber" {
		t.Errorf("note_updated actor_name = %q, want amber (%+v)", got["note_updated"], out.Activity)
	}
	if got["task_updated"] != "amber" {
		t.Errorf("task_updated actor_name = %q, want amber (%+v)", got["task_updated"], out.Activity)
	}
	if got["note_added"] != "local" || got["task_created"] != "local" {
		t.Errorf("calls without agent should keep the server name: %+v", got)
	}
}
