package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/db/dbtest"
	"ptm/internal/model"
	"ptm/internal/store"
)

func newDispatchAPI(t *testing.T) (*httptest.Server, *Server, *store.Store) {
	t.Helper()
	conn := dbtest.Open(t, filepath.Join(t.TempDir(), "api.db"))
	st := store.NewLocal(conn)
	srv := NewServer(st, nil)
	srv.noAuth = true
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	ctx := context.Background()
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "DSP", Name: "Dispatch", RootPath: "/repo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertMachineCapabilities(ctx, model.MachineCapabilities{Machine: "mac", MaxConcurrency: 4, DispatchEnabled: true,
		Adapters: json.RawMessage(`[{"adapter":"t3","available":true,"supports_launch":true,"providers":[{"provider":"claude"},{"provider":"antigravity"}]}]`),
		Repos:    json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"}]`)}); err != nil {
		t.Fatal(err)
	}
	return ts, srv, st
}

func dispatchCall(t *testing.T, ts *httptest.Server, actor, method, path string, body any, want int) map[string]any {
	t.Helper()
	var rd *strings.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = strings.NewReader(string(raw))
	} else {
		rd = strings.NewReader("")
	}
	req, _ := http.NewRequest(method, ts.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if actor != "" {
		req.Header.Set("X-PTM-Actor", actor)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != want {
		t.Fatalf("%s %s as %q: %d %v, want %d", method, path, actor, resp.StatusCode, out, want)
	}
	return out
}

func TestDispatchAPIPlanRunsAndControls(t *testing.T) {
	ts, srv, st := newDispatchAPI(t)
	ctx := context.Background()
	tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Leaf", Difficulty: model.DifficultyMedium,
		AcceptanceCriteria: "tests pass", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{"a.go"}})
	if err != nil {
		t.Fatal(err)
	}

	// The plan preview routes from the database without starting anything.
	out := dispatchCall(t, ts, "", "GET", "/api/v1/projects/DSP/dispatch/plan?task="+tk.Key, nil, 200)
	data := out["data"].(map[string]any)
	plan := data["plan"].(map[string]any)
	if plan["band"].(float64) != 4 || plan["deferred"] == true || len(plan["candidates"].([]any)) == 0 || data["task"].(map[string]any)["effective_state"] != "ready" {
		t.Fatalf("plan = %v", data)
	}
	out = dispatchCall(t, ts, "", "GET", "/api/v1/projects/DSP/dispatch/plan?task="+tk.Key+"&provider=claude&model=claude-haiku-5-5&effort=high", nil, 200)
	if plan := out["data"].(map[string]any)["plan"].(map[string]any); plan["band"].(float64) != 2 {
		t.Fatalf("pinned plan = %v", plan)
	}

	// Starting a run records a request for the MCP server and tells open pages.
	ch := srv.Broadcaster().Subscribe(store.LocalUserID)
	defer srv.Broadcaster().Unsubscribe(ch)
	out = dispatchCall(t, ts, "", "POST", "/api/v1/projects/DSP/dispatch/runs", map[string]any{"tasks": []string{tk.Key, "DSP-99"}, "band": 3}, 202)
	data = out["data"].(map[string]any)
	reqs := data["requests"].([]any)
	if len(reqs) != 1 || reqs[0].(map[string]any)["state"] != "pending" || reqs[0].(map[string]any)["payload"].(map[string]any)["band"].(float64) != 3 ||
		len(data["errors"].([]any)) != 1 {
		t.Fatalf("dispatch = %v", data)
	}
	select {
	case raw := <-ch:
		var ev ChangeEvent
		_ = json.Unmarshal(raw, &ev)
		if ev.Action != "dispatch_request" || ev.Key != "DSP" {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no SSE change for the dispatch request")
	}
	if got := dispatchCall(t, ts, "", "GET", "/api/v1/projects/DSP/dispatch/requests?open=1", nil, 200)["data"].([]any); len(got) != 1 {
		t.Fatalf("open requests = %v", got)
	}

	// The MCP server would make the run; make one here and control it.
	run, err := st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: tk.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low", Machine: "mac"})
	if err != nil {
		t.Fatal(err)
	}
	reqID := int64(reqs[0].(map[string]any)["id"].(float64))
	if _, err := st.CompleteDispatchRequest(ctx, reqID, &run.ID, ""); err != nil {
		t.Fatal(err)
	}
	runs := dispatchCall(t, ts, "", "GET", "/api/v1/projects/DSP/dispatch/runs?active=1", nil, 200)["data"].([]any)
	if len(runs) != 1 || runs[0].(map[string]any)["model"] != "claude-haiku-5-5" {
		t.Fatalf("runs = %v", runs)
	}
	dispatchCall(t, ts, "", "GET", fmt.Sprintf("/api/v1/dispatch/runs/%d", run.ID), nil, 200)
	q := dispatchCall(t, ts, "", "POST", fmt.Sprintf("/api/v1/dispatch/runs/%d/redirect", run.ID), map[string]any{"band": 5, "reason": "too hard"}, 202)["data"].(map[string]any)
	if q["action"] != "redirect" || q["task_key"] != tk.Key {
		t.Fatalf("redirect request = %v", q)
	}
	dispatchCall(t, ts, "", "POST", fmt.Sprintf("/api/v1/dispatch/runs/%d/cancel", run.ID), map[string]any{}, 409) // one open request per task
	dispatchCall(t, ts, "", "POST", fmt.Sprintf("/api/v1/dispatch/runs/%d/retry", run.ID), map[string]any{}, 409)

	// Models: the ladder and provider cooldowns.
	models := dispatchCall(t, ts, "", "GET", "/api/v1/dispatch/models?project=DSP", nil, 200)["data"].(map[string]any)
	if len(models["profiles"].([]any)) == 0 || models["health"] == nil {
		t.Fatalf("models = %v", models)
	}
	saved := dispatchCall(t, ts, "", "PUT", "/api/v1/dispatch/models", map[string]any{"band": 3, "provider": "claude", "model_slug": "claude-test", "locality": "cloud", "enabled": true}, 200)["data"].(map[string]any)
	dispatchCall(t, ts, "", "DELETE", fmt.Sprintf("/api/v1/dispatch/models/%d", int64(saved["id"].(float64))), nil, 200)
	if ms := dispatchCall(t, ts, "", "GET", "/api/v1/dispatch/machines", nil, 200)["data"].([]any); len(ms) != 1 {
		t.Fatalf("machines = %v", ms)
	}
	// The settings toggle for non-private models (PTM-351).
	ds := dispatchCall(t, ts, "", "PATCH", "/api/v1/projects/DSP/dispatch/settings", map[string]any{"allow_training_free_tiers": false, "mode": "supervised"}, 200)["data"].(map[string]any)
	if ds["allow_training_free_tiers"] != false || ds["mode"] != "supervised" {
		t.Fatalf("settings = %v", ds)
	}
}

