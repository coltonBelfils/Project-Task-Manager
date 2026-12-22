package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"ptm/internal/feedback"
	"ptm/internal/httpcore"
	"ptm/internal/model"
	"ptm/internal/store"
)

// feedbackFor opens the feedback database and works out who is looking (the request's user).
func (s *Server) feedbackFor(r *http.Request) (*feedback.Store, feedback.Viewer, model.User, error) {
	if s.feedback == nil {
		return nil, feedback.Viewer{}, model.User{}, model.NewAppError(model.ErrCodeGeneral, "feedback is not enabled on this server", "")
	}
	user, err := store.NewAccounts(s.st(r).DB()).UserByID(r.Context(), s.st(r).UserID())
	if err != nil {
		return nil, feedback.Viewer{}, model.User{}, err
	}
	fb, err := s.feedback()
	if err != nil {
		return nil, feedback.Viewer{}, model.User{}, err
	}
	return fb, feedback.Viewer{UserID: user.ID, Admin: user.IsAdmin}, user, nil
}

func feedbackID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, model.NewAppError(model.ErrCodeValidation, "invalid feedback id "+strconv.Quote(r.PathValue("id")), "")
	}
	return id, nil
}

func (s *Server) handleListFeedback(w http.ResponseWriter, r *http.Request) {
	fb, v, _, err := s.feedbackFor(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	if _, err := fb.SyncTasks(r.Context(), v, s.st(r)); err != nil {
		writeAppError(w, err)
		return
	}
	q := r.URL.Query()
	f := feedback.Filter{Status: q.Get("status"), Category: q.Get("category"), Tool: q.Get("tool"), Since: q.Get("since")}
	// Like the CLI: open items unless asked for "all" or a specific status.
	switch {
	case f.Status == "":
		f.Status = "open"
	case strings.EqualFold(f.Status, "all"):
		f.Status = ""
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeAppError(w, model.NewAppError(model.ErrCodeValidation, "invalid limit", ""))
			return
		}
		f.Limit = n
	}
	if raw := q.Get("user_id"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			writeAppError(w, model.NewAppError(model.ErrCodeValidation, "invalid user_id", ""))
			return
		}
		f.UserID = n
	}
	if f.Since != "" {
		if t, err := time.Parse("2006-01-02", f.Since); err == nil {
			f.Since = t.UTC().Format(time.RFC3339Nano)
		}
	}
	list, err := fb.List(r.Context(), v, f)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, list)
}

func (s *Server) handleGetFeedback(w http.ResponseWriter, r *http.Request) {
	id, err := feedbackID(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	fb, v, _, err := s.feedbackFor(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	if _, err := fb.SyncTasks(r.Context(), v, s.st(r)); err != nil {
		writeAppError(w, err)
		return
	}
	e, err := fb.Get(r.Context(), v, id)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, e)
}

func (s *Server) handleTriageFeedback(w http.ResponseWriter, r *http.Request) {
	id, err := feedbackID(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	var body struct {
		Status      *string `json:"status"`
		TriageNote  *string `json:"triage_note"`
		TaskRef     *string `json:"task_ref"`
		DuplicateOf *int64  `json:"duplicate_of"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	fb, v, _, err := s.feedbackFor(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	e, err := fb.Triage(r.Context(), v, id, feedback.Update{Status: body.Status, TriageNote: body.TriageNote, TaskRef: body.TaskRef, DuplicateOf: body.DuplicateOf})
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "feedback_updated"})
	httpcore.WriteData(w, http.StatusOK, e)
}

func (s *Server) handleAddFeedback(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Category   string `json:"category"`
		Summary    string `json:"summary"`
		Tool       string `json:"tool"`
		Severity   string `json:"severity"`
		Details    string `json:"details"`
		Suggestion string `json:"suggestion"`
		Example    string `json:"example"`
		Project    string `json:"project"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	fb, _, user, err := s.feedbackFor(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	e, dup, err := fb.Add(r.Context(), feedback.Input{
		UserID: user.ID, UserHandle: user.Handle, AuthorRole: string(role), AuthorName: name, ClientName: "ptm-web",
		ProjectKey: body.Project, Category: body.Category, Tool: body.Tool, Severity: body.Severity,
		Summary: body.Summary, Details: body.Details, Suggestion: body.Suggestion, Example: body.Example,
	})
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "feedback_updated"})
	status := http.StatusCreated
	if dup {
		status = http.StatusOK
	}
	httpcore.WriteData(w, status, e)
}

func (s *Server) handlePromoteFeedback(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs     []int64 `json:"ids"`
		Project string  `json:"project"`
		Title   string  `json:"title"`
		Parent  string  `json:"parent"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	fb, v, _, err := s.feedbackFor(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	res, err := fb.Promote(r.Context(), v, s.st(r), feedback.PromoteInput{
		IDs: body.IDs, ProjectKey: body.Project, Title: body.Title, ParentRef: body.Parent, ActorRole: role, ActorName: name,
	})
	if res.Task.Key != "" {
		s.publish(r, ChangeEvent{Source: "api", Action: "task_created", Key: res.Task.Key})
	}
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "feedback_updated"})
	httpcore.WriteData(w, http.StatusCreated, res)
}
