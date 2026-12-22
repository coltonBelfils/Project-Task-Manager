package api

import (
	"net/http"

	"ptm/internal/httpcore"
	"ptm/internal/store"
)

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	includeArchived := r.URL.Query().Get("archived") == "1" || r.URL.Query().Get("archived") == "true"
	projects, err := s.st(r).ListProjects(r.Context(), includeArchived)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, projects)
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var in store.CreateProjectInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeAppError(w, err)
		return
	}
	in.ActorRole, in.ActorName = actorFromRequest(r)
	proj, err := s.st(r).CreateProject(r.Context(), in)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "project_created", Key: proj.Key})
	httpcore.WriteData(w, http.StatusCreated, proj)
}

func (s *Server) handleGetProject(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	proj, err := s.st(r).GetProject(r.Context(), key)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, proj)
}

func (s *Server) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var in store.UpdateProjectInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeAppError(w, err)
		return
	}
	in.ActorRole, in.ActorName = actorFromRequest(r)
	proj, err := s.st(r).UpdateProject(r.Context(), key, in)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "project_updated", Key: proj.Key})
	httpcore.WriteData(w, http.StatusOK, proj)
}
