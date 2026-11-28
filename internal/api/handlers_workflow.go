package api

import (
	"net/http"
	"strconv"
)

func (s *Server) handleGetProjectGraph(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	graph, err := s.store.GetProjectGraph(r.Context(), key)
	if err != nil {
		writeAppError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, graph)
}

func (s *Server) handleGetProjectNext(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	limit := 10
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	report, err := s.store.GetNext(r.Context(), key, false, limit)
	if err != nil {
		writeAppError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleGetProjectStale(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	directOnly := r.URL.Query().Get("direct") == "1" || r.URL.Query().Get("direct") == "true"
	groups, err := s.store.ListStale(r.Context(), key, false, directOnly)
	if err != nil {
		writeAppError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, groups)
}

func (s *Server) handleGetProjectLint(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	issues, err := s.store.Lint(r.Context(), key, false)
	if err != nil {
		writeAppError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, issues)
}

func (s *Server) handleUserQueue(w http.ResponseWriter, r *http.Request) {
	projKey := r.URL.Query().Get("project")
	allProjects := projKey == ""
	items, err := s.store.GetUserQueue(r.Context(), projKey, allProjects)
	if err != nil {
		writeAppError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleGlobalStale(w http.ResponseWriter, r *http.Request) {
	projKey := r.URL.Query().Get("project")
	allProjects := projKey == ""
	directOnly := r.URL.Query().Get("direct") == "1" || r.URL.Query().Get("direct") == "true"
	groups, err := s.store.ListStale(r.Context(), projKey, allProjects, directOnly)
	if err != nil {
		writeAppError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, groups)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	projKey := r.URL.Query().Get("project")
	allProjects := projKey == ""
	tasks, err := s.store.Search(r.Context(), projKey, allProjects, q)
	if err != nil {
		writeAppError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tasks)
}

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	projKey := r.URL.Query().Get("project")
	allProjects := projKey == ""
	limit := 40
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	events, err := s.store.ListActivity(r.Context(), projKey, allProjects, limit)
	if err != nil {
		writeAppError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, events)
}
