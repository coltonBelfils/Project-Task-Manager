package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/dispatch"
	"ptm/internal/model"
	"ptm/internal/store"
)

// linkPlayer plays ptm-link and its runners on one machine over the real team stream: it reads
// the commands the server pushes and posts their results to /v1/link/command-result.
type linkPlayer struct {
	app *App
	tok string

	mu         sync.Mutex
	kinds      []string
	inspect    map[string]string // thread id -> runner.inspect state (default running)
	verifyFail bool
	hold       string                    // a command kind whose results are kept, not posted
	held       []model.LinkCommandResult // the results kept
}

// waitLimit is how long these tests wait for the orchestrator to act. It is generous because
// a macOS CI runner with -race, or a loaded Pi, can take well over 5s for one step (PTM-497);
// a passing run returns as soon as the condition holds.
const waitLimit = 30 * time.Second

func (p *linkPlayer) seen() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.kinds, ",")
}

// serve answers the commands on lines until the stream ends.
func (p *linkPlayer) serve(lines <-chan model.StreamLine) {
	h := p.app.Handler()
	for l := range lines {
		if l.Type != "command" || l.Command == nil {
			continue
		}
		c := *l.Command
		p.mu.Lock()
		p.kinds = append(p.kinds, c.Kind)
		var result any
		ok := true
		switch c.Kind {
		case model.LinkCmdGitBranch:
			var in model.GitBranchPayload
			_ = json.Unmarshal(c.Payload, &in)
			result = map[string]any{"worktree_path": "/wt/" + in.Branch, "branch": in.Branch, "parent_branch": in.ParentBranch}
		case model.LinkCmdGitStatus:
			result = map[string]any{"untracked": []string{"a.go"}}
		case model.LinkCmdGitCommit:
			result = map[string]any{"commit_sha": "abc"}
		case model.LinkCmdVerifyRun:
			if p.verifyFail {
				result = map[string]any{
					"status": "failed",
					"passed": false,
					"commands": []map[string]any{{
						"cmd":       "go test ./...",
						"status":    "failed",
						"exit_code": 1,
						"excerpt":   "FAIL",
					}},
				}
			} else {
				result = map[string]any{"status": "passed", "passed": true}
			}
		case model.LinkCmdGitMerge, model.LinkCmdGitResume:
			result = map[string]any{"status": "merged", "short_sha": "f00d"}
		case model.LinkCmdRunnerLaunch:
			var in model.RunnerLaunchPayload
			_ = json.Unmarshal(c.Payload, &in)
			id := fmt.Sprintf("th-%d", in.RunID)
			wt := in.WorktreePath
			if in.Adapter == "t3" && wt == "" && in.ParentBranch != "" {
				wt = "/t3wt/" + in.TaskBranch // T3 makes the worktree itself (PTM-413)
			}
			result = model.RunnerHandle{Adapter: in.Adapter, ExternalID: id, SessionKey: "t3:" + id, WorktreePath: wt, Branch: in.TaskBranch}
		case model.LinkCmdRunnerInspect:
			var in model.RunnerInspectPayload
			_ = json.Unmarshal(c.Payload, &in)
			result = map[string]any{"state": orDefault(p.inspect[in.Handle.ExternalID], "running")}
		case model.LinkCmdRunnerCancel:
			result = model.RunnerCancelResult{Cancelled: true}
		case model.LinkCmdRunnerDeliver:
			result = model.RunnerDeliverResult{Delivered: true}
		default:
			ok = false
		}
		raw, _ := json.Marshal(result)
		res := model.LinkCommandResult{CommandID: c.ID, OK: ok, Result: raw, Error: map[bool]string{false: "unsupported"}[ok]}
		held := c.Kind == p.hold
		if held {
			p.held = append(p.held, res)
		}
		p.mu.Unlock()
		if !held {
			p.post(h, res)
		}
	}
}

