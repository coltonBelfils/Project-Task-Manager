package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"ptm/internal/model"
	"ptm/internal/store"
)

// hostedOptions are the options of a server that offers everything, as the hosted one does.
func hostedOptions(name string) Options {
	return Options{ActorRole: model.OwnerAgent, ActorName: name,
		FeedbackProject: "PTM",
		WorkerTokens:    func(context.Context, store.WorkerTokenInput) (model.NewAPIToken, error) { panic("unused") },
		ListTokens:      func(context.Context) ([]model.APIToken, error) { panic("unused") },
		RevokeToken:     func(context.Context, string) (model.APIToken, error) { panic("unused") },
		Dispatch:        stubDispatch{},
	}
}

type stubDispatch struct{}

func (stubDispatch) Info(context.Context, string, string, model.DispatchInfoFilter) (model.DispatchInfo, error) {
	panic("unused")
}
func (stubDispatch) Preview(context.Context, string, string, string, model.DispatchTarget, bool) (model.DispatchPlanView, error) {
	panic("unused")
}
func (stubDispatch) Start(context.Context, string, string, []string, model.DispatchTarget, string, bool) (model.DispatchStartResult, error) {
	panic("unused")
}
func (stubDispatch) Runs(context.Context, string, string, int64, bool, int) ([]model.DispatchRun, error) {
	panic("unused")
}
func (stubDispatch) Cancel(context.Context, string, int64, string) (model.DispatchRun, error) {
	panic("unused")
}
func (stubDispatch) Retry(context.Context, string, int64, model.DispatchTarget) (model.DispatchRun, error) {
	panic("unused")
}
func (stubDispatch) Redirect(context.Context, string, int64, model.DispatchTarget, string) (model.DispatchRun, error) {
	panic("unused")
}

func listed(t *testing.T, s *Server) map[string]Tool {
	t.Helper()
	res, rpcErr := request(t, s, "tools/list")
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Tools []Tool }
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	m := map[string]Tool{}
	for _, tool := range out.Tools {
		m[tool.Name] = tool
	}
	return m
}

func propsOf(schema map[string]any) map[string]any {
	p, _ := schema["properties"].(map[string]any)
	return p
}

// The list is shorter than the definitions, but still names everything a caller can use, down
// to the fields of batch items.
func TestListedToolsNameEveryParameter(t *testing.T) {
	srv := NewServer(newTestStore(t), hostedOptions("lister"))
	view := listed(t, srv)
	var check func(tool, path string, full, short map[string]any)
	check = func(tool, path string, full, short map[string]any) {
		for name, v := range full {
			if slices.Contains(unlistedParams[tool], name) {
				if short[name] != nil {
					t.Errorf("%s lists %s%s", tool, path, name)
				}
				continue
			}
			p, _ := short[name].(map[string]any)
			if p == nil || p["type"] == nil {
				t.Errorf("%s does not list %s%s", tool, path, name)
				continue
			}
			if p["type"] == "array" {
				items, _ := p["items"].(map[string]any)
				if items == nil || items["type"] == nil {
					t.Errorf("%s: array %s%s does not say what it holds", tool, path, name)
				}
				if slices.Contains(batchParams, name) {
					check(tool, name+"[].", propsOf(v.(map[string]any)["items"].(map[string]any)), propsOf(items))
				}
			}
		}
	}
	for _, full := range srv.catalog.core {
		check(full.Name, "", propsOf(full.InputSchema), propsOf(view[full.Name].InputSchema))
	}
	if len(view) != len(coreTools) {
		t.Errorf("%d tools listed, want %d", len(view), len(coreTools))
	}
	for _, p := range commonParams {
		if !strings.Contains(serverInstructions, p) {
			t.Errorf("serverInstructions does not explain %s, which no tool describes", p)
		}
	}
}

// Older clients and scripts may still send what is no longer listed.
func TestUnlistedParametersStillWork(t *testing.T) {
	srv := NewServer(newTestStore(t), Options{ActorRole: model.OwnerAgent, ActorName: "old"})
	mustToolJSON(t, srv, "ptm_project_create", map[string]any{"key": "FB", "name": "x"}, nil)
	tk := addTask(t, srv, map[string]any{"title": "one"})
	tel := map[string]any{"provider": "claude", "input_tokens": 5}
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "task": tk.Key, "flag_stale": "x"}, nil)
	mustToolJSON(t, srv, "ptm_update", map[string]any{"project": "FB", "items": []any{map[string]any{"task": tk.Key, "clear_update": true, "telemetry": tel}}}, nil)
	mustToolJSON(t, srv, "ptm_done", map[string]any{"project": "FB", "task": tk.Key, "resolution": "r", "telemetry": tel}, nil)
}

func TestListLeavesOutWhatTheServerCannotDo(t *testing.T) {
	view := listed(t, NewServer(newTestStore(t), Options{ActorRole: model.OwnerAgent, ActorName: "stdio"}))
	if _, ok := view["ptm_feedback"]; ok {
		t.Error("ptm_feedback is listed on a server without feedback")
	}
	if _, ok := view["ptm_dispatch"]; ok {
		t.Error("ptm_dispatch is listed on a server without dispatch")
	}
	b, _ := json.Marshal(view["ptm_team"])
	if strings.Contains(string(b), "token") || strings.Contains(string(b), "ttl") {
		t.Errorf("ptm_team lists token actions without accounts: %s", b)
	}
	if !strings.Contains(string(b), "git_merge") || !strings.Contains(string(b), "never the user's approval") {
		t.Errorf("ptm_team lost more than the token actions: %s", b)
	}
	b, _ = json.Marshal(listed(t, NewServer(newTestStore(t), hostedOptions("hosted")))["ptm_team"])
	for _, want := range []string{"worker_token", "revoke_token", "ttl"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("the hosted ptm_team lacks %s", want)
		}
	}
}

// An omitted hint means its default, and the defaults of destructiveHint and openWorldHint are true.
func TestAnnotationsOmitOnlyDefaults(t *testing.T) {
	for name, tool := range listed(t, NewServer(newTestStore(t), hostedOptions("hints"))) {
		a := tool.Annotations
		if a == nil || a.DestructiveHint == nil || a.OpenWorldHint == nil {
			t.Errorf("%s leaves out a hint whose default is true: %+v", name, a)
			continue
		}
		if (a.ReadOnlyHint != nil && !*a.ReadOnlyHint) || (a.IdempotentHint != nil && !*a.IdempotentHint) {
			t.Errorf("%s spells out a default hint", name)
		}
	}
}

// split takes the task objects its schema shows, and its errors do not suggest anything else.
func TestSplitHintMatchesSchema(t *testing.T) {
	srv := NewServer(newTestStore(t), Options{ActorRole: model.OwnerAgent, ActorName: "splitter"})
	mustToolJSON(t, srv, "ptm_project_create", map[string]any{"key": "FB", "name": "x"}, nil)
	tk := addTask(t, srv, map[string]any{"title": "one"})
	_, res := callTool(t, srv, 1, "ptm_add", map[string]any{"project": "FB", "split": tk.Key})
	if !res.IsError || !strings.Contains(res.Content[0].Text, `title`) || strings.Contains(res.Content[0].Text, `["Step`) {
		t.Errorf("reply = %+v", res.Content)
	}
}
