package store

import (
	"context"
	"database/sql"
	_ "embed"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/model"
)

// The schema of the feedback database, as ptm made it until PTM-936.
//
//go:embed testdata/old_feedback.sql
var oldFeedbackSchema string

// oldFeedbackDB makes an old feedback database and returns its path. firstVersion leaves out the
// column its second migration added.
func oldFeedbackDB(t *testing.T, firstVersion bool, inserts ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ptm feedback?.db")
	conn, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	schema := oldFeedbackSchema
	if firstVersion {
		schema = schema[:strings.Index(schema, "ALTER TABLE")]
	}
	for _, stmt := range append([]string{schema}, inserts...) {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatalf("%v: %s", err, stmt)
		}
	}
	return path
}

func TestImportFeedbackKeepsEveryReportAndItsOutcome(t *testing.T) {
	s := feedbackStore(t)
	ctx := context.Background()
	for _, title := range []string{"Promoted and open", "Promoted and done"} {
		if _, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: title}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CompleteTask(ctx, "PTM", "PTM-2", "fixed", false, false, true, agent, "heron"); err != nil {
		t.Fatal(err)
	}
	path := oldFeedbackDB(t, false, `INSERT INTO feedback(id, user_id, category, severity, summary, details, context, status, count, task_ref, duplicate_of, triage_note, created_at, updated_at) VALUES
		(1, 1, 'bug',        'high',   'new one',      'It broke.', '{"calls":[]}', 'new',          3, '',        NULL, '',               '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z'),
		(2, 1, 'docs',       'medium', 'seen one',     '', '{}', 'acknowledged', 1, '',        NULL, 'look at this',   '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z'),
		(3, 1, 'docs',       'medium', 'planned one',  '', '{}', 'planned',      1, 'PTM-1',   NULL, 'soon',           '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z'),
		(4, 1, 'docs',       'medium', 'finished one', '', '{}', 'done',         1, 'ptm-2',   NULL, '',               '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z'),
		(5, 1, 'praise',     'low',    'nice',         '', '{}', 'done',         1, '',        NULL, '',               '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z'),
		(6, 1, 'ergonomics', 'medium', 'refused one',  '', '{}', 'wont_fix',     1, '',        NULL, 'by design',      '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z'),
		(7, 1, 'bug',        'high',   'chain',        '', '{}', 'duplicate',    1, '',        8,    '',               '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z'),
		(8, 1, 'bug',        'high',   'new again',    '', '{}', 'duplicate',    1, '',        1,    '',               '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z'),
		(9, 1, 'bug',        'high',   'lost original','', '{}', 'duplicate',    1, '',        NULL, '',               '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z'),
		(10, 1, 'docs',      'medium', 'task deleted', '', '{}', 'planned',      1, 'PTM-77',  NULL, '',               '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z'),
		(11, 9, 'docs',      'medium', 'user deleted', '', '{}', 'new',          1, '',        NULL, '',               '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z')`)

	n, err := s.ImportFeedback(ctx, path, "PTM")
	if err != nil || n != 11 {
		t.Fatalf("imported %d, %v", n, err)
	}
	type outcome struct{ task, review, status, resolution string }
	got := map[string]outcome{}
	rows, err := s.db.Query(`SELECT f.summary, t.key, t.review, t.status, t.resolution FROM feedback f JOIN tasks t ON t.id = f.task_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var summary string
		var o outcome
		if err := rows.Scan(&summary, &o.task, &o.review, &o.status, &o.resolution); err != nil {
			t.Fatal(err)
		}
		got[summary] = o
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for summary, want := range map[string]outcome{
		"new one":       {"PTM-3", "pending", "cancelled", ""},
		"seen one":      {"PTM-4", "pending", "cancelled", ""},
		"planned one":   {"PTM-1", "", "todo", ""},
		"finished one":  {"PTM-2", "", "done", "fixed"},
		"nice":          {"PTM-5", "", "done", "Feedback that was closed as done."},
		"refused one":   {"PTM-6", "", "cancelled", "by design"},
		"chain":         {"PTM-3", "pending", "cancelled", ""},
		"new again":     {"PTM-3", "pending", "cancelled", ""},
		"task deleted":  {"PTM-7", "pending", "cancelled", ""},
		"user deleted":  {"PTM-8", "pending", "cancelled", ""},
		"lost original": {"PTM-9", "", "cancelled", "Feedback that was closed as duplicate."},
	} {
		if got[summary] != want {
			t.Errorf("%s: %+v, want %+v", summary, got[summary], want)
		}
	}
	reports, err := s.FeedbackToReview(ctx, "PTM")
	if err != nil || len(reports) != 6 {
		t.Fatalf("to review: %+v %v", reports, err)
	}
	if r := reports[0]; r.Count != 3 || r.CreatedAt != "2026-12-01T00:00:00Z" || r.Details != "It broke." || string(r.Context) != `{"calls":[]}` {
		t.Errorf("first report: %+v", r)
	}
	for task, note := range map[string]string{"PTM-4": "look at this", "PTM-1": "soon"} {
		if d, err := s.GetTask(ctx, "PTM", task); err != nil || len(d.Comments) != 1 || !strings.Contains(d.Comments[0].Body, note) {
			t.Errorf("note on %s: %+v %v", task, d.Comments, err)
		}
	}
	if next, err := s.CreateTask(ctx, CreateTaskInput{ProjectKey: "PTM", Title: "Next"}); err != nil || next.Key != "PTM-10" {
		t.Errorf("next task: %s %v", next.Key, err)
	}

	// Once is enough, also when a task that came of it has been deleted since.
	if _, err := s.DeleteTask(ctx, "PTM", "PTM-3", false, true, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ImportFeedback(ctx, path, "PTM"); err != nil || n != 0 {
		t.Fatalf("second import: %d %v", n, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the old file must stay: %v", err)
	}
}

func TestImportFeedbackWaitsForItsProjectAndReadsTheFirstSchema(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	path := oldFeedbackDB(t, true, `INSERT INTO feedback(user_id, category, summary, created_at, updated_at) VALUES (1, 'docs', 'early', 'n', 'n')`)
	if n, err := s.ImportFeedback(ctx, filepath.Join(t.TempDir(), "none.db"), "PTM"); err != nil || n != 0 {
		t.Fatalf("without a file: %d %v", n, err)
	}
	if n, err := s.ImportFeedback(ctx, path, "PTM"); err != nil || n != 0 {
		t.Fatalf("without a project: %d %v", n, err)
	}
	if _, err := s.CreateProject(ctx, CreateProjectInput{Key: "PTM", Name: "ptm"}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ImportFeedback(ctx, path, "PTM"); err != nil || n != 1 {
		t.Fatalf("with it: %d %v", n, err)
	}
}

func TestImportFeedbackChangesNothingWhenItFails(t *testing.T) {
	s := feedbackStore(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "broken.db")
	if err := os.WriteFile(path, []byte("not a database, but long enough to look at"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ImportFeedback(ctx, path, "PTM"); err == nil || n != 0 {
		t.Fatalf("broken file: %d %v", n, err)
	}
	if reports, err := s.FeedbackToReview(ctx, "PTM"); err != nil || len(reports) != 0 {
		t.Fatalf("after it: %+v %v", reports, err)
	}
}