// post reports one command's result to the server behind h.
func (p *linkPlayer) post(h http.Handler, res model.LinkCommandResult) int {
	body, _ := json.Marshal(res)
	req := httptest.NewRequest("POST", "/v1/link/command-result", strings.NewReader(string(body)))
	for k, v := range auth(p.tok) {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestServerDrivesDispatchRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ptm.db")
	app := newApp(t, path, func(c *Config) {
		c.DispatchTick = 50 * time.Millisecond
		c.DispatchRequestPoll = 20 * time.Millisecond
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = Serve(ctx, ln, app.Handler()) }()
	go app.RunDispatch(ctx)
	base := "http://" + ln.Addr().String()
	h := app.Handler()

	var me model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "DSP", Name: "Dispatch", RootPath: "/repo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertMachineCapabilities(ctx, model.MachineCapabilities{Machine: "mac", MaxConcurrency: 4, DispatchEnabled: true,
		Adapters: json.RawMessage(`[{"adapter":"t3","available":true,"supports_launch":true,"cancel_mode":"soft_hook_stop",
			"providers":[{"provider":"claude"},{"provider":"antigravity"}]}]`),
		Repos: json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"}]`)}); err != nil {
		t.Fatal(err)
	}
	newTask := func(title string) model.Task {
		t.Helper()
		tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: title, Difficulty: model.DifficultyMedium,
			AcceptanceCriteria: "go test ./... passes", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{strings.ToLower(strings.ReplaceAll(title, " ", "_")) + ".go"}})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	run := func(id int64) model.DispatchRun {
		t.Helper()
		r, err := st.GetDispatchRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	latest := func(key string) model.DispatchRun {
		t.Helper()
		rs, err := st.ListDispatchRuns(ctx, store.DispatchRunFilter{ProjectKey: "DSP", TaskKey: key})
		if err != nil || len(rs) == 0 {
			t.Fatalf("runs of %s: %v %v", key, rs, err)
		}
		return rs[0]
	}
	eventually := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(waitLimit); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if cond() {
				return
			}
		}
		t.Fatalf("timed out waiting for %s", what)
	}

	link := &linkPlayer{app: app, tok: tokA, inspect: map[string]string{}}
	connect := func() context.CancelFunc {
		lines, closeStream := openStream(t, base, tokA, "mac")
		go link.serve(lines)
		eventually("ptm-link to connect", func() bool { return app.machineLinked(me.ID, "mac") })
		return closeStream
	}
	closeStream := connect()
	dispatchTask := func(key string) model.DispatchRun {
		t.Helper()
		r, err := app.Dispatch(ctx, me.ID, dispatch.Request{Project: "DSP", Task: key})
		if err != nil {
			t.Fatalf("dispatch %s: %v", key, err)
		}
		return r
	}

	// 1. The worker's ptm_finish is verified, merged and completes the task.
	tk := newTask("Finish through the worker profile")
	r := dispatchTask(tk.Key)
	if r.State != model.RunRunning || r.ThreadID == "" {
		t.Fatalf("launched run: %+v", r)
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_finish","arguments":{"outcome":"done","report":"Implemented it in a.go."}}}`
	rec := do(t, h, "POST", "/mcp?worker="+tk.Key+"&agent="+r.AgentName, strings.NewReader(body), auth(tokA))
	if rec.Code != 200 || strings.Contains(rec.Body.String(), `"isError":true`) {
		t.Fatalf("ptm_finish: %d %s", rec.Code, rec.Body)
	}
	eventually("the run to succeed", func() bool { return run(r.ID).State == model.RunSucceeded })
	d, err := st.GetTask(ctx, "DSP", tk.Key)
	if err != nil || d.Status != model.StatusDone || !strings.Contains(d.Resolution, "Implemented it in a.go.") || !strings.Contains(d.Resolution, "merged f00d into main") {
		t.Fatalf("task after ptm_finish: %s %q %v", d.Status, d.Resolution, err)
	}
	if k := link.seen(); !strings.Contains(k, "verify.run,git.merge") {
		t.Fatalf("commands: %s", k)
	}

	// 2. A turn that ends without ptm_finish counts as done: ptm verifies the worktree.
	tk2 := newTask("Ends its turn quietly")
	r2 := dispatchTask(tk2.Key)
	api(t, h, tokA, "POST", "/v1/team/event", `{"agent":"`+r2.AgentName+`","state":"idle","last_message":"Changed b.go."}`, 200, nil)
	eventually("the quiet run to succeed", func() bool { return run(r2.ID).State == model.RunSucceeded })
	if s := run(r2.ID).Summary; !strings.Contains(s, "without ptm_finish") || !strings.HasSuffix(s, "Its final message:\nChanged b.go.") {
		t.Fatalf("turn-end summary: %q", s) // the final message is the report (PTM-423)
	}

	// 3. A rate-limit hook on the dispatched session fails over to another quota pool.
	tk3 := newTask("Hits a quota")
	r3 := dispatchTask(tk3.Key)
	resume := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	api(t, h, tokA, "POST", "/v1/team/event", `{"agent":"`+r3.AgentName+`","state":"rate_limited","status_note":"429 rate limit","resume_at":"`+resume+`"}`, 200, nil)
	eventually("the failover run", func() bool {
		n := latest(tk3.Key)
		return n.ID != r3.ID && n.State == model.RunRunning
	})
	next := latest(tk3.Key)
	if next.Move != model.MoveFailover || next.FailoverFromRunID == nil || *next.FailoverFromRunID != r3.ID ||
		model.QuotaPool(next.Provider, next.Model) == model.QuotaPool(r3.Provider, r3.Model) || run(r3.ID).State != model.RunFailed {
		t.Fatalf("failover: %+v from %+v", next, run(r3.ID))
	}

	// 4. A reconnecting ptm-link reconciles its runs: a worker lost while it was away is relaunched in place.
	link.mu.Lock()
	link.inspect[next.ThreadID] = "missing"
	link.mu.Unlock()
	closeStream()
	eventually("ptm-link to disconnect", func() bool { return !app.machineLinked(me.ID, "mac") })
	closeStream = connect()
	defer closeStream()
	eventually("the relaunched run", func() bool {
		n := latest(tk3.Key)
		return n.ID != next.ID && n.State == model.RunRunning
	})
	if n := latest(tk3.Key); n.Move != model.MoveResume || n.FailoverFromRunID == nil || *n.FailoverFromRunID != next.ID || n.Model != next.Model {
		t.Fatalf("relaunch after reconnect: %+v", n)
	}

	// 5. The ticker launches a run once the user approves it.
	if _, err := st.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{ApproveFromExpense: ptrInt(3)}); err != nil {
		t.Fatal(err)
	}
	tk5 := newTask("Costly")
	r5 := dispatchTask(tk5.Key)
	if r5.State != model.RunAwaitingApproval || r5.ApprovalTaskKey == "" {
		t.Fatalf("gated run: %+v", r5)
	}
	time.Sleep(150 * time.Millisecond) // a few ticks: nothing launches without the user
	if got := run(r5.ID); got.State != model.RunAwaitingApproval {
		t.Fatalf("launched without approval: %+v", got)
	}
	if _, err := st.CompleteTask(ctx, "DSP", r5.ApprovalTaskKey, "approved", true, false, false, model.OwnerUser, "user"); err != nil {
		t.Fatal(err)
	}
	eventually("the approved run to launch", func() bool { return run(r5.ID).State == model.RunRunning })

	// 6. What the user asks for from the web UI or CLI (dispatch_requests) is carried out here.
	request := func(in model.NewDispatchRequest) model.DispatchRequest {
		t.Helper()
		q, err := st.EnqueueDispatchRequest(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		var got model.DispatchRequest
		eventually(fmt.Sprintf("request %d (%s) to finish", q.ID, q.Action), func() bool {
			got, _ = st.GetDispatchRequest(ctx, q.ID)
			return got.State == model.RequestDone || got.State == model.RequestFailed
		})
		return got
	}
	tk6 := newTask("Asked from the web") // claude is cooling since step 3
	q := request(model.NewDispatchRequest{ProjectKey: "DSP", TaskKey: tk6.Key, Action: model.RequestDispatch,
		Payload: model.DispatchRequestPayload{Provider: "antigravity", Model: "gemini-4-hydrogen", Effort: "low"}})
	if q.State != model.RequestDone || q.ResultRunID == nil {
		t.Fatalf("dispatch request: %+v", q)
	}
	r6 := run(*q.ResultRunID)
	if r6.State != model.RunRunning || r6.Model != "gemini-4-hydrogen" || r6.Band != 2 {
		t.Fatalf("requested run: %+v", r6)
	}
	q = request(model.NewDispatchRequest{RunID: r6.ID, Action: model.RequestRedirect, Payload: model.DispatchRequestPayload{Band: 3}})
	if q.State != model.RequestDone || q.ResultRunID == nil || *q.ResultRunID == r6.ID || run(r6.ID).State != model.RunCancelled {
		t.Fatalf("redirect request: %+v", q)
	}
	r6b := run(*q.ResultRunID)
	if r6b.Band != 3 || r6b.Move != model.MoveResume || r6b.State != model.RunRunning {
		t.Fatalf("redirected run: %+v", r6b)
	}
	q = request(model.NewDispatchRequest{RunID: r6b.ID, Action: model.RequestCancel, Payload: model.DispatchRequestPayload{Reason: "not now"}})
	if q.State != model.RequestDone || run(r6b.ID).State != model.RunCancelled {
		t.Fatalf("cancel request: %+v, run %+v", q, run(r6b.ID))
	}
	if d, _ := st.GetTask(ctx, "DSP", tk6.Key); d.Status != model.StatusTodo {
		t.Fatalf("task after cancel: %s", d.Status)
	}
	// (Band 2: approve_from_expense is 3 since step 5, and band 4 would wait for approval.)
	q = request(model.NewDispatchRequest{RunID: r6b.ID, Action: model.RequestRetry, Payload: model.DispatchRequestPayload{Band: 2}})
	if q.State != model.RequestDone || q.ResultRunID == nil || run(*q.ResultRunID).State != model.RunRunning {
		t.Fatalf("retry request: %+v %+v", q, run(*q.ResultRunID))
	}
	// A request that cannot be carried out fails with the reason.
	q = request(model.NewDispatchRequest{RunID: *q.ResultRunID, Action: model.RequestRedirect,
		Payload: model.DispatchRequestPayload{Provider: "antigravity", Model: "gemini-4-carbon", Band: 2}})
	if q.State != model.RequestFailed || !strings.Contains(q.Error, dispatch.DeferNoMatch) {
		t.Fatalf("impossible redirect: %+v", q)
	}
}

