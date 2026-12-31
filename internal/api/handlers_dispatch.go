package api

import (
	"cmp"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"ptm/internal/dispatch"
	"ptm/internal/httpcore"
	"ptm/internal/model"
	"ptm/internal/orchstore"
	"ptm/internal/store"
)

// The dispatch API (spec §5.8, PTM-399). ptm serve cannot reach ptm-link, so starting,
// cancelling, retrying and redirecting runs records a dispatch request (202 Accepted) that the
// MCP server carries out within seconds; the request then shows the run it made or why it
// failed (GET .../dispatch/requests), and SSE reports the change. Reads and the plan preview
// come straight from the database. Every write is the user's: agents are refused, so a
// prompt cannot raise its own autonomy, budget or model.

// userOnlyTo refuses an agent actor.
func userOnlyTo(r *http.Request, what string) error {
	if role, _ := actorFromRequest(r); role == model.OwnerAgent {
		return model.NewAppError(model.ErrCodeForbidden, "only the user can "+what, "Dispatch controls are the user's; agents report through ptm_finish or ptm_ask.")
	}
	return nil
}

func requestedBy(r *http.Request) string {
	if _, name := actorFromRequest(r); name != "" {
		return name
	}
	return "user"
}

// targetFrom reads a band/model pin from query parameters.
func targetFrom(r *http.Request) (dispatch.Target, error) {
	q := r.URL.Query()
	tg := dispatch.Target{Provider: strings.TrimSpace(q.Get("provider")), Model: strings.TrimSpace(q.Get("model")), Effort: strings.TrimSpace(q.Get("effort"))}
	if b := q.Get("band"); b != "" {
		n, err := strconv.Atoi(b)
		if err != nil {
			return tg, model.NewAppError(model.ErrCodeValidation, "band must be a number", "")
		}
		tg.Band = n
	}
	return tg, nil
}

// planner is an orchestrator for read-only routing: it never runs link commands.
func (s *Server) planner(st *store.Store) *dispatch.Orchestrator {
	return &dispatch.Orchestrator{
		Store:   orchstore.Store{S: st},
		Dossier: st.GetContext,
	}
}

// GET /api/v1/projects/{key}/dispatch/info[?agent=&band=&provider=&runnable_only=1&max_expense_tier=N]
func (s *Server) handleDispatchInfo(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := model.DispatchInfoFilter{
		Provider:     strings.TrimSpace(q.Get("provider")),
		RunnableOnly: q.Get("runnable_only") == "1" || q.Get("runnable_only") == "true",
	}
	if raw := strings.TrimSpace(q.Get("band")); raw != "" {
		b, err := strconv.Atoi(raw)
		if err != nil || !model.ValidBand(b, false) {
			badRequest(w, fmt.Sprintf("invalid band %q", raw), "Use a band from 1 to 9, or leave it out for all.")
			return
		}
		filter.Band = b
	}
	if raw := strings.TrimSpace(q.Get("max_expense_tier")); raw != "" {
		tier, err := strconv.Atoi(raw)
		if err != nil || tier < 0 || tier > 5 {
			badRequest(w, fmt.Sprintf("invalid max_expense_tier %q", raw), "Use an expense tier from 0 to 5, or leave it out for all.")
			return
		}
		filter.MaxExpenseTier = &tier
	}
	agent := strings.TrimSpace(q.Get("agent"))
	if agent == "" {
		if role, name := actorFromRequest(r); role == model.OwnerAgent && name != "" {
			agent = name
		}
	}
	info, err := s.planner(s.st(r)).Info(r.Context(), r.PathValue("key"), agent, filter)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, info)
}

