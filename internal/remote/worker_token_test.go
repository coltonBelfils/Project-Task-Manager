package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/model"
	"ptm/internal/store"
)

// workerTokenApp is an App whose admin owns project WT with leaf tasks WT-1 and WT-2, and a
// worker token for WT-1.
func workerTokenApp(t *testing.T) (*App, http.Handler, string) {
	t.Helper()
	a := newApp(t, filepath.Join(t.TempDir(), "wt.db"))
	h := a.Handler()
	callTool(t, h, "ptm_project", `{"action":"create","key":"WT","name":"Worker tokens"}`)
	callTool(t, h, "ptm_add", `{"project":"WT","title":"Leaf one"}`)
	callTool(t, h, "ptm_add", `{"project":"WT","title":"Leaf two"}`)
	admin, err := a.accounts.Authenticate(context.Background(), tokA)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := a.accounts.CreateWorkerToken(context.Background(), admin, store.WorkerTokenInput{TaskKey: "WT-1"})
	if err != nil {
		t.Fatal(err)
	}
	return a, h, tok.Token
}

// rpc posts one JSON-RPC request to target as tok.
func rpc(t *testing.T, h http.Handler, tok, target, method, params string) (int, string) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `"`
	if params != "" {
		body += `,"params":` + params
	}
	rec := do(t, h, http.MethodPost, target, strings.NewReader(body+"}"), auth(tok))
	return rec.Code, rec.Body.String()
}

func wantDenied(t *testing.T, what string, code int, body string) {
	t.Helper()
	if code != http.StatusForbidden || !strings.Contains(body, model.ErrCodeAccessDenied) {
		t.Fatalf("%s: status %d, body %s; want 403 %s", what, code, body, model.ErrCodeAccessDenied)
	}
}

func TestWorkerTokenBoundary(t *testing.T) {
	_, h, wtok := workerTokenApp(t)

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/v1/me"},
		{http.MethodGet, "/v1/users/me/tokens"},
		{http.MethodGet, "/v1/projects/WT/export"},
		{http.MethodPost, "/v1/team/join"},
		{http.MethodGet, "/v1/feedback"},
	} {
		rec := do(t, h, route.method, route.path, strings.NewReader(`{}`), auth(wtok))
		wantDenied(t, route.method+" "+route.path, rec.Code, rec.Body.String())
	}
	code, body := rpc(t, h, wtok, "/mcp", "tools/list", "")
	wantDenied(t, "/mcp without worker", code, body)
	code, body = rpc(t, h, wtok, "/mcp?worker=WT-2", "tools/list", "")
	wantDenied(t, "another task's worker profile", code, body)
	code, body = rpc(t, h, wtok, "/mcp?worker=WT-1&agent=cedar", "tools/list", "")
	wantDenied(t, "another agent name", code, body)

	code, body = rpc(t, h, wtok, "/mcp?worker=wt-1", "tools/list", "")
	if code != http.StatusOK {
		t.Fatalf("tools/list: %d %s", code, body)
	}
	var list struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Result.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "ptm_task,ptm_finish" {
		t.Fatalf("worker tools = %v", names)
	}

	call := func(target, name, args string) string {
		t.Helper()
		code, body := rpc(t, h, wtok, target, "tools/call", `{"name":"`+name+`","arguments":`+args+`}`)
		if code != http.StatusOK || strings.Contains(body, `"isError":true`) {
			t.Fatalf("%s: %d %s", name, code, body)
		}
		return body
	}
	call("/mcp?worker=WT-1&agent=worker-wt-1", "ptm_task", `{}`)
	show := callTool(t, h, "ptm_show", `{"project":"WT","task":"WT-1"}`)
	if !strings.Contains(show, `"claimed_by":"worker-wt-1"`) {
		t.Fatalf("WT-1 not claimed by the token's agent: %s", show)
	}
	call("/mcp?worker=WT-1", "ptm_finish", `{"outcome":"done","report":"did it"}`)
	if show := callTool(t, h, "ptm_show", `{"project":"WT","task":"WT-1"}`); !strings.Contains(show, `"status":"done"`) {
		t.Fatalf("WT-1 not done: %s", show)
	}
	// The task is closed, so the token is dead.
	if code, body := rpc(t, h, wtok, "/mcp?worker=WT-1", "tools/list", ""); code != http.StatusUnauthorized {
		t.Fatalf("token after its task closed: %d %s", code, body)
	}

	// The user's own token still opens the full server.
	if code, body := rpc(t, h, tokA, "/mcp", "tools/list", ""); code != http.StatusOK || !strings.Contains(body, `"ptm_next"`) {
		t.Fatalf("user token on /mcp: %d %s", code, body)
	}
}