func ptrInt(v int) *int { return &v }

// The PTM-299 drill's handle (PTM-413): T3 ran the thread in the main checkout on the parent
// branch. Binding the session must not record main or the main checkout as the run's own.
func TestBindLaunchedSessionIgnoresAMainCheckoutHandle(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	ctx := context.Background()
	var me model.User
	api(t, app.Handler(), tokA, "GET", "/v1/me", "", 200, &me)
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "DRL", Name: "Drill", RootPath: "/repo"}); err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DRL", Title: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	bind := func(h model.RunnerHandle) model.DispatchRun {
		t.Helper()
		run, err := st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "DRL", TaskKey: tk.Key, Machine: "pi", Adapter: "t3",
			Provider: "claude", Model: "claude-haiku-5-5", Effort: "low", ParentBranch: "main", TaskBranch: "drl-1"})
		if err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(model.RunnerLaunchPayload{Adapter: "t3", RunID: run.ID, RepoPath: "/repo", ParentBranch: "main", TaskBranch: "drl-1"})
		res, _ := json.Marshal(h)
		if err := bindLaunchedSession(ctx, st, model.LinkCommand{Kind: model.LinkCmdRunnerLaunch, Machine: "pi", RunID: run.ID, Payload: payload},
			model.LinkCommandResult{OK: true, Result: res}); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetDispatchRun(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		cancelled := model.RunCancelled // one active worker run per task
		if _, err := st.UpdateDispatchRun(ctx, run.ID, model.DispatchRunPatch{State: &cancelled}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := bind(model.RunnerHandle{Adapter: "t3", ExternalID: "th-bad", WorktreePath: "/repo", Branch: "main"}); got.TaskBranch != "drl-1" ||
		got.WorktreePath != "" || got.ThreadID != "th-bad" {
		t.Fatalf("main-checkout handle recorded: %+v", got)
	}
	if got := bind(model.RunnerHandle{Adapter: "t3", ExternalID: "th-ok", WorktreePath: "/t3wt/drl-1", Branch: "drl-1"}); got.TaskBranch != "drl-1" ||
		got.WorktreePath != "/t3wt/drl-1" {
		t.Fatalf("worktree handle not recorded: %+v", got)
	}
}

// PTM-422: the ticker visits a user whose project is in mode auto even when no run is active,
// and starts its ready leaf on a free model.
func TestServerAutoDispatchesWithNoActiveRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ptm.db")
	app := newApp(t, path, func(c *Config) {
		c.DispatchTick = 50 * time.Millisecond
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = Serve(ctx, ln, app.Handler()) }()
	go app.RunDispatch(ctx)
	var me model.User
	api(t, app.Handler(), tokA, "GET", "/v1/me", "", 200, &me)
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "DSP", Name: "Dispatch", RootPath: "/repo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertMachineCapabilities(ctx, model.MachineCapabilities{Machine: "mac", MaxConcurrency: 4, DispatchEnabled: true,
		Adapters: json.RawMessage(`[{"adapter":"openai_compat","available":true,"supports_launch":true,"cancel_mode":"hard_kill","providers":[{"provider":"gemini"}]}]`),
		Repos:    json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"}]`)}); err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Fix a", Description: "Fix a.", Difficulty: model.DifficultyEasy,
		AcceptanceCriteria: "go test ./... passes", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{"a.go"}})
	if err != nil {
		t.Fatal(err)
	}
	link := &linkPlayer{app: app, tok: tokA, inspect: map[string]string{}}
	lines, closeStream := openStream(t, "http://"+ln.Addr().String(), tokA, "mac")
	defer closeStream()
	go link.serve(lines)
	time.Sleep(200 * time.Millisecond) // manual mode: nothing starts
	if rs, _ := st.ListDispatchRuns(ctx, store.DispatchRunFilter{ProjectKey: "DSP"}); len(rs) != 0 {
		t.Fatalf("manual mode started %+v", rs)
	}
	auto, zero := model.DispatchAuto, 0.0
	if _, err := st.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{Mode: &auto, ExploreRate: &zero}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(waitLimit); ; time.Sleep(20 * time.Millisecond) {
		rs, _ := st.ListDispatchRuns(ctx, store.DispatchRunFilter{ProjectKey: "DSP", TaskKey: tk.Key})
		if len(rs) == 1 && rs[0].State == model.RunRunning && rs[0].Provider == "gemini" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no auto-dispatched run: %+v", rs)
		}
	}
}