// GET /api/v1/projects/{key}/dispatch/plan?task=KEY[&band=&provider=&model=&effort=&script=1&read_only=1]
func (s *Server) handleDispatchPlan(w http.ResponseWriter, r *http.Request) {
	task := strings.TrimSpace(r.URL.Query().Get("task"))
	if task == "" {
		writeAppError(w, model.NewAppError(model.ErrCodeValidation, "task is required", "GET .../dispatch/plan?task=KEY"))
		return
	}
	tg, err := targetFrom(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	q := r.URL.Query()
	script := q.Get("script") == "1" || q.Get("script") == "true"
	readOnly := q.Get("read_only") == "1" || q.Get("read_only") == "true"
	st := s.st(r)
	plan, err := s.planner(st).PreviewWithOpts(r.Context(), r.PathValue("key"), task, tg, script, readOnly)
	if err != nil {
		writeAppError(w, err)
		return
	}
	out := map[string]any{"plan": plan}
	if readOnly {
		out["read_only"] = true
	}
	if t, err := st.GetTask(r.Context(), r.PathValue("key"), task); err == nil {
		out["task"] = map[string]any{"key": t.Key, "title": t.Title, "status": t.Status, "difficulty": t.Difficulty,
			"worker_ready": model.WorkerReady(t.Task), "readiness_gaps": model.ReadinessGaps(t.Task), "effective_state": t.EffectiveState}
		open := []string{}
		for _, d := range t.BlockingDeps {
			open = append(open, d.Key)
		}
		out["task"].(map[string]any)["blocked_by"] = open
	}
	httpcore.WriteData(w, http.StatusOK, out)
}

// GET /api/v1/projects/{key}/dispatch/runs[?active=1&task=&limit=] and GET /api/v1/dispatch/runs
func (s *Server) handleListDispatchRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	runs, err := s.st(r).ListDispatchRuns(r.Context(), store.DispatchRunFilter{ProjectKey: r.PathValue("key"), TaskKey: q.Get("task"),
		ActiveOnly: q.Get("active") == "1" || q.Get("active") == "true", Limit: limit})
	if err != nil {
		writeAppError(w, err)
		return
	}
	if runs == nil {
		runs = []model.DispatchRun{}
	}
	httpcore.WriteData(w, http.StatusOK, runs)
}

// dispatchBody is POST .../dispatch/runs: one task or several, and how to run them.
type dispatchBody struct {
	Task  string   `json:"task"`
	Tasks []string `json:"tasks"`
	model.DispatchRequestPayload
}

// POST /api/v1/projects/{key}/dispatch/runs → 202 with the requests made, and per-task errors.
func (s *Server) handleCreateDispatchRuns(w http.ResponseWriter, r *http.Request) {
	if err := userOnlyTo(r, "start dispatch runs"); err != nil {
		writeAppError(w, err)
		return
	}
	var in dispatchBody
	if err := decodeJSON(w, r, &in); err != nil {
		writeAppError(w, err)
		return
	}
	tasks := in.Tasks
	if in.Task != "" {
		tasks = append([]string{in.Task}, tasks...)
	}
	if len(tasks) == 0 {
		writeAppError(w, model.NewAppError(model.ErrCodeValidation, "task or tasks is required", ""))
		return
	}
	if len(tasks) > 50 {
		writeAppError(w, model.NewAppError(model.ErrCodeValidation, "at most 50 tasks at once", ""))
		return
	}
	project := r.PathValue("key")
	st := s.st(r)
	if _, err := st.GetProject(r.Context(), project); err != nil {
		writeAppError(w, err)
		return
	}
	reqs := []model.DispatchRequest{}
	var errs []map[string]string
	var refused error
	for _, t := range tasks {
		q, err := st.EnqueueDispatchRequest(r.Context(), model.NewDispatchRequest{ProjectKey: project, TaskKey: t,
			Action: model.RequestDispatch, Payload: in.DispatchRequestPayload, RequestedBy: requestedBy(r)})
		if err != nil {
			refused = cmp.Or(refused, err)
			errs = append(errs, map[string]string{"task": t, "error": err.Error()})
			continue
		}
		reqs = append(reqs, q)
	}
	if len(reqs) == 0 {
		writeAppError(w, refused)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "dispatch_request", Key: strings.ToUpper(project)})
	httpcore.WriteData(w, http.StatusAccepted, map[string]any{"requests": reqs, "errors": errs})
}

// GET /api/v1/projects/{key}/dispatch/requests[?open=1&limit=]
func (s *Server) handleListDispatchRequests(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	reqs, err := s.st(r).ListDispatchRequests(r.Context(), store.DispatchRequestFilter{ProjectKey: r.PathValue("key"),
		OpenOnly: q.Get("open") == "1" || q.Get("open") == "true", Limit: limit})
	if err != nil {
		writeAppError(w, err)
		return
	}
	if reqs == nil {
		reqs = []model.DispatchRequest{}
	}
	httpcore.WriteData(w, http.StatusOK, reqs)
}

// GET /api/v1/projects/{key}/dispatch/settings
func (s *Server) handleGetDispatchSettings(w http.ResponseWriter, r *http.Request) {
	ds, err := s.st(r).GetDispatchSettings(r.Context(), r.PathValue("key"))
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, ds)
}

// PATCH /api/v1/projects/{key}/dispatch/settings
func (s *Server) handlePatchDispatchSettings(w http.ResponseWriter, r *http.Request) {
	if err := userOnlyTo(r, "change dispatch settings"); err != nil {
		writeAppError(w, err)
		return
	}
	var patch model.DispatchSettingsPatch
	if err := decodeJSON(w, r, &patch); err != nil {
		writeAppError(w, err)
		return
	}
	ds, err := s.st(r).UpdateDispatchSettings(r.Context(), r.PathValue("key"), patch)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "dispatch_settings", Key: ds.ProjectKey})
	httpcore.WriteData(w, http.StatusOK, ds)
}

