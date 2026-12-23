package remote

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/feedback"
	"ptm/internal/model"
)

func TestHostedFeedbackSeparateDBAndVisibility(t *testing.T) {
	t.Setenv("PTM_FEEDBACK_DB", "")
	dir := t.TempDir()
	app := newApp(t, filepath.Join(dir, "hosted.db"))
	h := app.Handler()
	if app.cfg.FeedbackDBPath != filepath.Join(dir, "hosted-feedback.db") {
		t.Fatalf("feedback path = %q", app.cfg.FeedbackDBPath)
	}
	alice := newUser(t, h, "alice")
	bob := newUser(t, h, "bob")

	// What was reported before feedback became tasks.
	oldFeedback(t, app, alice, feedback.Input{Category: "efficiency", Summary: "alice: next is long", Tool: "ptm_next"})
	oldFeedback(t, app, bob, feedback.Input{Category: "docs", Summary: "bob: guide unclear"})
	if _, err := os.Stat(app.cfg.FeedbackDBPath); err != nil {
		t.Fatalf("feedback db not created: %v", err)
	}

	// Each user sees only their own; the admin sees everyone's and can filter by user.
	var list []feedback.Entry
	api(t, h, alice, http.MethodGet, "/v1/feedback", "", http.StatusOK, &list)
	if len(list) != 1 || list[0].UserHandle != "alice" {
		t.Fatalf("alice's list: %+v", list)
	}
	api(t, h, bob, http.MethodGet, "/v1/feedback/1", "", http.StatusNotFound, nil)
	api(t, h, bob, http.MethodPatch, "/v1/feedback/1", `{"status":"wont_fix"}`, http.StatusNotFound, nil)
	api(t, h, tokA, http.MethodGet, "/v1/feedback", "", http.StatusOK, &list)
	if len(list) != 2 {
		t.Fatalf("admin list: %+v", list)
	}
	api(t, h, tokA, http.MethodGet, "/v1/feedback?user=bob", "", http.StatusOK, &list)
	if len(list) != 1 || list[0].UserHandle != "bob" {
		t.Fatalf("admin user filter: %+v", list)
	}

	var e feedback.Entry
	api(t, h, tokA, http.MethodPatch, "/v1/feedback/2", `{"status":"acknowledged","triage_note":"will fix"}`, http.StatusOK, &e)
	if e.Status != "acknowledged" || e.TriageNote != "will fix" {
		t.Fatalf("triage: %+v", e)
	}
	api(t, h, bob, http.MethodGet, "/v1/feedback/2", "", http.StatusOK, &e)
	api(t, h, tokA, http.MethodGet, "/v1/feedback?status=bogus", "", http.StatusBadRequest, nil)

	// The feedback database has its own admin-only backup and is not in the main one.
	if rec := do(t, h, http.MethodGet, "/v1/admin/feedback-db", nil, auth(alice)); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin feedback backup = %d", rec.Code)
	}
	rec := do(t, h, http.MethodGet, "/v1/admin/feedback-db", nil, auth(tokA))
	if rec.Code != http.StatusOK {
		t.Fatalf("feedback backup = %d %s", rec.Code, rec.Body.String())
	}
	snap := filepath.Join(t.TempDir(), "fb.db")
	if err := os.WriteFile(snap, gunzip(t, rec.Body.Bytes()), 0o600); err != nil {
		t.Fatal(err)
	}
	restored, err := feedback.Open(snap)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if all, _ := restored.List(t.Context(), feedback.Viewer{Admin: true}, feedback.Filter{}); len(all) != 2 {
		t.Fatalf("backup holds %d entries", len(all))
	}
	main := gunzip(t, do(t, h, http.MethodGet, "/v1/admin/db", nil, auth(tokA)).Body.Bytes())
	if bytes.Contains(main, []byte("alice: next is long")) {
		t.Fatal("feedback leaked into the main database backup")
	}
}

// oldFeedback stores a report in the separate feedback database, as the user with token.
func oldFeedback(t *testing.T, app *App, token string, in feedback.Input) {
	t.Helper()
	var me model.User
	api(t, app.Handler(), token, http.MethodGet, "/v1/me", "", http.StatusOK, &me)
	in.UserID, in.UserHandle = me.ID, me.Handle
	fb, err := app.feedbackStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fb.Add(t.Context(), in); err != nil {
		t.Fatal(err)
	}
}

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

func TestHostedFeedbackPathOverride(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "elsewhere", "fb.db")
	app := newApp(t, filepath.Join(t.TempDir(), "hosted.db"), func(c *Config) { c.FeedbackDBPath = custom })
	oldFeedback(t, app, tokA, feedback.Input{Category: "praise", Summary: "works"})
	if _, err := os.Stat(custom); err != nil {
		t.Fatalf("custom feedback path not used: %v", err)
	}
}