// Every dispatch write carries the user's authority: an agent may not start, steer or
// reconfigure dispatch through the API (spec §5.9).
func TestDispatchAPIRefusesAgents(t *testing.T) {
	ts, _, st := newDispatchAPI(t)
	ctx := context.Background()
	tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Leaf"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: tk.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/v1/projects/DSP/dispatch/runs", map[string]any{"task": tk.Key}},
		{"PATCH", "/api/v1/projects/DSP/dispatch/settings", map[string]any{"mode": "auto"}},
		{"POST", fmt.Sprintf("/api/v1/dispatch/runs/%d/cancel", run.ID), map[string]any{}},
		{"POST", fmt.Sprintf("/api/v1/dispatch/runs/%d/redirect", run.ID), map[string]any{"band": 9}},
		{"POST", fmt.Sprintf("/api/v1/dispatch/runs/%d/retry", run.ID), map[string]any{}},
		{"PUT", "/api/v1/dispatch/models", map[string]any{"band": 1, "provider": "claude", "model_slug": "claude-opus-5-5", "expense_tier": 0}},
		{"DELETE", "/api/v1/dispatch/models/1", nil},
	} {
		dispatchCall(t, ts, "agent", c.method, c.path, c.body, http.StatusForbidden)
	}
	if reqs, _ := st.ListDispatchRequests(ctx, store.DispatchRequestFilter{}); len(reqs) != 0 {
		t.Fatalf("an agent made requests: %+v", reqs)
	}
	if ds, _ := st.GetDispatchSettings(ctx, "DSP"); ds.Mode != model.DispatchManual {
		t.Fatalf("an agent changed the mode to %s", ds.Mode)
	}
	// Reads stay open to agents.
	dispatchCall(t, ts, "agent", "GET", "/api/v1/projects/DSP/dispatch/runs", nil, 200)
	dispatchCall(t, ts, "agent", "GET", "/api/v1/dispatch/models", nil, 200)
}