func runID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, model.NewAppError(model.ErrCodeValidation, "run id must be a positive number", "")
	}
	return id, nil
}

// GET /api/v1/dispatch/runs/{id}: the run and the requests made about it.
func (s *Server) handleGetDispatchRun(w http.ResponseWriter, r *http.Request) {
	id, err := runID(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	run, err := s.st(r).GetDispatchRun(r.Context(), id)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, run)
}

// POST /api/v1/dispatch/runs/{id}/{action}: cancel, retry or redirect (202 with the request).
func (s *Server) handleDispatchRunAction(w http.ResponseWriter, r *http.Request) {
	if err := userOnlyTo(r, "control dispatch runs"); err != nil {
		writeAppError(w, err)
		return
	}
	id, err := runID(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	action := r.PathValue("action")
	switch action {
	case model.RequestCancel, model.RequestRetry, model.RequestRedirect:
	case "pause", "resume":
		writeAppError(w, model.NewAppError(model.ErrCodeValidation, "pausing and resuming a single run is not available yet (PTM-376)",
			"Cancel the run (its work stays committed on the task branch) and retry it later, or pause the project's queue with PATCH .../dispatch/settings {\"dispatch_paused\": true}."))
		return
	default:
		writeAppError(w, model.NewAppError(model.ErrCodeNotFound, "unknown run action "+action, "Use cancel, retry or redirect."))
		return
	}
	var payload model.DispatchRequestPayload
	if err := decodeJSON(w, r, &payload); err != nil {
		writeAppError(w, err)
		return
	}
	q, err := s.st(r).EnqueueDispatchRequest(r.Context(), model.NewDispatchRequest{RunID: id, Action: action, Payload: payload, RequestedBy: requestedBy(r)})
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "dispatch_request", Key: q.ProjectKey})
	httpcore.WriteData(w, http.StatusAccepted, q)
}

// GET /api/v1/dispatch/machines: what each ptm-link machine last reported it can run.
func (s *Server) handleDispatchMachines(w http.ResponseWriter, r *http.Request) {
	ms, err := s.st(r).ListMachineCapabilities(r.Context())
	if err != nil {
		writeAppError(w, err)
		return
	}
	if ms == nil {
		ms = []model.MachineCapabilities{}
	}
	httpcore.WriteData(w, http.StatusOK, ms)
}

// GET /api/v1/dispatch/models[?project=KEY&band=N]: the ladder and provider cooldowns.
func (s *Server) handleDispatchModels(w http.ResponseWriter, r *http.Request) {
	band := 0
	if raw := r.URL.Query().Get("band"); raw != "" {
		var err error
		if band, err = strconv.Atoi(raw); err != nil || !model.ValidBand(band, false) {
			badRequest(w, fmt.Sprintf("invalid band %q", raw), "Use a band from 1 to 9, or leave it out for all.")
			return
		}
	}
	st := s.st(r)
	profiles, err := st.ListModelProfiles(r.Context(), store.ModelProfileFilter{ProjectKey: r.URL.Query().Get("project"), Band: band})
	if err != nil {
		writeAppError(w, err)
		return
	}
	health, err := st.ListProviderHealth(r.Context())
	if err != nil {
		writeAppError(w, err)
		return
	}
	if profiles == nil {
		profiles = []model.ModelProfile{}
	}
	if health == nil {
		health = []model.ProviderHealth{}
	}
	httpcore.WriteData(w, http.StatusOK, map[string]any{"profiles": profiles, "health": health})
}

// PUT /api/v1/dispatch/models: create (id 0) or update a model profile.
func (s *Server) handleSaveDispatchModel(w http.ResponseWriter, r *http.Request) {
	if err := userOnlyTo(r, "change model profiles"); err != nil {
		writeAppError(w, err)
		return
	}
	var m model.ModelProfile
	if err := decodeJSON(w, r, &m); err != nil {
		writeAppError(w, err)
		return
	}
	saved, err := s.st(r).SaveModelProfile(r.Context(), m)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "model_profile"})
	httpcore.WriteData(w, http.StatusOK, saved)
}

// DELETE /api/v1/dispatch/models/{id}
func (s *Server) handleDeleteDispatchModel(w http.ResponseWriter, r *http.Request) {
	if err := userOnlyTo(r, "change model profiles"); err != nil {
		writeAppError(w, err)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeAppError(w, model.NewAppError(model.ErrCodeValidation, "id must be a number", ""))
		return
	}
	if err := s.st(r).DeleteModelProfile(r.Context(), id); err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "model_profile"})
	httpcore.WriteData(w, http.StatusOK, map[string]any{"deleted": id})
}
