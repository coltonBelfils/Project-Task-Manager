package mcp

import (
	"context"
	"strings"
	"testing"
)

func TestWorkerPacket(t *testing.T) {
	srv, _ := feedbackServer(t)
	note := func(title, body string, extra map[string]any) {
		args := map[string]any{"project": "FB", "action": "add", "title": title, "body": body}
		for k, v := range extra {
			args[k] = v
		}
		mustToolJSON(t, srv, "ptm_note", args, nil)
	}
	note("Lexer gotcha", "lexer-body-text", map[string]any{"file_refs": []string{"lex/"}})
	note("Pinned lexer rule", "pinned-match-body", map[string]any{"file_refs": []string{"lex/"}, "pinned": true})
	note("Unrelated", "unrelated-body", map[string]any{"file_refs": []string{"web/"}})
	note("Pinned elsewhere", "pinned-other-body", map[string]any{"pinned": true})

	epic := addTask(t, srv, map[string]any{"title": "Zebra epic", "kind": "epic"})
	pre := addTask(t, srv, map[string]any{"title": "Tokenizer", "parent": epic.Key})
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": pre.Key, "resolution": "prereq-result"}, nil)
	work := addTask(t, srv, map[string]any{
		"title": "Lexer fix", "parent": epic.Key, "depends_on": []string{pre.Key},
		"description": "work-desc", "acceptance_criteria": "work-ac", "file_refs": []string{"lex/scan.go"},
		"verify_cmds": []string{"go test ./lex"}, "file_scope_policy": "strict",
	})
	addTask(t, srv, map[string]any{"title": "Giraffe follow-up", "depends_on": []string{work.Key}})
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": work.Key, "comment": "last-comment"}, nil)

	d, err := srv.store.GetContext(context.Background(), "", work.Key)
	if err != nil {
		t.Fatal(err)
	}
	p := WorkerPacket(d)
	for _, want := range []string{work.Key, "Lexer fix", "work-desc", "work-ac", "lex/scan.go", "go test ./lex", "strict",
		"prereq-result", "lexer-body-text", "pinned-match-body", "last-comment", "ptm_finish"} {
		if !strings.Contains(p, want) {
			t.Errorf("packet lacks %q:\n%s", want, p)
		}
	}
	for _, not := range []string{"Zebra epic", "Giraffe", "Unrelated", "unrelated-body", "Pinned elsewhere", "pinned-other-body"} {
		if strings.Contains(p, not) {
			t.Errorf("packet should leave out %q:\n%s", not, p)
		}
	}
}
