package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"ptm/internal/httpcore"
	"ptm/internal/model"
	"ptm/internal/store"
)

// canonicalKey is the stored form of a task key taken from a request path.
func canonicalKey(key string) string { return strings.ToUpper(strings.TrimSpace(key)) }

func (s *Server) handleListProjectTasks(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	q := r.URL.Query()
	f := store.ListTasksFilter{
		ProjectKey:  key,
		ParentRef:   q.Get("parent"),
		TopLevel:    q.Get("top") == "1" || q.Get("top") == "true",
		Tag:         q.Get("tag"),
		ReadyOnly:   q.Get("ready") == "1" || q.Get("ready") == "true",
		BlockedOnly: q.Get("blocked") == "1" || q.Get("blocked") == "true",
		LeavesOnly:  q.Get("leaves") == "1" || q.Get("leaves") == "true",
	}
	if v := q.Get("status"); v != "" {
		st := model.Status(v)
		if !st.Valid() {
			badRequest(w, fmt.Sprintf("invalid status %q", v), "Valid: todo, in_progress, blocked, done, cancelled.")
			return
		}
		f.Status = &st
	}
	if v := q.Get("for"); v != "" {
		own := model.OwnerRole(v)
		if !own.Valid() {
			badRequest(w, fmt.Sprintf("invalid owner %q", v), "Valid: agent, user.")
			return
		}
		f.OwnerRole = &own
	}
	if v := q.Get("kind"); v != "" {
		k := model.Kind(v)
		if !k.Valid() {
			badRequest(w, fmt.Sprintf("invalid kind %q", v), "Valid: task, decision, question, bug, chore, epic.")
			return
		}
		f.Kind = &k
	}
	if v := q.Get("needs_update"); v != "" {
		if v != "1" && v != "true" && v != "0" && v != "false" {
			badRequest(w, fmt.Sprintf("invalid needs_update %q", v), "Valid: true, false, 1, 0.")
			return
		}
		b := v == "1" || v == "true"
		f.NeedsUpdate = &b
	}
	if v := q.Get("priority"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			badRequest(w, fmt.Sprintf("invalid priority %q", v), "Priority must be 0-3.")
			return
		}
		p := model.Priority(n)
		if !p.Valid() {
			badRequest(w, fmt.Sprintf("invalid priority %d", n), "Priority must be 0-3.")
			return
		}
		f.Priority = &p
	}
	if v := q.Get("difficulty"); v != "" {
		d, err := model.NormalizeDifficulty(v)
		if err != nil {
			writeAppError(w, err)
			return
		}
		f.Difficulty = &d
	}

	tasks, err := s.st(r).ListTasks(r.Context(), f)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, tasks)
}

func (s *Server) handleGetProjectTree(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	q := r.URL.Query()
	opts := store.TreeOptions{
		ProjectKey: key,
		RootRef:    q.Get("root"),
	}
	if v := strings.TrimSpace(q.Get("max_depth")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			badRequest(w, fmt.Sprintf("invalid max_depth %q", v), "max_depth must be an integer >= 0.")
			return
		}
		opts.MaxDepth = &n
	}
	if v := strings.TrimSpace(q.Get("status")); v != "" {
		st := model.Status(v)
		if !st.Valid() {
			badRequest(w, fmt.Sprintf("invalid status %q", v), "Valid: todo, in_progress, blocked, done, cancelled.")
			return
		}
		opts.Status = &st
	}
	tree, err := s.st(r).GetTreeWithOptions(r.Context(), opts)
	if err != nil {
		writeAppError(w, err)
		return
	}
	if q.Get("compact") == "1" || q.Get("compact") == "true" {
		httpcore.WriteData(w, http.StatusOK, model.CompactTree(tree))
		return
	}
	httpcore.WriteData(w, http.StatusOK, tree)
}

