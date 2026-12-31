package remote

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

	"ptm/internal/model"
	"ptm/internal/store"
)

func mcpCallText(t *testing.T, h http.Handler, tok, name, args string) (string, bool) {
	t.Helper()
	code, body := rpc(t, h, tok, "/mcp", "tools/call", `{"name":"`+name+`","arguments":`+args+`}`)
	if code != http.StatusOK {
		t.Fatalf("%s status %d: %s", name, code, body)
	}
	var env struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("decode %s: %v (%s)", name, err, body)
	}
	var txt strings.Builder
	for _, c := range env.Result.Content {
		txt.WriteString(c.Text)
	}
	return txt.String(), env.Result.IsError
}

func waitForRunState(t *testing.T, h http.Handler, tok string, runID int64, want string) model.DispatchRunSummary {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for time.Now().Before(deadline) {
		out, isErr := mcpCallText(t, h, tok, "ptm_dispatch", fmt.Sprintf(`{"action":"runs","run_id":%d}`, runID))
		if !isErr {
			var rep struct {
				Runs []model.DispatchRunSummary `json:"runs"`
			}
			if json.Unmarshal([]byte(out), &rep) == nil && len(rep.Runs) == 1 && rep.Runs[0].State == want {
				return rep.Runs[0]
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	out, _ := mcpCallText(t, h, tok, "ptm_dispatch", fmt.Sprintf(`{"action":"runs","run_id":%d}`, runID))
	t.Fatalf("run %d did not reach %s within %s; last = %s", runID, want, waitLimit, out)
	return model.DispatchRunSummary{}
}

func TestDispatchMCPEndToEndAndIsolation(t *testing.T) {
	a := newApp(t, filepath.Join(t.TempDir(), "disp.db"))
	h := a.Handler()
	tokB := newUser(t, h, "bob")

	// Admin creates project DP, leaves, and joins as ivory.
	callTool(t, h, "ptm_project", `{"action":"create","key":"DP","name":"Disp","root_path":"/repo"}`)
	callTool(t, h, "ptm_add", `{"project":"DP","title":"Leaf 1","difficulty":"easy","file_refs":["a.go"],"acceptance_criteria":"go test passes","verify_cmds":["go test ./..."]}`)
	callTool(t, h, "ptm_add", `{"project":"DP","title":"Leaf 2","difficulty":"hard","file_refs":["b.go"],"acceptance_criteria":"go test passes","verify_cmds":["go test ./..."]}`)
	callTool(t, h, "ptm_add", `{"project":"DP","title":"Leaf 3","difficulty":"easy","file_refs":["c.go"],"acceptance_criteria":"go test passes","verify_cmds":["go test ./..."]}`)
	callTool(t, h, "ptm_team", `{"project":"DP","action":"join","name":"ivory"}`)

	admin, err := a.accounts.Authenticate(context.Background(), tokA)
	if err != nil {
		t.Fatal(err)
	}
	st := store.ForUser(a.conn, admin.ID)
	zero := 0.0
	if _, err := st.UpdateDispatchSettings(context.Background(), "DP", model.DispatchSettingsPatch{ExploreRate: &zero}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertMachineCapabilities(context.Background(), model.MachineCapabilities{
		Machine: "mac", MaxConcurrency: 4, DispatchEnabled: true,
		Adapters: json.RawMessage(`[{"adapter":"t3","available":true,"supports_launch":true,"cancel_mode":"soft_hook_stop","providers":[{"provider":"claude"},{"provider":"antigravity"}]}]`),
		Repos:    json.RawMessage(`[{"root_path":"/repo","project_key":"DP","default_branch":"main"}]`),
	}); err != nil {
		t.Fatal(err)
	}

	// Connect fake ptm-link stream for mac over a real HTTP test server.
	ts := httptest.NewServer(h)
	defer ts.Close()
	player := &linkPlayer{app: a, tok: tokA, inspect: map[string]string{}}
	lines, stopStream := openStream(t, ts.URL, tokA, "mac")
	defer stopStream()
	go player.serve(lines)
	for deadline := time.Now().Add(waitLimit); time.Now().Before(deadline) && !a.machineLinked(admin.ID, "mac"); time.Sleep(20 * time.Millisecond) {
	}
	if !a.machineLinked(admin.ID, "mac") {
		t.Fatal("ptm-link mac did not connect")
	}

	// tools/list exposes ptm_dispatch to user tokens.
	if code, body := rpc(t, h, tokA, "/mcp", "tools/list", ""); code != http.StatusOK || !strings.Contains(body, `"ptm_dispatch"`) {
		t.Fatalf("user tools/list missing ptm_dispatch: %d %s", code, body)
	}

	// info shows models and limits.
	infoText, isErr := mcpCallText(t, h, tokA, "ptm_dispatch", `{"project":"DP","agent":"ivory","action":"info"}`)
	if isErr {
		t.Fatalf("info error: %s", infoText)
	}
	var info model.DispatchInfo
	if err := json.Unmarshal([]byte(infoText), &info); err != nil {
		t.Fatal(err)
	}
	if !info.Caller.CanSpawn || info.Limits.EffectiveApproveFromExpense != 4 {
		t.Fatalf("info = %+v", info)
	}

	// plan preview works.
	planText, isErr := mcpCallText(t, h, tokA, "ptm_dispatch", `{"project":"DP","agent":"ivory","action":"plan","task":"DP-1","provider":"claude","model":"claude-haiku-5-5","effort":"low"}`)
	if isErr || !strings.Contains(planText, `"claude-haiku-5-5"`) {
		t.Fatalf("plan = %v %s", isErr, planText)
	}

	// run DP-1 asynchronously launches in background and reaches running.
	runText, isErr := mcpCallText(t, h, tokA, "ptm_dispatch", `{"project":"DP","agent":"ivory","action":"run","task":"DP-1","provider":"claude","model":"claude-haiku-5-5","effort":"low"}`)
	if isErr {
		t.Fatalf("run DP-1 failed: %s", runText)
	}
	var started model.DispatchStartResult
	if err := json.Unmarshal([]byte(runText), &started); err != nil || len(started.Runs) != 1 {
		t.Fatalf("started = %v %s", err, runText)
	}
	r1 := waitForRunState(t, h, tokA, started.Runs[0].ID, model.RunRunning)
	if !r1.OwnedByYou && r1.RequestedByAgent != "ivory" {
		t.Fatalf("r1 = %+v", r1)
	}

	// Dispatched worker cannot spawn DP-3 (recursion refusal).
	if txt, isErr := mcpCallText(t, h, tokA, "ptm_dispatch", fmt.Sprintf(`{"project":"DP","agent":%q,"action":"run","task":"DP-3"}`, r1.AgentName)); !isErr || !strings.Contains(txt, model.ErrCodeForbidden) {
		t.Fatalf("recursion should be forbidden: isErr=%v %s", isErr, txt)
	}

	// E4 model parks awaiting_approval.
	run4Text, isErr := mcpCallText(t, h, tokA, "ptm_dispatch", `{"project":"DP","agent":"ivory","action":"run","task":"DP-2","provider":"claude","model":"claude-opus-5-5","effort":"medium"}`)
	if isErr {
		t.Fatalf("run DP-2 failed: %s", run4Text)
	}
	var started4 model.DispatchStartResult
	if err := json.Unmarshal([]byte(run4Text), &started4); err != nil || len(started4.Runs) != 1 || started4.Runs[0].State != model.RunAwaitingApproval {
		t.Fatalf("started4 = %v %s", err, run4Text)
	}

	// Cross-user isolation: bob cannot see or cancel admin's run.
	if txt, isErr := mcpCallText(t, h, tokB, "ptm_dispatch", fmt.Sprintf(`{"action":"runs","run_id":%d}`, r1.ID)); !isErr || !strings.Contains(txt, model.ErrCodeNotFound) {
		t.Fatalf("bob saw admin run: isErr=%v %s", isErr, txt)
	}

	// redirect r1 to sonnet medium, then cancel, then retry.
	redirText, isErr := mcpCallText(t, h, tokA, "ptm_dispatch", fmt.Sprintf(`{"project":"DP","agent":"ivory","action":"redirect","run_id":%d,"provider":"claude","model":"claude-sonnet-5-5","effort":"medium","reason":"upgrade"}`, r1.ID))
	if isErr {
		t.Fatalf("redirect failed: %s", redirText)
	}
	var r2 model.DispatchRun
	if err := json.Unmarshal([]byte(redirText), &r2); err != nil {
		t.Fatal(err)
	}
	waitForRunState(t, h, tokA, r2.ID, model.RunRunning)

	if txt, isErr := mcpCallText(t, h, tokA, "ptm_dispatch", fmt.Sprintf(`{"project":"DP","agent":"ivory","action":"cancel","run_id":%d,"reason":"done"}`, r2.ID)); isErr {
		t.Fatalf("cancel failed: %s", txt)
	}
	retryText, isErr := mcpCallText(t, h, tokA, "ptm_dispatch", fmt.Sprintf(`{"project":"DP","agent":"ivory","action":"retry","run_id":%d}`, r2.ID))
	if isErr {
		t.Fatalf("retry failed: %s", retryText)
	}
	var r3 model.DispatchRun
	if err := json.Unmarshal([]byte(retryText), &r3); err != nil {
		t.Fatal(err)
	}
	waitForRunState(t, h, tokA, r3.ID, model.RunRunning)

	// Worker token cannot see or call ptm_dispatch.
	wtok, err := a.accounts.CreateWorkerToken(context.Background(), admin, store.WorkerTokenInput{TaskKey: "DP-3"})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := rpc(t, h, wtok.Token, "/mcp?worker=DP-3", "tools/list", ""); code != http.StatusOK || strings.Contains(body, "ptm_dispatch") {
		t.Fatalf("worker token saw ptm_dispatch: %d %s", code, body)
	}
	if code, body := rpc(t, h, wtok.Token, "/mcp?worker=DP-3", "tools/call", `{"name":"ptm_dispatch","arguments":{"project":"DP"}}`); code != http.StatusOK || !strings.Contains(body, "unknown tool") {
		t.Fatalf("worker token called ptm_dispatch: %d %s", code, body)
	}
}
