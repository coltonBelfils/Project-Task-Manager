package api

import (
	"net/http"
	"strconv"

	"ptm/internal/httpcore"
	"ptm/internal/model"
)

// handleExpenseTierChanges lists the audit trail of expense tier moves (PTM-332).
func (s *Server) handleExpenseTierChanges(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	changes, err := s.st(r).ListExpenseTierChanges(r.Context(), r.URL.Query().Get("status"), limit)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, changes)
}

// handleRecalibrateExpenseTiers moves tiers to follow observed cost now.
func (s *Server) handleRecalibrateExpenseTiers(w http.ResponseWriter, r *http.Request) {
	rep, err := s.st(r).RecalibrateExpenseTiers(r.Context())
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "expense_tier"})
	httpcore.WriteData(w, http.StatusOK, rep)
}

// handleDecideExpenseTierChange approves or rejects a pending move. Only the user may: a
// pending move is one that would stop a model needing the user's approval.
func (s *Server) handleDecideExpenseTierChange(w http.ResponseWriter, r *http.Request) {
	if role, _ := actorFromRequest(r); role == model.OwnerAgent {
		writeAppError(w, model.NewAppError(model.ErrCodeForbidden, "only the user can approve or reject an expense tier change", ""))
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeAppError(w, model.NewAppError(model.ErrCodeValidation, "id must be a number", ""))
		return
	}
	var in struct {
		Approve *bool `json:"approve"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		writeAppError(w, err)
		return
	}
	if in.Approve == nil {
		writeAppError(w, model.NewAppError(model.ErrCodeValidation, "approve is required", "Send {\"approve\": true} or {\"approve\": false}."))
		return
	}
	c, err := s.st(r).DecideExpenseTierChange(r.Context(), id, *in.Approve)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "expense_tier"})
	httpcore.WriteData(w, http.StatusOK, c)
}
