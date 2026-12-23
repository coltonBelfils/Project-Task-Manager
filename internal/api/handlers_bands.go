package api

import (
	"net/http"
	"strconv"

	"ptm/internal/httpcore"
)

// handleBandChanges lists the audit trail of band placement and starting-band changes (PTM-320).
func (s *Server) handleBandChanges(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	changes, err := s.st(r).ListBandChanges(r.Context(), q.Get("kind"), q.Get("status"), limit)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, changes)
}

// handleLadderChanges lists what new default model ladders changed in the user's profiles.
func (s *Server) handleLadderChanges(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	changes, err := s.st(r).ListLadderChanges(r.Context(), limit)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, changes)
}

// handleRecalibrateBands moves band placements and learned starting bands to follow dispatch
// outcomes now, and returns the changes and each project's starting-band evidence.
func (s *Server) handleRecalibrateBands(w http.ResponseWriter, r *http.Request) {
	rep, err := s.st(r).RecalibrateBands(r.Context())
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "model_band"})
	httpcore.WriteData(w, http.StatusOK, rep)
}
