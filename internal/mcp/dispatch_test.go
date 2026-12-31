package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"ptm/internal/model"
)

type fakeDispatchBackend struct {
	lastInfoProject string
	lastInfoCaller  string
	lastInfoFilter  model.DispatchInfoFilter
	lastStartCaller string
	lastStartTasks  []string
	lastStartRO     bool
	lastStartParent string
	lastCancelRun   int64
	lastRetryRun    int64
	lastRedirectRun int64
	runs            []model.DispatchRun
}

func (f *fakeDispatchBackend) Info(_ context.Context, project, caller string, filter model.DispatchInfoFilter) (model.DispatchInfo, error) {
	f.lastInfoProject, f.lastInfoCaller, f.lastInfoFilter = project, caller, filter
	return model.DispatchInfo{Project: project, Caller: model.DispatchCallerInfo{Agent: caller, CanSpawn: true}}, nil
}

func (f *fakeDispatchBackend) Preview(_ context.Context, _, _, task string, tg model.DispatchTarget, readOnly bool) (model.DispatchPlanView, error) {
	return model.DispatchPlanView{TaskKey: task, Band: tg.Band, ReadOnly: readOnly}, nil
}

func (f *fakeDispatchBackend) Start(_ context.Context, caller, _ string, tasks []string, _ model.DispatchTarget, parentBranch string, readOnly bool) (model.DispatchStartResult, error) {
	f.lastStartCaller, f.lastStartTasks, f.lastStartParent, f.lastStartRO = caller, tasks, parentBranch, readOnly
	return model.DispatchStartResult{Runs: []model.DispatchRun{{ID: 1, TaskKey: tasks[0], State: model.RunQueued, RequestedByAgent: caller}}}, nil
}

func (f *fakeDispatchBackend) Runs(_ context.Context, _, _ string, runID int64, _ bool, _ int) ([]model.DispatchRun, error) {
	if runID > 0 {
		for _, r := range f.runs {
			if r.ID == runID {
				return []model.DispatchRun{r}, nil
			}
		}
		return nil, nil
	}
	return f.runs, nil
}

func (f *fakeDispatchBackend) Cancel(_ context.Context, _ string, runID int64, _ string) (model.DispatchRun, error) {
	f.lastCancelRun = runID
	return model.DispatchRun{ID: runID, State: model.RunCancelled}, nil
}

func (f *fakeDispatchBackend) Retry(_ context.Context, _ string, runID int64, _ model.DispatchTarget) (model.DispatchRun, error) {
	f.lastRetryRun = runID
	return model.DispatchRun{ID: runID + 1, State: model.RunQueued}, nil
}

func (f *fakeDispatchBackend) Redirect(_ context.Context, _ string, runID int64, _ model.DispatchTarget, _ string) (model.DispatchRun, error) {
	f.lastRedirectRun = runID
	return model.DispatchRun{ID: runID + 1, State: model.RunQueued}, nil
}

