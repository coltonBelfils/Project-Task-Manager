package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"ptm/internal/model"
	"ptm/internal/store"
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
	note("Summarized", "summarized-body", map[string]any{"summary": "summary-line"})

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
		"prereq-result", "lexer-body-text", "pinned-match-body", "last-comment", "ptm_finish",
		"## Other project notes", "Unrelated", "Pinned elsewhere", "summary-line"} {
		if !strings.Contains(p, want) {
			t.Errorf("packet lacks %q:\n%s", want, p)
		}
	}
	for _, not := range []string{"Zebra epic", "Giraffe", "unrelated-body", "pinned-other-body", "summarized-body", "Summarized"} {
		if strings.Contains(p, not) {
			t.Errorf("packet should leave out %q:\n%s", not, p)
		}
	}
	digest := p[strings.Index(p, "## Other project notes"):]
	if strings.Contains(digest, "Lexer gotcha") || strings.Contains(digest, "Pinned lexer rule") {
		t.Errorf("notes shown in full are repeated in the digest:\n%s", digest)
	}
	if strings.Index(digest, "Pinned elsewhere") > strings.Index(digest, "Unrelated") {
		t.Errorf("pinned notes should come first:\n%s", digest)
	}
}

func TestNoteDigestBudget(t *testing.T) {
	var notes []model.Note
	for i := 1; i <= 60; i++ {
		n := model.Note{ID: int64(i), Title: fmt.Sprintf("Title %d", i), UpdatedAt: fmt.Sprintf("2026-12-%02d", i%28+1)}
		if i%2 == 0 {
			n.Summary = strings.Repeat("s", store.MaxNoteSummaryRunes)
		}
		notes = append(notes, n)
	}
	notes[59].Pinned = true
	got := noteDigest(notes, workerNoteDigestBytes)
	if len(got) > workerNoteDigestBytes {
		t.Fatalf("digest is %d bytes, over %d", len(got), workerNoteDigestBytes)
	}
	lines := strings.Split(got, "\n")
	if !strings.HasPrefix(lines[0], "- #60 ") {
		t.Errorf("pinned note should lead: %q", lines[0])
	}
	last := lines[len(lines)-1]
	if want := fmt.Sprintf("- (+%d more)", 60-(len(lines)-1)); last != want {
		t.Errorf("last line %q, want %q", last, want)
	}
	if longest := len("- #60 ") + store.MaxNoteSummaryRunes + 1; len(got) < workerNoteDigestBytes-longest {
		t.Errorf("digest stopped early at %d bytes", len(got))
	}

	few := noteDigest(notes[:3], workerNoteDigestBytes)
	if strings.Contains(few, "more)") || strings.Count(few, "\n") != 2 {
		t.Errorf("three notes should all fit with no more line:\n%s", few)
	}
	if noteDigest(nil, workerNoteDigestBytes) != "" {
		t.Error("no notes should give no digest")
	}
}