// PTM-452: no REST caller completes, deletes, releases or changes the status of a task (or, for a
// cascading delete or cancel, a parent of one) while a dispatch run works it. The user stops
// the run through the dispatch controls; once it has ended, the same calls work.
func TestTaskWritesRefusedUnderActiveRun(t *testing.T) {
	ts, _, st := newDispatchAPI(t)
	ctx := context.Background()
	parent, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Parent"})
	if err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Leaf", ParentRef: parent.Key})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: tk.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low", Machine: "mac"})
	if err != nil {
		t.Fatal(err)
	}
	refused := []struct{ method, path string }{
		{"POST", "/api/v1/tasks/" + tk.Key + "/done"},
		{"POST", "/api/v1/tasks/" + tk.Key + "/resolve"},
		{"POST", "/api/v1/tasks/" + tk.Key + "/block"},
		{"POST", "/api/v1/tasks/" + tk.Key + "/unblock"},
		{"POST", "/api/v1/tasks/" + tk.Key + "/cancel"},
		{"POST", "/api/v1/tasks/" + tk.Key + "/reopen"},
		{"DELETE", "/api/v1/tasks/" + tk.Key + "?force=1"},
		{"POST", "/api/v1/tasks/" + parent.Key + "/cancel"},
		{"DELETE", "/api/v1/tasks/" + parent.Key + "?cascade=1"},
		{"POST", "/api/v1/projects/DSP/team/release-task"},
	}
	body := map[string]any{"resolution": "done by hand", "reason": "r", "task": tk.Key}
	for _, c := range refused {
		for _, actor := range []string{"", "agent"} {
			if actor == "agent" && strings.Contains(c.path, "/team/") {
				continue // agents are refused the team page outright
			}
			out := dispatchCall(t, ts, actor, c.method, c.path, body, 409)
			if !strings.Contains(fmt.Sprint(out), "dispatch run") {
				t.Fatalf("%s %s: %v", c.method, c.path, out)
			}
		}
	}
	got, err := st.GetTask(ctx, "DSP", tk.Key)
	if err != nil || got.Task.Status != model.StatusTodo {
		t.Fatalf("task after refused calls: %+v %v", got.Task, err)
	}

	// Cancelling the run through the dispatch API is still accepted; once the run has ended the
	// task is free again.
	dispatchCall(t, ts, "", "POST", fmt.Sprintf("/api/v1/dispatch/runs/%d/cancel", run.ID), map[string]any{"reason": "stop"}, 202)
	cancelled := model.RunCancelled
	if _, err := st.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: &cancelled}); err != nil {
		t.Fatal(err)
	}
	dispatchCall(t, ts, "", "POST", "/api/v1/tasks/"+tk.Key+"/done", body, 200)
	dispatchCall(t, ts, "", "DELETE", "/api/v1/tasks/"+parent.Key+"?cascade=1", nil, 200)
}

// PTM-499: removing a run's agent from the team page would free its task under the live run.
func TestTeamRemoveRefusedForARunsAgent(t *testing.T) {
	ts, _, st := newDispatchAPI(t)
	ctx := context.Background()
	tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Leaf"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.JoinTeam(ctx, model.JoinRequest{Project: "DSP", Name: "d-run"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartTask(store.WithAgent(ctx, "d-run"), "DSP", tk.Key, true, model.OwnerAgent, "d-run"); err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: tk.Key, AgentName: "d-run", Provider: "claude", Model: "claude-haiku-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	remove := func(want int) map[string]any {
		return dispatchCall(t, ts, "", "POST", "/api/v1/projects/DSP/team/remove", map[string]any{"agent": "d-run"}, want)
	}
	if out := fmt.Sprint(remove(409)); !strings.Contains(out, fmt.Sprintf("dispatch run %d", run.ID)) {
		t.Fatalf("refusal does not name the run: %s", out)
	}
	if d, err := st.GetTask(ctx, "DSP", tk.Key); err != nil || d.Status != model.StatusInProgress || d.ClaimedBy != "d-run" {
		t.Fatalf("task after the refusal: %+v %v", d.Task, err)
	}
	ended := model.RunFailed
	if _, err := st.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: &ended}); err != nil {
		t.Fatal(err)
	}
	remove(200)
}

