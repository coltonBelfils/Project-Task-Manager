package api

import (
	"net/http"

	"ptm/internal/config"
	"ptm/internal/httpcore"
)

// handleListFeedback lists the agent feedback about ptm that waits for the user's review.
func (s *Server) handleListFeedback(w http.ResponseWriter, r *http.Request) {
	list, err := s.st(r).FeedbackToReview(r.Context(), config.FeedbackProject())
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, list)
}

// handleReviewTask accepts or rejects a task in review.
func (s *Server) handleReviewTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Accept *bool  `json:"accept"`
		Reason string `json:"reason"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	if body.Accept == nil {
		badRequest(w, "accept is required", "Send accept: true, or accept: false with a reason.")
		return
	}
	role, name := actorFromRequest(r)
	t, err := s.st(r).ReviewTask(r.Context(), "", r.PathValue("key"), *body.Accept, body.Reason, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_reviewed", Key: t.Key})
	httpcore.WriteData(w, http.StatusOK, t)
}
