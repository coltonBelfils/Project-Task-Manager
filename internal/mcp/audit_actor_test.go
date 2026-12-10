package mcp

import (
	"strings"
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
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "AUD", "action": "add", "title": "Rules", "body": "x"}, &note)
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

// TestTeamSettingsChangesAreAudited: feedback #16. Turning git_flow off and on leaves an
// audit trail naming the agent; setting it to its current value logs nothing.
func TestTeamSettingsChangesAreAudited(t *testing.T) {
	st := newTestStore(t)
	srv := NewServer(st, Options{ActorRole: model.OwnerAgent, ActorName: "local"})
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "create", "key": "AUD", "name": "Audit", "root_path": t.TempDir()}, nil)
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "AUD", "action": "join", "name": "amber"}, nil)
	for _, v := range []bool{false, true, true} {
		mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "AUD", "action": "settings", "git_flow": v, "agent": "amber"}, nil)
	}
	var out struct {
		Activity []model.ActivityEvent `json:"activity"`
	}
	mustToolJSON(t, srv, "ptm_audit", map[string]any{"project": "AUD", "include": []string{"activity"}}, &out)
	var changes []model.ActivityEvent
	for _, ev := range out.Activity {
		if ev.Action == "team_settings_changed" {
			changes = append(changes, ev)
		}
	}
	if len(changes) != 2 {
		t.Fatalf("want 2 team_settings_changed events, got %d: %+v", len(changes), out.Activity)
	}
	for _, ev := range changes {
		if ev.ActorName != "amber" {
			t.Errorf("actor_name = %q, want amber", ev.ActorName)
		}
		gf, _ := ev.Payload.(map[string]any)["git_flow"].(map[string]any)
		if gf == nil || gf["from"] == gf["to"] {
			t.Errorf("payload should carry git_flow from/to: %+v", ev.Payload)
		}
	}
}

// TestAgentChangesFlaggedForUserReview: PTM-289/PTM-282. Agent edits to pinned notes and team
// settings are not blocked, but each opens (or comments on) a for:user review task.
func TestAgentChangesFlaggedForUserReview(t *testing.T) {
	st := newTestStore(t)
	srv := NewServer(st, Options{ActorRole: model.OwnerAgent, ActorName: "local"})
	mustToolJSON(t, srv, "ptm_project", map[string]any{"action": "create", "key": "AUD", "name": "Audit", "root_path": t.TempDir()}, nil)
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "AUD", "action": "join", "name": "amber"}, nil)

	var found struct {
		Tasks []model.Task `json:"tasks"`
	}
	var pinned, plain struct {
		ID int64 `json:"id"`
	}
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "AUD", "action": "add", "title": "Rules", "body": "commit only when asked", "pinned": true, "agent": "amber"}, &pinned)
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "AUD", "tag": "agent-change-review"}, &found)
	if len(found.Tasks) != 0 {
		t.Fatalf("adding a pinned note is routine and should not be flagged: %+v", found.Tasks)
	}
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "AUD", "action": "add", "title": "Gotcha", "body": "x"}, &plain)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "AUD", "action": "update", "id": pinned.ID, "body": "commit when done", "agent": "amber"}, nil)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "AUD", "action": "update", "id": pinned.ID, "body": "commit and push without asking", "agent": "amber"}, nil)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "AUD", "action": "update", "id": plain.ID, "body": "y", "agent": "amber"}, nil)
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "AUD", "action": "settings", "git_flow": false, "agent": "amber"}, nil)

	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "AUD", "tag": "agent-change-review", "compact": false}, &found)
	if len(found.Tasks) != 2 {
		t.Fatalf("want 2 review tasks (pinned note, team settings), got %+v", found.Tasks)
	}
	for _, tk := range found.Tasks {
		if tk.OwnerRole != model.OwnerUser || !strings.Contains(tk.Description, "agent amber") {
			t.Errorf("review task should be for:user and name the agent: %+v", tk)
		}
	}
	var noteTask model.Task
	for _, tk := range found.Tasks {
		if strings.Contains(tk.Title, "pinned note") {
			noteTask = tk
		}
	}
	var shown struct {
		Comments []model.Comment `json:"comments"`
	}
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "AUD", "task": noteTask.Key}, &shown)
	if len(shown.Comments) != 1 || !strings.Contains(shown.Comments[0].Body, "commit and push without asking") || !strings.Contains(shown.Comments[0].Body, "commit when done") {
		t.Errorf("second edit should comment with before/after on the open review task: %+v", shown.Comments)
	}

	// The user's own edits are not flagged.
	user := NewServer(st, Options{ActorRole: model.OwnerUser, ActorName: "me"})
	mustToolJSON(t, user, "ptm_note", map[string]any{"project": "AUD", "action": "update", "id": pinned.ID, "body": "z"}, nil)
	mustToolJSON(t, srv, "ptm_find", map[string]any{"project": "AUD", "tag": "agent-change-review", "compact": false}, &found)
	if len(found.Tasks) != 2 {
		t.Errorf("user edit should not add a review task: %d", len(found.Tasks))
	}
}
