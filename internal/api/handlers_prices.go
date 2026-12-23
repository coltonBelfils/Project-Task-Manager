package api

import (
	"net/http"

	"ptm/internal/httpcore"
	"ptm/internal/model"
)

// handleModelPrices lists the price table costs are estimated from.
func (s *Server) handleModelPrices(w http.ResponseWriter, r *http.Request) {
	prices, err := s.st(r).ListModelPrices(r.Context())
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, prices)
}

// userOnly refuses agents: prices decide what their own runs are reported to cost.
func userOnly(r *http.Request) error {
	if role, _ := actorFromRequest(r); role == model.OwnerAgent {
		return model.NewAppError(model.ErrCodeForbidden, "only the user can change model prices", "")
	}
	return nil
}

func (s *Server) handleSaveModelPrice(w http.ResponseWriter, r *http.Request) {
	var in model.ModelPrice
	err := userOnly(r)
	if err == nil {
		err = decodeJSON(w, r, &in)
	}
	if err == nil {
		in, err = s.st(r).SaveModelPrice(r.Context(), in)
	}
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "model_price"})
	httpcore.WriteData(w, http.StatusOK, in)
}

// handleDeleteModelPrice drops the user's own price for ?provider=&model=.
func (s *Server) handleDeleteModelPrice(w http.ResponseWriter, r *http.Request) {
	err := userOnly(r)
	if err == nil {
		err = s.st(r).DeleteModelPrice(r.Context(), r.URL.Query().Get("provider"), r.URL.Query().Get("model"))
	}
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "model_price"})
	httpcore.WriteData(w, http.StatusOK, nil)
}
