package remote

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Feedback from every user becomes a task in the admin's project; only the admin sees it.
func TestHostedFeedbackBecomesTheAdminsTask(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "hosted.db"))
	h := app.Handler()
	alice := newUser(t, h, "alice")
	callToolAs(t, h, tokA, "ptm_project", `{"action":"create","key":"PTM","name":"ptm"}`)
	callToolAs(t, h, alice, "ptm_project", `{"action":"create","key":"PTM","name":"Alice's own"}`)

	report := `{"category":"efficiency","summary":"next is long","tool":"ptm_next"}`
	if out := callToolAs(t, h, alice, "ptm_feedback", report); !strings.Contains(out, "feedback_id") || strings.Contains(out, "PTM-1") {
		t.Fatalf("alice's reply: %s", out)
	}
	find := `{"project":"PTM","status":"in_review"}`
	if out := callToolAs(t, h, tokA, "ptm_find", find); !strings.Contains(out, "next is long") {
		t.Fatalf("the admin's project: %s", out)
	}
	if out := callToolAs(t, h, alice, "ptm_find", find); strings.Contains(out, "next is long") {
		t.Fatalf("alice's project of the same key: %s", out)
	}
	if out := callToolAs(t, h, alice, "ptm_feedback", report); !strings.Contains(out, "duplicate") || strings.Contains(out, "PTM-1") {
		t.Fatalf("alice's repeat: %s", out)
	}
}

// A server brings over the old feedback database beside its own when it starts, once.
func TestHostedServerImportsTheOldFeedbackDatabase(t *testing.T) {
	schema, err := os.ReadFile("../store/testdata/old_feedback.sql")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	old, err := sql.Open("sqlite", filepath.Join(dir, "hosted-feedback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if _, err := old.Exec(string(schema) + `; INSERT INTO feedback(user_id, category, summary, created_at, updated_at) VALUES (1, 'docs', 'from before', 'n', 'n')`); err != nil {
		t.Fatal(err)
	}

	first := newApp(t, filepath.Join(dir, "hosted.db"))
	callToolAs(t, first.Handler(), tokA, "ptm_project", `{"action":"create","key":"PTM","name":"ptm"}`)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		app := newApp(t, filepath.Join(dir, "hosted.db"))
		if out := callToolAs(t, app.Handler(), tokA, "ptm_find", `{"project":"PTM","status":"in_review"}`); strings.Count(out, "from before") != 1 {
			t.Fatalf("after a restart: %s", out)
		}
		if err := app.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
