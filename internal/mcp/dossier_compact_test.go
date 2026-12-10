package mcp

import (
	"strings"
	"testing"
)

// PTM-246: ptm_start {compact: true} and ptm_show {detail: "compact"} return a much smaller
// dossier that keeps what the task needs: its own text, acceptance criteria and file refs,
// prerequisite resolutions (trimmed), and notes that share its files in full.
func TestCompactDossier(t *testing.T) {
	srv, _ := feedbackServer(t)
	pinnedBody := strings.Repeat("pinned-rule-body ", 150)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add", "title": "Pinned rule", "body": pinnedBody, "pinned": true}, nil)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add", "title": "Lexer gotcha", "body": "lexer-body-text", "file_refs": []string{"lex/"}}, nil)
	mustToolJSON(t, srv, "ptm_note", map[string]any{"project": "FB", "action": "add", "title": "Unrelated", "body": "unrelated-body", "file_refs": []string{"web/"}}, nil)

	epic := addTask(t, srv, map[string]any{"title": "Lexer epic", "kind": "epic", "description": strings.Repeat("epic prose ", 100)})
	pre := addTask(t, srv, map[string]any{"title": "Tokenizer", "parent": epic.Key})
	longRes := "prereq-head " + strings.Repeat("resolution detail ", 200) + "prereq-tail"
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": pre.Key, "resolution": longRes}, nil)
	work := addTask(t, srv, map[string]any{
		"title": "Lexer fix", "parent": epic.Key, "depends_on": []string{pre.Key},
		"description": "work-desc", "acceptance_criteria": "work-ac", "file_refs": []string{"lex/scan.go"},
	})
	for i := range 5 {
		mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": work.Key, "comment": "comment-" + string(rune('A'+i)) + " " + strings.Repeat("words ", 100)}, nil)
	}

	full := rawTool(t, srv, "ptm_show", map[string]any{"project": "FB", "task": work.Key, "detail": "full"})
	compactRaw := rawTool(t, srv, "ptm_show", map[string]any{"project": "FB", "task": work.Key, "detail": "compact"})
	t.Logf("dossier bytes: full=%d compact=%d", len(full), len(compactRaw))
	if len(compactRaw)*2 > len(full) {
		t.Fatalf("compact dossier should be under half the full one: compact=%d full=%d", len(compactRaw), len(full))
	}
	for _, want := range []string{"work-desc", "work-ac", "lex/scan.go", "prereq-head", "lexer-body-text", "Pinned rule (pinned)", "comment-E", epic.Key + " Lexer epic"} {
		if !strings.Contains(compactRaw, want) {
			t.Errorf("compact dossier lacks %q: %s", want, compactRaw)
		}
	}
	for _, not := range []string{"prereq-tail", "pinned-rule-body", "unrelated-body", "comment-A", "epic prose", "created_at"} {
		if strings.Contains(compactRaw, not) {
			t.Errorf("compact dossier should leave out %q: %s", not, compactRaw)
		}
	}

	var shown struct {
		Context compactDossier `json:"context"`
	}
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": work.Key, "detail": "compact"}, &shown)
	d := shown.Context
	if d.Project != "FB" || len(d.Prerequisites) != 1 || d.Prerequisites[0].Key != pre.Key ||
		len(d.Comments) != compactMaxComments || d.OlderComments != 2 || d.Truncated == "" {
		t.Fatalf("unexpected compact dossier: %+v", d)
	}
	if len(d.Notes) != 1 || d.Notes[0].Title != "Lexer gotcha" {
		t.Fatalf("only the file-matching note comes in full, got %+v (titles %v)", d.Notes, d.NoteTitles)
	}

	// include_notes:false keeps every note as a title.
	shown.Context = compactDossier{}
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": work.Key, "detail": "compact", "include_notes": false}, &shown)
	if len(shown.Context.Notes) != 0 || len(shown.Context.NoteTitles) != 2 {
		t.Fatalf("include_notes:false: want titles only, got %+v", shown.Context)
	}

	// ptm_start {compact: true} returns the same shape.
	var started struct {
		Key     string         `json:"key"`
		Context compactDossier `json:"context"`
	}
	mustToolJSON(t, srv, "ptm_start", map[string]any{"project": "FB", "task": work.Key, "compact": true}, &started)
	if started.Context.Task.Key != work.Key || started.Context.Task.AcceptanceCriteria != "work-ac" || len(started.Context.Prerequisites) != 1 {
		t.Fatalf("ptm_start compact: unexpected context %+v", started.Context)
	}

	// An agent that already read the matching note gets its title on the next compact read.
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "FB", "action": "join", "name": "red"}, nil)
	shown.Context = compactDossier{}
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": work.Key, "detail": "compact", "agent": "red"}, &shown)
	if len(shown.Context.Notes) != 1 {
		t.Fatalf("first compact read by red: want the note in full, got %+v", shown.Context)
	}
	shown.Context = compactDossier{}
	mustToolJSON(t, srv, "ptm_show", map[string]any{"project": "FB", "task": work.Key, "detail": "compact", "agent": "red"}, &shown)
	if len(shown.Context.Notes) != 0 {
		t.Fatalf("second compact read by red: want titles only, got %+v", shown.Context)
	}
}

func TestClipRunes(t *testing.T) {
	if got, cut := clipRunes("short", 10); got != "short" || cut {
		t.Fatalf("short text is kept: %q %v", got, cut)
	}
	got, cut := clipRunes("alpha beta gamma delta epsilon", 14)
	if !cut || got != "alpha beta…" {
		t.Fatalf("cut at a word boundary: %q %v", got, cut)
	}
	if got, _ := clipRunes("ééééééééééé", 4); got != "éééé…" {
		t.Fatalf("cuts runes, not bytes: %q", got)
	}
}
