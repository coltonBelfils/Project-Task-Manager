package store

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"ptm/internal/model"
)

type updatePayload struct {
	Key      string         `json:"key"`
	Fields   []string       `json:"fields"`
	Previous map[string]any `json:"previous"`
}

func updatePayloads(t *testing.T, events []model.ActivityEvent) []updatePayload {
	t.Helper()
	var out []updatePayload
	for _, ev := range events {
		if ev.Action != "task_updated" {
			continue
		}
		raw, _ := json.Marshal(ev.Payload)
		var p updatePayload
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// PTM-899: an update that replaces a task's text keeps what was there.
func TestTaskUpdateKeepsThePreviousText(t *testing.T) {
	s, ctx := setupProject(t)
	tk := add(t, s, ctx, CreateTaskInput{Title: "Old title", Description: "the plan", AcceptanceCriteria: "it works",
		FileRefs: []string{"a.go"}, VerifyCmds: []string{"make test"}, Tags: []string{"one"}})
	other := add(t, s, ctx, CreateTaskInput{Title: "Other", Description: "other plan"})
	prio := model.PriorityHigh
	if _, err := s.UpdateTask(ctx, "RV", tk.Key, UpdateTaskInput{Title: strp("New title"), Description: strp("gone"), AcceptanceCriteria: strp("it works"),
		FileRefs: &[]string{"b.go"}, VerifyCmds: &[]string{}, Priority: &prio, Tags: &[]string{"two"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateTask(ctx, "RV", tk.Key, UpdateTaskInput{Priority: &prio, Tags: &[]string{"two"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateTask(ctx, "RV", other.Key, UpdateTaskInput{Description: strp("x")}); err != nil {
		t.Fatal(err)
	}

	hist, err := s.TaskActivity(ctx, "", tk.Key, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range hist {
		if ev.TaskKey != tk.Key {
			t.Errorf("history of %s has %+v", tk.Key, ev)
		}
	}
	got := updatePayloads(t, hist)
	want := []updatePayload{{Key: tk.Key}, {Key: tk.Key,
		Fields:   []string{"title", "description", "priority", "file_refs", "verify_cmds", "tags"},
		Previous: map[string]any{"title": "Old title", "description": "the plan", "file_refs": []any{"a.go"}, "verify_cmds": []any{"make test"}}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("history:\n got %+v\nwant %+v", got, want)
	}

	// The project's list stays short: which fields, not what they held.
	all, err := s.ListActivity(ctx, "RV", false, 50)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(all)
	if strings.Contains(string(raw), "the plan") || strings.Contains(string(raw), "previous") {
		t.Errorf("the project's activity holds the old text: %s", raw)
	}
	if ps := updatePayloads(t, all); len(ps) != 3 || !reflect.DeepEqual(ps[2].Fields, want[1].Fields) {
		t.Errorf("activity: %+v", ps)
	}

	bob := ForUser(s.db, 2)
	if _, err := bob.TaskActivity(ctx, "", tk.Key, 0); appCode(err) != model.ErrCodeNotFound {
		t.Errorf("another user reads the history: %v", err)
	}
}
