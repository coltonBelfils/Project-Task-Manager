package api

import (
	"net/http"
	"strconv"

	"ptm/internal/httpcore"
	"ptm/internal/model"
)

func (s *Server) handleGetProjectGraph(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	graph, err := s.st(r).GetProjectGraph(r.Context(), key)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, graph)
}

func (s *Server) handleGetProjectNext(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	limit := 10
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	report, err := s.st(r).GetNext(r.Context(), key, false, limit)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, report)
}

func (s *Server) handleGetProjectStale(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	directOnly := r.URL.Query().Get("direct") == "1" || r.URL.Query().Get("direct") == "true"
	groups, err := s.st(r).ListStale(r.Context(), key, false, directOnly)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, groups)
}

func (s *Server) handleGetProjectLint(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	issues, err := s.st(r).Lint(r.Context(), key, false)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, issues)
}

func (s *Server) handleUserQueue(w http.ResponseWriter, r *http.Request) {
	projKey := r.URL.Query().Get("project")
	allProjects := projKey == ""
	items, err := s.st(r).GetUserQueue(r.Context(), projKey, allProjects)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, items)
}

func (s *Server) handleGlobalStale(w http.ResponseWriter, r *http.Request) {
	projKey := r.URL.Query().Get("project")
	allProjects := projKey == ""
	directOnly := r.URL.Query().Get("direct") == "1" || r.URL.Query().Get("direct") == "true"
	groups, err := s.st(r).ListStale(r.Context(), projKey, allProjects, directOnly)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, groups)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	projKey := r.URL.Query().Get("project")
	allProjects := projKey == ""
	tasks, err := s.st(r).Search(r.Context(), projKey, allProjects, q)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, tasks)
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
	var events []model.ActivityEvent
	var err error
	if task := r.URL.Query().Get("task"); task != "" { // one task's history, with the text its updates replaced
		events, err = s.st(r).TaskActivity(r.Context(), projKey, task, limit)
	} else {
		events, err = s.st(r).ListActivity(r.Context(), projKey, allProjects, limit)
	}
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, events)
}

// handleEfficiency returns the execution telemetry report for ?project=KEY, or for all projects.
func (s *Server) handleEfficiency(w http.ResponseWriter, r *http.Request) {
	projKey := r.URL.Query().Get("project")
	rep, err := s.st(r).EfficiencyReport(r.Context(), projKey, projKey == "")
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, rep)
}

// handleCostReport returns tokens and cost per provider/model/effort, with expense tiers and
// their history, for ?project=KEY or for all projects (PTM-333).
func (s *Server) handleCostReport(w http.ResponseWriter, r *http.Request) {
	projKey := r.URL.Query().Get("project")
	rep, err := s.st(r).CostReport(r.Context(), projKey, projKey == "")
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, rep)
}