func (s *Server) handleBatchCreateTasks(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var in store.BatchCreateTasksInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeAppError(w, err)
		return
	}
	in.ProjectKey = key
	in.ActorRole, in.ActorName = actorFromRequest(r)

	res, err := s.st(r).BatchCreateTasks(r.Context(), in)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "tasks_batch_created", Key: key})
	httpcore.WriteData(w, http.StatusCreated, res)
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var in store.CreateTaskInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeAppError(w, err)
		return
	}
	in.ProjectKey = key
	in.ActorRole, in.ActorName = actorFromRequest(r)

	t, err := s.st(r).CreateTask(r.Context(), in)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_created", Key: t.Key})
	httpcore.WriteData(w, http.StatusCreated, t)
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	detail, err := s.st(r).GetTask(r.Context(), "", key)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, detail)
}

func (s *Server) handleGetTaskContext(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	ctxDossier, err := s.st(r).GetContext(r.Context(), "", key)
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, ctxDossier)
}

func (s *Server) handleUpdateTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var in store.UpdateTaskInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeAppError(w, err)
		return
	}
	in.ActorRole, in.ActorName = actorFromRequest(r)
	t, err := s.st(r).UpdateTask(r.Context(), "", key, in)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_updated", Key: t.Key})
	httpcore.WriteData(w, http.StatusOK, t)
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	cascade := r.URL.Query().Get("cascade") == "1" || r.URL.Query().Get("cascade") == "true"
	force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("force") == "true"
	role, name := actorFromRequest(r)
	if err := s.st(r).RefuseActiveDispatch(r.Context(), "", key, true); err != nil {
		writeAppError(w, err)
		return
	}
	res, err := s.st(r).DeleteTask(r.Context(), "", key, cascade, force, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_deleted", Key: res.Deleted})
	httpcore.WriteData(w, http.StatusOK, res)
}

func (s *Server) handleStartTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		AckStale bool `json:"ack_stale"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	t, err := s.st(r).StartTask(r.Context(), "", key, body.AckStale, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_started", Key: t.Key})
	httpcore.WriteData(w, http.StatusOK, t)
}

func (s *Server) handleDoneTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		Resolution       string `json:"resolution"`
		ByUser           bool   `json:"by_user"`
		CompleteChildren bool   `json:"complete_children"`
		AckStale         bool   `json:"ack_stale"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	if role == model.OwnerUser {
		body.ByUser = true
	}
	if err := s.st(r).RefuseActiveDispatch(r.Context(), "", key, body.CompleteChildren); err != nil {
		writeAppError(w, err)
		return
	}
	res, err := s.st(r).CompleteTask(r.Context(), "", key, body.Resolution, body.ByUser, body.CompleteChildren, body.AckStale, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_completed", Key: res.Task.Key})
	httpcore.WriteData(w, http.StatusOK, res)
}

func (s *Server) handleResolveTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		Resolution string `json:"resolution"`
		ByUser     *bool  `json:"by_user"`
		AckStale   bool   `json:"ack_stale"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	if strings.TrimSpace(body.Resolution) == "" {
		badRequest(w, "resolution is required", "")
		return
	}
	role, name := actorFromRequest(r)
	// Default to user attribution only for user (Web UI) callers; agents must opt in explicitly.
	byUser := role == model.OwnerUser
	if body.ByUser != nil {
		byUser = *body.ByUser
	}
	if err := s.st(r).RefuseActiveDispatch(r.Context(), "", key, false); err != nil {
		writeAppError(w, err)
		return
	}
	res, err := s.st(r).CompleteTask(r.Context(), "", key, body.Resolution, byUser, false, body.AckStale, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_resolved", Key: res.Task.Key})
	httpcore.WriteData(w, http.StatusOK, res)
}

func (s *Server) handleBlockTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		Reason      string `json:"reason"`
		ReviewAfter string `json:"review_after"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	if err := s.st(r).RefuseActiveDispatch(r.Context(), "", key, false); err != nil {
		writeAppError(w, err)
		return
	}
	t, err := s.st(r).BlockTaskWithOptions(r.Context(), "", key, store.BlockOptions{Reason: body.Reason, ReviewAfter: body.ReviewAfter}, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_blocked", Key: t.Key})
	httpcore.WriteData(w, http.StatusOK, t)
}