// A missing approve is an error, not a rejection in the user's name (PTM-928).
func TestExpenseTierDecisionNeedsAnAnswer(t *testing.T) {
	conn := dbtest.Open(t, filepath.Join(t.TempDir(), "tiers.db"))
	st := store.NewLocal(conn)
	srv := NewServer(st, nil)
	srv.noAuth = true
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	propose := func(slug string) string {
		t.Helper()
		tier := 5
		p, err := st.SaveModelProfile(context.Background(), model.ModelProfile{Band: 9, Provider: "claude", ModelSlug: slug, Locality: "cloud", Enabled: true, ExpenseTier: &tier})
		if err != nil {
			t.Fatal(err)
		}
		res, err := conn.Exec(`INSERT INTO expense_tier_changes(owner_id, profile_id, provider, model_slug, effort, from_tier, to_tier, status, evidence_json, created_at)
			VALUES (1, ?, 'claude', ?, '', 5, 4, 'pending', '{}', '2026-01-01T00:00:00Z')`, p.ID, slug)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return fmt.Sprintf("/api/v1/expense-tier-changes/%d/decision", id)
	}
	a, b := propose("m-a"), propose("m-b")
	for _, body := range []map[string]any{{}, {"approve": nil}} {
		dispatchCall(t, ts, "", "POST", a, body, http.StatusBadRequest)
	}
	if got, err := st.ListExpenseTierChanges(context.Background(), model.TierChangePending, 0); err != nil || len(got) != 2 {
		t.Fatalf("pending after an empty decision: %+v %v", got, err)
	}
	for path, want := range map[string]struct {
		approve bool
		status  string
	}{a: {true, string(model.TierChangeApproved)}, b: {false, string(model.TierChangeRejected)}} {
		got := dispatchCall(t, ts, "", "POST", path, map[string]any{"approve": want.approve}, 200)["data"].(map[string]any)
		if got["status"] != want.status {
			t.Fatalf("approve=%v: %v", want.approve, got)
		}
	}
}

// PTM-851: when no task could be dispatched, the caller gets the reason's own status and code.
func TestDispatchRunsKeepTheErrorWhenAllFail(t *testing.T) {
	ts, _, _ := newDispatchAPI(t)
	for _, tasks := range [][]string{{"DSP-98"}, {"DSP-98", "DSP-99"}} {
		out := dispatchCall(t, ts, "", "POST", "/api/v1/projects/DSP/dispatch/runs", map[string]any{"tasks": tasks}, http.StatusNotFound)
		if code := out["error"].(map[string]any)["code"]; code != string(model.ErrCodeNotFound) {
			t.Errorf("%v: code = %v", tasks, code)
		}
	}
}

