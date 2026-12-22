package remote

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"ptm/internal/db"
	"ptm/internal/feedback"
	"ptm/internal/httpcore"
	"ptm/internal/model"
)

// feedbackStore opens the separate feedback database on first use. It is not part of the main
// database's backup (GET /v1/admin/db); GET /v1/admin/feedback-db backs it up.
func (a *App) feedbackStore() (*feedback.Store, error) {
	a.feedbackMu.Lock()
	defer a.feedbackMu.Unlock()
	if a.feedback != nil {
		return a.feedback, nil
	}
	fb, err := feedback.Open(a.cfg.FeedbackDBPath, db.AllowNewerSchema(a.cfg.AllowNewerSchema))
	if err != nil {
		return nil, err
	}
	a.feedback = fb
	return fb, nil
}

func viewerOf(u model.User) feedback.Viewer {
	return feedback.Viewer{UserID: u.ID, Admin: u.IsAdmin}
}

func (a *App) serveListFeedback(w http.ResponseWriter, r *http.Request) {
	fb, err := a.feedbackStore()
	if err != nil {
		a.writeErr(w, err)
		return
	}
	q := r.URL.Query()
	f := feedback.Filter{Status: q.Get("status"), Category: q.Get("category"), Tool: q.Get("tool"), Since: q.Get("since")}
	switch {
	case f.Status == "":
		f.Status = "open"
	case strings.EqualFold(f.Status, "all"):
		f.Status = ""
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			a.writeErr(w, validation("invalid limit %q", raw))
			return
		}
		f.Limit = n
	}
	if handle := q.Get("user"); handle != "" {
		u, err := a.accounts.GetUser(r.Context(), principal(r.Context()), handle)
		if err != nil {
			a.writeErr(w, err)
			return
		}
		f.UserID = u.ID
	}
	list, err := fb.List(r.Context(), viewerOf(principal(r.Context())), f)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, list)
}

func feedbackPathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, validation("invalid feedback id %q", r.PathValue("id"))
	}
	return id, nil
}

func (a *App) serveGetFeedback(w http.ResponseWriter, r *http.Request) {
	id, err := feedbackPathID(r)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	fb, err := a.feedbackStore()
	if err != nil {
		a.writeErr(w, err)
		return
	}
	e, err := fb.Get(r.Context(), viewerOf(principal(r.Context())), id)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, e)
}

func (a *App) serveTriageFeedback(w http.ResponseWriter, r *http.Request) {
	id, err := feedbackPathID(r)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	var body struct {
		Status      *string `json:"status"`
		TriageNote  *string `json:"triage_note"`
		TaskRef     *string `json:"task_ref"`
		DuplicateOf *int64  `json:"duplicate_of"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		a.writeErr(w, err)
		return
	}
	fb, err := a.feedbackStore()
	if err != nil {
		a.writeErr(w, err)
		return
	}
	e, err := fb.Triage(r.Context(), viewerOf(principal(r.Context())), id,
		feedback.Update{Status: body.Status, TriageNote: body.TriageNote, TaskRef: body.TaskRef, DuplicateOf: body.DuplicateOf})
	if err != nil {
		a.writeErr(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, e)
}

// serveFeedbackBackup streams a consistent gzip snapshot of the feedback database. Admin only.
func (a *App) serveFeedbackBackup(w http.ResponseWriter, r *http.Request) {
	if err := requireAdmin(principal(r.Context())); err != nil {
		a.writeErr(w, err)
		return
	}
	fb, err := a.feedbackStore()
	if err != nil {
		a.writeErr(w, err)
		return
	}
	tmpDir, err := os.MkdirTemp("", "ptm-feedback-backup-")
	if err != nil {
		a.writeErr(w, err)
		return
	}
	defer os.RemoveAll(tmpDir)
	snap := filepath.Join(tmpDir, "ptm-feedback.db")
	if _, err := fb.DB().ExecContext(r.Context(), `VACUUM INTO ?`, snap); err != nil {
		a.writeErr(w, fmt.Errorf("snapshot feedback database: %w", err))
		return
	}
	f, err := os.Open(snap)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="ptm-feedback.db.gz"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	zw := gzip.NewWriter(w)
	if _, err := io.Copy(zw, f); err != nil {
		a.logf("feedback backup: stream: %v", err)
		return
	}
	_ = zw.Close()
}