func (s *Server) handleUnblockTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	role, name := actorFromRequest(r)
	if err := s.st(r).RefuseActiveDispatch(r.Context(), "", key, false); err != nil {
		writeAppError(w, err)
		return
	}
	t, err := s.st(r).UnblockTask(r.Context(), "", key, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_unblocked", Key: t.Key})
	httpcore.WriteData(w, http.StatusOK, t)
}

func (s *Server) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		Reason         string `json:"reason"`
		FlagDependents bool   `json:"flag_dependents"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	if err := s.st(r).RefuseActiveDispatch(r.Context(), "", key, true); err != nil {
		writeAppError(w, err)
		return
	}
	t, impacted, err := s.st(r).CancelTask(r.Context(), "", key, body.Reason, body.FlagDependents, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_cancelled", Key: t.Key})
	if impacted == nil {
		impacted = []model.TaskRef{}
	}
	httpcore.WriteData(w, http.StatusOK, map[string]any{
		"task":                t,
		"impacted_dependents": impacted,
	})
}

func (s *Server) handleReopenTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		FlagDependents bool `json:"flag_dependents"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	if err := s.st(r).RefuseActiveDispatch(r.Context(), "", key, false); err != nil {
		writeAppError(w, err)
		return
	}
	t, dependents, err := s.st(r).ReopenTaskWithOptions(r.Context(), "", key, store.ReopenOptions{FlagDependents: body.FlagDependents}, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_reopened", Key: t.Key})
	httpcore.WriteData(w, http.StatusOK, struct {
		model.Task
		Dependents []model.TaskRef `json:"dependents,omitempty"` // built on, or planned with, the old outcome
	}{t, dependents})
}

func (s *Server) handleMoveTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		Parent string `json:"parent"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	t, err := s.st(r).MoveTask(r.Context(), "", key, body.Parent, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_moved", Key: t.Key})
	httpcore.WriteData(w, http.StatusOK, t)
}

func (s *Server) handleSplitTask(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		Into      []store.SplitSubtaskInput `json:"into"`
		Chain     bool                      `json:"chain"`
		OwnerRole *model.OwnerRole          `json:"owner_role"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	children, err := s.st(r).SplitTaskRich(r.Context(), "", key, body.Into, body.Chain, body.OwnerRole, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "task_split", Key: canonicalKey(key)})
	httpcore.WriteData(w, http.StatusCreated, children)
}

func (s *Server) handleAddComment(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		Body string `json:"body"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	c, err := s.st(r).AddComment(r.Context(), "", key, body.Body, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "comment_added", Key: c.TaskKey})
	httpcore.WriteData(w, http.StatusCreated, c)
}

func (s *Server) handleFlagUpdate(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		Reason            string `json:"reason"`
		IncludeDone       bool   `json:"include_done"`
		CascadeDependents bool   `json:"cascade_dependents"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	res, err := s.st(r).FlagNeedsUpdate(r.Context(), "", key, body.Reason, body.IncludeDone, body.CascadeDependents, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "flagged_needs_update", Key: canonicalKey(key)})
	httpcore.WriteData(w, http.StatusOK, res)
}

func (s *Server) handleClearUpdate(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		Recursive bool   `json:"recursive"`
		ForceAll  bool   `json:"force_all"`
		Note      string `json:"note"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	res, err := s.st(r).ClearNeedsUpdate(r.Context(), "", key, body.Recursive, body.ForceAll, body.Note, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "cleared_needs_update", Key: canonicalKey(key)})
	httpcore.WriteData(w, http.StatusOK, res)
}

func (s *Server) handleWhyBlocked(w http.ResponseWriter, r *http.Request) {
	exp, err := s.st(r).WhyBlocked(r.Context(), "", r.PathValue("key"))
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, exp)
}