// PTM-851: the plan names every blocker: inherited ones, and cancelled prerequisites, which
// still block.
func TestDispatchPlanNamesAllBlockers(t *testing.T) {
	ts, _, st := newDispatchAPI(t)
	ctx := t.Context()
	mk := func(title, parent string, deps ...string) string {
		tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: title, ParentRef: parent, DependsOn: deps})
		if err != nil {
			t.Fatal(err)
		}
		return tk.Key
	}
	inherited, cancelled, finished := mk("inherited", ""), mk("cancelled", ""), mk("finished", "")
	leaf := mk("leaf", mk("parent", "", inherited), cancelled, finished)
	if _, _, err := st.CancelTask(ctx, "", cancelled, "", false, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompleteTask(ctx, "", finished, "x", false, false, false, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	out := dispatchCall(t, ts, "", "GET", "/api/v1/projects/DSP/dispatch/plan?task="+leaf, nil, 200)
	got := fmt.Sprint(out["data"].(map[string]any)["task"].(map[string]any)["blocked_by"])
	if want := fmt.Sprint([]string{cancelled, inherited}); got != want {
		t.Fatalf("blocked_by = %s, want %s", got, want)
	}
}

func TestDispatchModelsRefusesABadBand(t *testing.T) {
	ts, _, _ := newDispatchAPI(t)
	for _, band := range []string{"x", "-1", "0", "10"} {
		dispatchCall(t, ts, "", "GET", "/api/v1/dispatch/models?band="+band, nil, http.StatusBadRequest)
	}
	out := dispatchCall(t, ts, "", "GET", "/api/v1/dispatch/models?band=2", nil, 200)
	for _, p := range out["data"].(map[string]any)["profiles"].([]any) {
		if p.(map[string]any)["band"].(float64) != 2 {
			t.Fatalf("profile = %v", p)
		}
	}
}

// PTM-851: open pages hear about price, band and expense tier changes.
func TestModelSettingChangesArePublished(t *testing.T) {
	conn := dbtest.Open(t, filepath.Join(t.TempDir(), "changes.db"))
	st := store.NewLocal(conn)
	srv := NewServer(st, nil)
	srv.noAuth = true
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	p, err := st.SaveModelProfile(t.Context(), model.ModelProfile{Band: 5, Provider: "claude", ModelSlug: "m-a", Locality: "cloud", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := conn.Exec(`INSERT INTO expense_tier_changes(owner_id, profile_id, provider, model_slug, effort, from_tier, to_tier, status, evidence_json, created_at)
		VALUES (1, ?, 'claude', 'm-a', '', 5, 4, 'pending', '{}', '2026-01-01T00:00:00Z')`, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	ch := srv.Broadcaster().Subscribe(store.LocalUserID)
	defer srv.Broadcaster().Unsubscribe(ch)
	for _, c := range []struct {
		method, path string
		body         any
		action       string
	}{
		{"PUT", "/api/v1/model-prices", map[string]any{"model": "m", "input": 1}, "model_price"},
		{"DELETE", "/api/v1/model-prices?model=m", nil, "model_price"},
		{"POST", fmt.Sprintf("/api/v1/expense-tier-changes/%d/decision", id), map[string]any{"approve": false}, "expense_tier"},
		{"POST", "/api/v1/expense-tier-changes/recalibrate", nil, "expense_tier"},
		{"POST", "/api/v1/band-changes/recalibrate", nil, "model_band"},
	} {
		dispatchCall(t, ts, "", c.method, c.path, c.body, 200)
		select {
		case raw := <-ch:
			var ev ChangeEvent
			_ = json.Unmarshal(raw, &ev)
			if ev.Action != c.action {
				t.Errorf("%s %s: event = %+v", c.method, c.path, ev)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%s %s: no event", c.method, c.path)
		}
	}
}

// PTM-897: reopening through the API returns the tasks built on the old outcome.
func TestReopenReturnsDependents(t *testing.T) {
	ts, _, st := newDispatchAPI(t)
	ctx := t.Context()
	a, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "b", DependsOn: []string{a.Key}})
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range []bool{false, true} {
		if _, err := st.CompleteTask(ctx, "", a.Key, "x", false, false, false, model.OwnerUser, ""); err != nil {
			t.Fatal(err)
		}
		data := dispatchCall(t, ts, "", "POST", "/api/v1/tasks/"+a.Key+"/reopen", map[string]any{"flag_dependents": flag}, 200)["data"].(map[string]any)
		deps, _ := data["dependents"].([]any)
		if data["key"] != a.Key || len(deps) != 1 || deps[0].(map[string]any)["key"] != b.Key {
			t.Fatalf("data = %v", data)
		}
		if got, err := st.GetTask(ctx, "", b.Key); err != nil || got.NeedsUpdate != flag {
			t.Fatalf("flag_dependents %v: needs_update = %v, %v", flag, got.NeedsUpdate, err)
		}
	}
}

func TestDispatchAPIInfoReadOnlyPlanAndAgentSettings(t *testing.T) {
	ts, _, st := newDispatchAPI(t)
	ctx := t.Context()
	t1, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Owner", Difficulty: model.DifficultyMedium,
		AcceptanceCriteria: "tests pass", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{"a.go"}})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Review", Difficulty: model.DifficultyMedium,
		AcceptanceCriteria: "findings reported", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{"a.go"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DSP", TaskKey: t1.Key, Provider: "claude", Model: "claude-haiku-5-5", Effort: "low", Machine: "mac"}); err != nil {
		t.Fatal(err)
	}

	// GET .../dispatch/info is available to both user and agent actors.
	for _, actor := range []string{"", "agent"} {
		data := dispatchCall(t, ts, actor, "GET", "/api/v1/projects/DSP/dispatch/info", nil, 200)["data"].(map[string]any)
		for _, k := range []string{"caller", "limits", "machines", "models", "active_runs"} {
			if _, ok := data[k]; !ok {
				t.Fatalf("actor %q: dispatch/info missing %q: %v", actor, k, data)
			}
		}
	}
	filtered := dispatchCall(t, ts, "agent", "GET", "/api/v1/projects/DSP/dispatch/info?band=2&runnable_only=1&max_expense_tier=3", nil, 200)["data"].(map[string]any)
	for _, raw := range filtered["models"].([]any) {
		m := raw.(map[string]any)
		if m["band"].(float64) != 2 {
			t.Fatalf("filtered model band = %v", m)
		}
		if tier, ok := m["expense_tier"].(float64); !ok || tier > 3 {
			t.Fatalf("filtered model expense_tier = %v", m)
		}
		if m["status"] == model.ModelStatusUnavailable {
			t.Fatalf("filtered runnable_only returned unavailable model: %v", m)
		}
	}
	for _, bad := range []string{"band=0", "band=10", "band=abc", "max_expense_tier=-1", "max_expense_tier=6", "max_expense_tier=abc"} {
		dispatchCall(t, ts, "", "GET", "/api/v1/projects/DSP/dispatch/info?"+bad, nil, http.StatusBadRequest)
	}

	// Plan preview: normal plan defers on FILE_OVERLAP, read_only=1 bypasses overlap and sets read_only: true.
	normalPlan := dispatchCall(t, ts, "", "GET", "/api/v1/projects/DSP/dispatch/plan?task="+t2.Key, nil, 200)["data"].(map[string]any)["plan"].(map[string]any)
	if normalPlan["deferred"] != true || normalPlan["defer_code"] != "FILE_OVERLAP" {
		t.Fatalf("expected FILE_OVERLAP deferral, got %v", normalPlan)
	}
	roData := dispatchCall(t, ts, "", "GET", "/api/v1/projects/DSP/dispatch/plan?task="+t2.Key+"&read_only=1", nil, 200)["data"].(map[string]any)
	roPlan := roData["plan"].(map[string]any)
	if roData["read_only"] != true || roPlan["deferred"] == true {
		t.Fatalf("expected non-deferred read_only plan, got %v", roData)
	}
	dispatchCall(t, ts, "", "GET", "/api/v1/projects/DSP/dispatch/plan?task="+t2.Key+"&script=1&read_only=1", nil, http.StatusBadRequest)

	// agent_* settings: user-only and validated.
	patch := map[string]any{
		"agent_approve_from_expense":  3,
		"agent_max_active_runs":       2,
		"agent_max_spawns_per_hour":   8,
		"agent_max_pending_approvals": 2,
	}
	dispatchCall(t, ts, "agent", "PATCH", "/api/v1/projects/DSP/dispatch/settings", patch, http.StatusForbidden)
	dispatchCall(t, ts, "", "PATCH", "/api/v1/projects/DSP/dispatch/settings", map[string]any{"agent_approve_from_expense": 7}, http.StatusBadRequest)
	ds := dispatchCall(t, ts, "", "PATCH", "/api/v1/projects/DSP/dispatch/settings", patch, 200)["data"].(map[string]any)
	if ds["agent_approve_from_expense"].(float64) != 3 ||
		ds["agent_max_active_runs"].(float64) != 2 ||
		ds["agent_max_spawns_per_hour"].(float64) != 8 ||
		ds["agent_max_pending_approvals"].(float64) != 2 {
		t.Fatalf("settings = %v", ds)
	}
}