// PTM-448: finishedTurn is dropped when a run reaches a terminal state (cancel, redirect,
// succeed) without waiting for AgentIdle, and tickOnce sweeps any entry whose run ended outside
// the orchestrator.
func TestFinishedTurnDroppedWhenRunEnds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ptm.db")
	app := newApp(t, path, func(c *Config) {
		c.DispatchTick = time.Hour
		c.DispatchRequestPoll = 20 * time.Millisecond
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { _ = Serve(ctx, ln, app.Handler()) }()
	go app.RunDispatch(ctx)
	base := "http://" + ln.Addr().String()
	h := app.Handler()

	var me model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "DSP", Name: "Dispatch", RootPath: "/repo"}); err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if _, err := st.UpdateDispatchSettings(ctx, "DSP", model.DispatchSettingsPatch{ExploreRate: &zero}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertMachineCapabilities(ctx, model.MachineCapabilities{Machine: "mac", MaxConcurrency: 4, DispatchEnabled: true,
		Adapters: json.RawMessage(`[{"adapter":"t3","available":true,"supports_launch":true,"cancel_mode":"soft_hook_stop",
			"providers":[{"provider":"claude"},{"provider":"antigravity"}]}]`),
		Repos: json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"}]`)}); err != nil {
		t.Fatal(err)
	}
	eventually := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(waitLimit); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if cond() {
				return
			}
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	link := &linkPlayer{app: app, tok: tokA, inspect: map[string]string{}}
	setVerifyFail := func(v bool) {
		link.mu.Lock()
		link.verifyFail = v
		link.mu.Unlock()
	}
	lines, closeStream := openStream(t, base, tokA, "mac")
	defer closeStream()
	go link.serve(lines)
	eventually("ptm-link to connect", func() bool { return app.machineLinked(me.ID, "mac") })

	newTask := func(title string) model.Task {
		t.Helper()
		tk, err := st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: title, Difficulty: model.DifficultyMedium,
			AcceptanceCriteria: "go test ./... passes", VerifyCmds: []string{"go test ./..."},
			FileRefs: []string{strings.ToLower(strings.ReplaceAll(title, " ", "_")) + ".go"}})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	run := func(id int64) model.DispatchRun {
		t.Helper()
		r, err := st.GetDispatchRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	hasFinishedTurn := func(runID int64) bool {
		d := app.disp()
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.finishedTurn[runID]
	}
	callFinish := func(taskKey, agent string) {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_finish","arguments":{"outcome":"done","report":"done"}}}`
		rec := do(t, h, "POST", "/mcp?worker="+taskKey+"&agent="+agent, strings.NewReader(body), auth(tokA))
		if rec.Code != 200 || strings.Contains(rec.Body.String(), `"isError":true`) {
			t.Fatalf("ptm_finish %s: %d %s", taskKey, rec.Code, rec.Body)
		}
	}
	request := func(in model.NewDispatchRequest) model.DispatchRequest {
		t.Helper()
		q, err := st.EnqueueDispatchRequest(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		var got model.DispatchRequest
		eventually(fmt.Sprintf("request %d (%s) to finish", q.ID, q.Action), func() bool {
			got, _ = st.GetDispatchRequest(ctx, q.ID)
			return got.State == model.RequestDone || got.State == model.RequestFailed
		})
		return got
	}

	// Subcase A: Cancel after ptm_finish with no AgentIdle.
	setVerifyFail(true)
	tk1 := newTask("Cancel after finish")
	r1, err := app.Dispatch(ctx, me.ID, dispatch.Request{Project: "DSP", Task: tk1.Key})
	if err != nil {
		t.Fatalf("dispatch %s: %v", tk1.Key, err)
	}
	callFinish(tk1.Key, r1.AgentName)
	eventually("r1 verify attempt", func() bool {
		g := run(r1.ID)
		return g.VerifyAttempts == 1 && g.State == model.RunRunning
	})
	if !hasFinishedTurn(r1.ID) {
		t.Fatalf("expected finishedTurn[%d] to remain set while run is active", r1.ID)
	}
	app.tickOnce(ctx)
	if !hasFinishedTurn(r1.ID) {
		t.Fatalf("tickOnce dropped finishedTurn[%d] while run is still active", r1.ID)
	}
	q := request(model.NewDispatchRequest{RunID: r1.ID, Action: model.RequestCancel, Payload: model.DispatchRequestPayload{Reason: "stop"}})
	if q.State != model.RequestDone || run(r1.ID).State != model.RunCancelled {
		t.Fatalf("cancel r1: %+v run=%+v", q, run(r1.ID))
	}
	if hasFinishedTurn(r1.ID) {
		t.Fatalf("finishedTurn[%d] still present after cancel without AgentIdle", r1.ID)
	}

	// Subcase B: Redirect after ptm_finish with no AgentIdle.
	tk2 := newTask("Redirect after finish")
	r2, err := app.Dispatch(ctx, me.ID, dispatch.Request{Project: "DSP", Task: tk2.Key,
		Target: dispatch.Target{Provider: "antigravity", Model: "gemini-4-hydrogen", Effort: "low"}})
	if err != nil {
		t.Fatalf("dispatch %s: %v", tk2.Key, err)
	}
	callFinish(tk2.Key, r2.AgentName)
	eventually("r2 verify attempt", func() bool {
		g := run(r2.ID)
		return g.VerifyAttempts == 1 && g.State == model.RunRunning
	})
	if !hasFinishedTurn(r2.ID) {
		t.Fatalf("expected finishedTurn[%d] to be set", r2.ID)
	}
	q = request(model.NewDispatchRequest{RunID: r2.ID, Action: model.RequestRedirect, Payload: model.DispatchRequestPayload{Band: 3}})
	if q.State != model.RequestDone || q.ResultRunID == nil || *q.ResultRunID == r2.ID || run(r2.ID).State != model.RunCancelled {
		t.Fatalf("redirect r2: %+v run=%+v", q, run(r2.ID))
	}
	if hasFinishedTurn(r2.ID) {
		t.Fatalf("finishedTurn[%d] still present after redirect without AgentIdle", r2.ID)
	}
	q = request(model.NewDispatchRequest{RunID: *q.ResultRunID, Action: model.RequestCancel, Payload: model.DispatchRequestPayload{Reason: "cleanup"}})
	if q.State != model.RequestDone {
		t.Fatalf("cleanup redirected run: %+v", q)
	}

	// Subcase C: Run reaches RunSucceeded after ptm_finish with no AgentIdle.
	setVerifyFail(false)
	tk3 := newTask("Succeed after finish")
	r3, err := app.Dispatch(ctx, me.ID, dispatch.Request{Project: "DSP", Task: tk3.Key})
	if err != nil {
		t.Fatalf("dispatch %s: %v", tk3.Key, err)
	}
	callFinish(tk3.Key, r3.AgentName)
	eventually("r3 to succeed", func() bool { return run(r3.ID).State == model.RunSucceeded })
	if hasFinishedTurn(r3.ID) {
		t.Fatalf("finishedTurn[%d] still present after succeeding without AgentIdle", r3.ID)
	}

	// Subcase D: tickOnce sweeps a run ended outside Orchestrator even with zero active runs remaining.
	setVerifyFail(true)
	tk4 := newTask("Ended outside orchestrator")
	r4, err := app.Dispatch(ctx, me.ID, dispatch.Request{Project: "DSP", Task: tk4.Key})
	if err != nil {
		t.Fatalf("dispatch %s: %v", tk4.Key, err)
	}
	callFinish(tk4.Key, r4.AgentName)
	eventually("r4 verify attempt", func() bool {
		g := run(r4.ID)
		return g.VerifyAttempts == 1 && g.State == model.RunRunning
	})
	if !hasFinishedTurn(r4.ID) {
		t.Fatalf("expected finishedTurn[%d] to be set", r4.ID)
	}
	cancelled := model.RunCancelled
	if _, err := st.UpdateDispatchRun(ctx, r4.ID, model.DispatchRunPatch{State: &cancelled}); err != nil {
		t.Fatalf("direct cancel r4: %v", err)
	}
	if !hasFinishedTurn(r4.ID) {
		t.Fatalf("expected finishedTurn[%d] before tickOnce", r4.ID)
	}
	app.tickOnce(ctx)
	if hasFinishedTurn(r4.ID) {
		t.Fatalf("tickOnce did not drop finishedTurn[%d] after run ended outside orchestrator", r4.ID)
	}
}

// The orchestrator must know which run's lock an event holds, or a step that comes back to
// that run would wait for itself (PTM-835).
func TestRunEventMarksTheRunItHolds(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	held := make(chan bool, 1)
	app.runEvent(1, 42, "test", func(ctx context.Context, _ *dispatch.Orchestrator) error {
		held <- dispatch.HoldsRun(ctx, 42) && !dispatch.HoldsRun(ctx, 43)
		return nil
	})
	select {
	case ok := <-held:
		if !ok {
			t.Fatal("the event's context does not name its run")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the event never ran")
	}
}
