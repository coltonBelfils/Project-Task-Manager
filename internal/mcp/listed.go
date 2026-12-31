package mcp

import (
	"slices"
	"strings"
)

// tools/list shows a shorter view of the core tools than their full definitions: every session
// pays for each byte of it. Calls are checked against the full definitions, so what is left out
// here still works; ptm_guide topic "reference" describes it.

// unlistedParams are parameters a caller has no use for: telemetry comes from ptm-link and the
// dispatcher, and clear_update is the old name of clear_stale.
var unlistedParams = map[string][]string{
	"ptm_update": {"telemetry", "clear_update"},
	"ptm_done":   {"telemetry"},
}

// commonParams mean the same in every tool; serverInstructions explains them once.
var commonParams = []string{"agent", "project", "cwd", "verbose"}

// batchParams are the lists whose items take the same fields as the tool itself.
var batchParams = []string{"items", "tasks"}

// listing is what a server's options leave out of tools/list.
type listing struct {
	worker                                         bool // a worker connection: nothing left out
	noFeedback, noWorkerToken, noToken, noDispatch bool
}

// listedTools is what tools/list shows.
func (s *Server) listedTools() []Tool {
	l := listing{
		worker:        s.opts.WorkerTask != "",
		noFeedback:    s.opts.FeedbackProject == "",
		noWorkerToken: s.opts.WorkerTokens == nil,
		noToken:       s.opts.ListTokens == nil || s.opts.RevokeToken == nil,
		noDispatch:    s.opts.Dispatch == nil,
	}
	if cached, ok := s.catalog.lists.Load(l); ok {
		return cached.([]Tool)
	}
	out := make([]Tool, 0, len(s.catalog.core))
	for _, t := range s.catalog.core {
		if l.worker {
			out = append(out, t)
			continue
		}
		if t.Name == "ptm_feedback" && l.noFeedback {
			continue
		}
		if t.Name == "ptm_dispatch" && l.noDispatch {
			continue
		}
		if t.Name == "ptm_team" {
			t = l.withoutTokenActions(t)
		}
		out = append(out, listedTool(t))
	}
	s.catalog.lists.Store(l, out)
	return out
}

func listedTool(t Tool) Tool {
	full, ok := t.InputSchema["properties"].(map[string]any)
	if !ok {
		return t
	}
	props := make(map[string]any, len(full))
	for name, v := range full {
		p, ok := v.(map[string]any)
		if !ok || slices.Contains(unlistedParams[t.Name], name) {
			continue
		}
		short := withoutDescriptions(p).(map[string]any)
		if d, ok := p["description"]; ok && !slices.Contains(commonParams, name) {
			short["description"] = d
		}
		if item, ok := p["items"].(map[string]any); ok && slices.Contains(batchParams, name) {
			short["items"] = listedItem(t.Name, item, full)
		}
		props[name] = short
	}
	schema := make(map[string]any, len(t.InputSchema))
	for k, v := range t.InputSchema {
		schema[k] = v
	}
	schema["properties"] = props
	t.InputSchema = schema
	return t
}

// listedItem names every field of a batch item with only its type when the tool has the same
// parameter, which gives the rest. The names stay: some clients let a model write only the
// fields a schema declares.
func listedItem(tool string, item, params map[string]any) map[string]any {
	out := withoutDescriptions(item).(map[string]any)
	props, _ := out["properties"].(map[string]any)
	for name, v := range props {
		if slices.Contains(unlistedParams[tool], name) {
			delete(props, name)
		} else if _, same := params[name]; same {
			props[name] = typeOnly(v.(map[string]any))
		}
	}
	return out
}

func typeOnly(p map[string]any) map[string]any {
	out := map[string]any{"type": p["type"]}
	if items, ok := p["items"].(map[string]any); ok { // clients refuse an array without items
		out["items"] = map[string]any{"type": items["type"]}
	}
	return out
}

// withoutDescriptions copies a schema without its descriptions and strictness: nested fields repeat described
// ones or are named plainly enough. tmp_id keeps its text, because it exists only in items.
func withoutDescriptions(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := make(map[string]any, len(m))
	for k, c := range m {
		if _, text := c.(string); (text && k == "description") || k == "additionalProperties" {
			continue // the server refuses unknown fields all the same
		}
		if k != "tmp_id" {
			c = withoutDescriptions(c)
		}
		out[k] = c
	}
	return out
}

// withoutTokenActions drops the ptm_team actions on tokens that this server cannot carry out: a
// server on stdio has no accounts.
func (l listing) withoutTokenActions(t Tool) Tool {
	var actions, params []string
	reword := map[string]string{} // parameter -> the part of its description to leave out
	desc := t.Description
	if l.noWorkerToken {
		actions, params = append(actions, "worker_token"), append(params, "ttl")
		desc = strings.Replace(desc, teamWorkerTokenText, "", 1)
		reword["name"], reword["task"] = " worker_token: worker's agent name.", ", worker_token"
	}
	if l.noToken {
		actions, params = append(actions, "tokens", "revoke_token"), append(params, "token")
		desc = strings.Replace(desc, teamTokensText, "", 1)
	}
	if len(actions) == 0 {
		return t
	}
	full := t.InputSchema["properties"].(map[string]any)
	props := make(map[string]any, len(full))
	for name, p := range full {
		if slices.Contains(params, name) {
			continue
		}
		if cut := reword[name]; cut != "" {
			p = strProp(strings.Replace(p.(map[string]any)["description"].(string), cut, "", 1))
		}
		props[name] = p
	}
	action := full["action"].(map[string]any)
	enum := slices.DeleteFunc(slices.Clone(action["enum"].([]string)), func(a string) bool { return slices.Contains(actions, a) })
	props["action"] = strProp(action["description"].(string), enum...)
	t.Description, t.InputSchema = desc, objSchema(props)
	return t
}