func TestDispatchToolValidationAndWorkerExclusion(t *testing.T) {
	st := newTestStore(t)
	noDisp := NewServer(st, Options{ActorRole: model.OwnerAgent, ActorName: "local"})
	mustToolJSON(t, noDisp, "ptm_project_create", map[string]any{"key": "DP", "name": "Disp"}, nil)
	expectToolAppError(t, noDisp, "ptm_dispatch", map[string]any{"project": "DP"}, model.ErrCodeValidation)

	fake := &fakeDispatchBackend{runs: []model.DispatchRun{{ID: 7, TaskKey: "DP-1", State: model.RunRunning, RequestedByAgent: "ivory"}}}
	srv := NewServer(st, Options{ActorRole: model.OwnerAgent, ActorName: "host", Dispatch: fake})
	tk := addTaskIn(t, srv, "DP", map[string]any{"title": "Check DP"})
	mustToolJSON(t, srv, "ptm_team", map[string]any{"project": "DP", "action": "join", "name": "ivory"}, nil)

	// Worker mode never lists ptm_dispatch.
	worker := workerFor(t, srv, tk.Key, "w-dp-1")
	wview := listed(t, worker)
	if _, ok := wview["ptm_dispatch"]; ok {
		t.Fatal("ptm_dispatch must not be listed in worker mode")
	}

	// Default action is info.
	var info model.DispatchInfo
	mustToolJSON(t, srv, "ptm_dispatch", map[string]any{"project": "DP", "agent": "ivory", "runnable_only": true, "band": 3}, &info)
	if fake.lastInfoProject != "DP" || fake.lastInfoCaller != "ivory" || !fake.lastInfoFilter.RunnableOnly || fake.lastInfoFilter.Band != 3 {
		t.Fatalf("info args = %+v", fake)
	}

	// Validation: missing agent on writes, unknown action, provider without model, missing run_id.
	expectToolAppError(t, srv, "ptm_dispatch", map[string]any{"project": "DP", "action": "run", "task": tk.Key}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_dispatch", map[string]any{"project": "DP", "action": "bogus"}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_dispatch", map[string]any{"project": "DP", "action": "plan", "task": tk.Key, "provider": "claude"}, model.ErrCodeValidation)
	expectToolAppError(t, srv, "ptm_dispatch", map[string]any{"project": "DP", "action": "cancel", "agent": "ivory"}, model.ErrCodeValidation)

	// plan includes task readiness summary.
	var planReply struct {
		Plan model.DispatchPlanView `json:"plan"`
		Task map[string]any         `json:"task"`
	}
	mustToolJSON(t, srv, "ptm_dispatch", map[string]any{"project": "DP", "action": "plan", "task": tk.Key, "band": 4, "read_only": true}, &planReply)
	if planReply.Plan.TaskKey != tk.Key || !planReply.Plan.ReadOnly || planReply.Task["key"] != tk.Key {
		t.Fatalf("plan reply = %+v", planReply)
	}

	// run passes agent, tasks, parent_branch, read_only.
	mustToolJSON(t, srv, "ptm_dispatch", map[string]any{
		"project": "DP", "action": "run", "agent": "ivory", "tasks": []string{tk.Key},
		"parent_branch": "feat-x", "read_only": true,
	}, nil)
	if fake.lastStartCaller != "ivory" || strings.Join(fake.lastStartTasks, ",") != tk.Key || fake.lastStartParent != "feat-x" || !fake.lastStartRO {
		t.Fatalf("start args = %+v", fake)
	}

	// runs marks owned_by_you.
	_, res := callTool(t, srv, 1, "ptm_dispatch", map[string]any{"project": "DP", "action": "runs", "agent": "ivory"})
	if res.IsError {
		t.Fatalf("runs failed: %+v", res)
	}
	var runsReply struct {
		Runs []model.DispatchRunSummary `json:"runs"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &runsReply); err != nil {
		t.Fatal(err)
	}
	if len(runsReply.Runs) != 1 || !runsReply.Runs[0].OwnedByYou {
		t.Fatalf("runs reply = %+v", runsReply)
	}

	// cancel / retry / redirect dispatch to backend.
	mustToolJSON(t, srv, "ptm_dispatch", map[string]any{"project": "DP", "action": "cancel", "agent": "ivory", "run_id": 7, "reason": "stop"}, nil)
	mustToolJSON(t, srv, "ptm_dispatch", map[string]any{"project": "DP", "action": "retry", "agent": "ivory", "run_id": 7}, nil)
	mustToolJSON(t, srv, "ptm_dispatch", map[string]any{"project": "DP", "action": "redirect", "agent": "ivory", "run_id": 7, "band": 5}, nil)
	if fake.lastCancelRun != 7 || fake.lastRetryRun != 7 || fake.lastRedirectRun != 7 {
		t.Fatalf("control runs = cancel:%d retry:%d redirect:%d", fake.lastCancelRun, fake.lastRetryRun, fake.lastRedirectRun)
	}
}

func addTaskIn(t *testing.T, srv *Server, project string, args map[string]any) writeReply {
	t.Helper()
	args["project"] = project
	var r writeReply
	mustToolJSON(t, srv, "ptm_add", args, &r)
	return r
}