func TestWorkerTokenMinting(t *testing.T) {
	_, h, wtok := workerTokenApp(t)

	var tok model.NewAPIToken
	api(t, h, tokA, http.MethodPost, "/v1/users/me/tokens", `{"worker_task":"wt-2","agent":"fern","ttl":"2h"}`, http.StatusCreated, &tok)
	if !strings.HasPrefix(tok.Token, store.WorkerTokenPrefix) || tok.WorkerTask != "WT-2" || tok.WorkerAgent != "fern" {
		t.Fatalf("minted %+v", tok)
	}
	api(t, h, tokA, http.MethodPost, "/v1/users/me/tokens", `{"worker_task":"WT-2","ttl":"8d"}`, http.StatusBadRequest, nil)
	// A worker token can never mint one, nor list tokens.
	rec := do(t, h, http.MethodPost, "/v1/users/me/tokens", strings.NewReader(`{"worker_task":"WT-1"}`), auth(wtok))
	wantDenied(t, "mint with a worker token", rec.Code, rec.Body.String())

	// Over MCP, as the user: the reply carries the token once and the worker URL.
	out := callTool(t, h, "ptm_team", `{"project":"WT","action":"worker_token","task":"2"}`)
	var r struct {
		Token  string `json:"token"`
		Agent  string `json:"agent"`
		MCPURL string `json:"mcp_url"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.HasPrefix(r.Token, store.WorkerTokenPrefix) || r.Agent != "worker-wt-2" || !strings.HasSuffix(r.MCPURL, "/mcp?worker=WT-2&agent=worker-wt-2") {
		t.Fatalf("worker_token reply: %s", out)
	}
	// The minted token works on its own worker URL.
	path := r.MCPURL[strings.Index(r.MCPURL, "/mcp"):]
	if code, body := rpc(t, h, r.Token, path, "tools/list", ""); code != http.StatusOK || !strings.Contains(body, `"ptm_task"`) {
		t.Fatalf("minted token on %s: %d %s", path, code, body)
	}
	var list []model.APIToken
	api(t, h, tokA, http.MethodGet, "/v1/users/me/tokens", "", http.StatusOK, &list)
	workers := 0
	for _, k := range list {
		if k.WorkerTask != "" {
			workers++
		}
	}
	if workers != 3 {
		t.Fatalf("worker tokens listed = %d: %+v", workers, list)
	}
}

// The orchestrator's run-bound worker token (PTM-494) acts as the run's agent on its task's
// worker profile and stops working when the run ends.
func TestRunWorkerTokenEndsWithItsRun(t *testing.T) {
	a, h, _ := workerTokenApp(t)
	ctx := context.Background()
	admin, err := a.accounts.Authenticate(ctx, tokA)
	if err != nil {
		t.Fatal(err)
	}
	st := store.ForUser(a.conn, admin.ID)
	running, failed := model.RunRunning, model.RunFailed
	run, err := st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "WT", TaskKey: "WT-2", Machine: "mac",
		ExecutionMode: model.ExecScript, Adapter: "script", ParentBranch: "main", TaskBranch: "wt-2", AgentName: "d-wt-2-1"})
	if err != nil {
		t.Fatal(err)
	}
	if run, err = st.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: &running}); err != nil {
		t.Fatal(err)
	}
	w, err := a.mintRunWorkerToken(ctx, admin.ID, run)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(w.Token, store.WorkerTokenPrefix) || w.Path != "/mcp?worker=WT-2&agent=d-wt-2-1" || w.URL != "" {
		t.Fatalf("minted %+v", w)
	}
	if code, body := rpc(t, h, w.Token, w.Path, "tools/list", ""); code != http.StatusOK || !strings.Contains(body, `"ptm_task"`) {
		t.Fatalf("run token while the run is active: %d %s", code, body)
	}
	if _, err := st.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: &failed}); err != nil {
		t.Fatal(err)
	}
	if code, body := rpc(t, h, w.Token, w.Path, "tools/list", ""); code != http.StatusUnauthorized {
		t.Fatalf("run token after the run ended: %d %s", code, body)
	}
}

// Over the full /mcp a user lists their tokens, worker tokens included, and revokes one by
// prefix or ID (PTM-496). A worker token never reaches these actions: the worker profile has
// no ptm_team at all.
func TestMCPListAndRevokeTokens(t *testing.T) {
	_, h, wtok := workerTokenApp(t)

	var list struct {
		Tokens []model.APIToken `json:"tokens"`
		Count  int              `json:"count"`
	}
	out := callTool(t, h, "ptm_team", `{"action":"tokens"}`)
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var worker model.APIToken
	for _, k := range list.Tokens {
		if k.WorkerTask == "WT-1" {
			worker = k
		}
	}
	if list.Count != len(list.Tokens) || worker.ID == 0 || worker.WorkerAgent != "worker-wt-1" || !worker.Active ||
		strings.Contains(out, wtok) {
		t.Fatalf("tokens reply: %s", out)
	}

	var rev struct {
		OK    bool           `json:"ok"`
		Token model.APIToken `json:"token"`
	}
	out = callTool(t, h, "ptm_team", `{"action":"revoke_token","token":"`+worker.Prefix+`"}`)
	if err := json.Unmarshal([]byte(out), &rev); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !rev.OK || rev.Token.ID != worker.ID || rev.Token.Active || rev.Token.RevokedAt == "" {
		t.Fatalf("revoke reply: %s", out)
	}
	if code, body := rpc(t, h, wtok, "/mcp?worker=WT-1", "tools/list", ""); code != http.StatusUnauthorized {
		t.Fatalf("revoked worker token: %d %s", code, body)
	}
	// By ID too (already revoked: a no-op that returns it); unknown and missing refs fail.
	callTool(t, h, "ptm_team", fmt.Sprintf(`{"action":"revoke_token","token":"%d"}`, worker.ID))
	if out, isErr := mcpCall(t, h, tokA, "ptm_team", `{"action":"revoke_token","token":"ptm_nope"}`); !isErr || !strings.Contains(out, model.ErrCodeNotFound) {
		t.Fatalf("unknown token: %s", out)
	}
	if out, isErr := mcpCall(t, h, tokA, "ptm_team", `{"action":"revoke_token"}`); !isErr || !strings.Contains(out, "token is required") {
		t.Fatalf("no token: %s", out)
	}

	// A live worker token cannot call ptm_team on its worker profile, nor reach /mcp.
	_, h2, wtok2 := workerTokenApp(t)
	code, body := rpc(t, h2, wtok2, "/mcp?worker=WT-1", "tools/call", `{"name":"ptm_team","arguments":{"action":"tokens"}}`)
	if code != http.StatusOK || !strings.Contains(body, `unknown tool \"ptm_team\"`) {
		t.Fatalf("worker token called ptm_team: %d %s", code, body)
	}
	code, body = rpc(t, h2, wtok2, "/mcp", "tools/call", `{"name":"ptm_team","arguments":{"action":"tokens"}}`)
	wantDenied(t, "worker token on /mcp", code, body)
}
