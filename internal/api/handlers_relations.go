package api

import (
	"net/http"
	"strings"

	"ptm/internal/httpcore"
	"ptm/internal/model"
	"ptm/internal/store"
)

func (s *Server) handleAddDependency(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		DependsOn string `json:"depends_on"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	taskKey, depKey, err := s.st(r).AddDependency(r.Context(), "", key, body.DependsOn, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "dep_added", Key: taskKey})
	httpcore.WriteData(w, http.StatusCreated, map[string]any{"task": taskKey, "depends_on": depKey})
}

func (s *Server) handleRemoveDependency(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	depKey := r.PathValue("depKey")
	role, name := actorFromRequest(r)
	taskKey, resolvedDepKey, err := s.st(r).RemoveDependency(r.Context(), "", key, depKey, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "dep_removed", Key: taskKey})
	httpcore.WriteData(w, http.StatusOK, map[string]any{"removed": true, "task": taskKey, "depends_on": resolvedDepKey})
}

func (s *Server) handleAddReference(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		To           string             `json:"to"`
		RelationType model.RelationType `json:"relation_type"`
		Note         string             `json:"note"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	fromKey, toKey, normType, err := s.st(r).AddReference(r.Context(), "", key, body.To, body.RelationType, body.Note, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "ref_added", Key: fromKey})
	httpcore.WriteData(w, http.StatusCreated, map[string]any{
		"from":          fromKey,
		"to":            toKey,
		"relation_type": normType,
		"note":          strings.TrimSpace(body.Note),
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
		if err := decodeJSON(w, r, &body); err != nil {
			writeAppError(w, err)
			return
		}
		to = body.To
		if relType == "" {
			relType = body.Type
		}
	}
	role, name := actorFromRequest(r)
	fromKey, toKey, err := s.st(r).RemoveReference(r.Context(), "", key, to, relType, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "ref_removed", Key: fromKey})
	httpcore.WriteData(w, http.StatusOK, map[string]any{"removed": true, "from": fromKey, "to": toKey})
}

// handleListRules returns the rules that flag the task (stale_when) and those it triggers (makes_stale).
func (s *Server) handleListRules(w http.ResponseWriter, r *http.Request) {
	d, err := s.st(r).GetTask(r.Context(), "", r.PathValue("key"))
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, map[string]any{"stale_when": d.StaleWhen, "makes_stale": d.MakesStale})
}

// handleAddRule flags {key} needs_update when the task in the body's "when" is done.
func (s *Server) handleAddRule(w http.ResponseWriter, r *http.Request) {
	var body struct {
		When              string `json:"when"`
		Reason            string `json:"reason"`
		IncludeDone       bool   `json:"include_done"`
		CascadeDependents bool   `json:"cascade_dependents"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	rule, err := s.st(r).AddInvalidationRule(r.Context(), "", r.PathValue("key"), store.RuleInput{
		WhenRef: body.When, Reason: body.Reason, IncludeDone: body.IncludeDone, CascadeDependents: body.CascadeDependents,
	}, role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "stale_rule_added", Key: rule.TargetKey})
	httpcore.WriteData(w, http.StatusCreated, rule)
}

func (s *Server) handleRemoveRule(w http.ResponseWriter, r *http.Request) {
	role, name := actorFromRequest(r)
	target, when, err := s.st(r).RemoveInvalidationRule(r.Context(), "", r.PathValue("key"), r.PathValue("whenKey"), role, name)
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: "stale_rule_removed", Key: target})
	httpcore.WriteData(w, http.StatusOK, map[string]any{"removed": true, "target": target, "when": when})
}
