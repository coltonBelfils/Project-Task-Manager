package remote

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/feedback"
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

	// Agents of two users send feedback over hosted MCP.
	if out := callToolAs(t, h, alice, "ptm_feedback", `{"category":"efficiency","summary":"alice: next is long","tool":"ptm_next"}`); !strings.Contains(out, `"feedback_id":1`) {
		t.Fatalf("alice: %s", out)
	}
	callToolAs(t, h, bob, "ptm_feedback", `{"category":"docs","summary":"bob: guide unclear"}`)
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
	restored, err := feedback.Open(snap, db.Options{})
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

func TestHostedFeedbackPathOverride(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "elsewhere", "fb.db")
	app := newApp(t, filepath.Join(t.TempDir(), "hosted.db"), func(c *Config) { c.FeedbackDBPath = custom })
	callTool(t, app.Handler(), "ptm_feedback", `{"category":"praise","summary":"works"}`)
	if _, err := os.Stat(custom); err != nil {
		t.Fatalf("custom feedback path not used: %v", err)
	}
}
