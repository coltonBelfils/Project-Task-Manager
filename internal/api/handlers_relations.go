package api

import (
	"net/http"

	"ptm/internal/model"
)

func (s *Server) handleAddDependency(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		DependsOn string `json:"depends_on"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	if err := s.store.AddDependency(r.Context(), "", key, body.DependsOn, role, name); err != nil {
		writeAppError(w, err)
		return
	}
	s.broadcaster.Publish(ChangeEvent{Source: "api", Action: "dep_added", Key: key})
	writeJSON(w, http.StatusCreated, map[string]any{"task": key, "depends_on": body.DependsOn})
}

func (s *Server) handleRemoveDependency(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	depKey := r.PathValue("depKey")
	role, name := actorFromRequest(r)
	if err := s.store.RemoveDependency(r.Context(), "", key, depKey, role, name); err != nil {
		writeAppError(w, err)
		return
	}
	s.broadcaster.Publish(ChangeEvent{Source: "api", Action: "dep_removed", Key: key})
	writeJSON(w, http.StatusOK, map[string]any{"removed": true, "task": key, "depends_on": depKey})
}

func (s *Server) handleAddReference(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		To           string             `json:"to"`
		RelationType model.RelationType `json:"relation_type"`
		Note         string             `json:"note"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	if err := s.store.AddReference(r.Context(), "", key, body.To, body.RelationType, body.Note, role, name); err != nil {
		writeAppError(w, err)
		return
	}
	s.broadcaster.Publish(ChangeEvent{Source: "api", Action: "ref_added", Key: key})
	writeJSON(w, http.StatusCreated, map[string]any{
		"from":          key,
		"to":            body.To,
		"relation_type": body.RelationType,
		"note":          body.Note,
	})
}

func (s *Server) handleRemoveReference(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	q := r.URL.Query()
	to := q.Get("to")
	relType := model.RelationType(q.Get("type"))
	if to == "" {
		var body struct {
			To   string             `json:"to"`
			Type model.RelationType `json:"relation_type"`
		}
		_ = decodeJSON(r, &body)
		to = body.To
		if relType == "" {
			relType = body.Type
		}
	}
	role, name := actorFromRequest(r)
	if err := s.store.RemoveReference(r.Context(), "", key, to, relType, role, name); err != nil {
		writeAppError(w, err)
		return
	}
	s.broadcaster.Publish(ChangeEvent{Source: "api", Action: "ref_removed", Key: key})
	writeJSON(w, http.StatusOK, map[string]any{"removed": true, "from": key, "to": to})
}
