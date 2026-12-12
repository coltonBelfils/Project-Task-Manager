package dispatch_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

// Auto-dispatch (PTM-422): with mode auto, Tick starts ready, worker-ready leaves on free models.

// autoMachine gives "mac" keys for free providers next to its T3 subscriptions.
func (e *env) autoMachine() {
	e.t.Helper()
	if _, err := e.st.UpsertMachineCapabilities(e.ctx, model.MachineCapabilities{Machine: "mac", MaxConcurrency: 10, DispatchEnabled: true,
		Adapters: json.RawMessage(`[{"adapter":"t3","available":true,"supports_launch":true,"cancel_mode":"soft_hook_stop",
			"providers":[{"provider":"claude"},{"provider":"antigravity"}]},{"adapter":"openai_compat","available":true,"supports_launch":true,"cancel_mode":"hard_kill",
			"providers":[{"provider":"gemini"},{"provider":"groq"},{"provider":"nvidia"}]}]`),
		Repos: json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"}]`)}); err != nil {
		e.t.Fatal(err)
	}
}

func newAutoEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.autoMachine()
	e.settings(model.DispatchSettingsPatch{Mode: ptr(model.DispatchAuto), ExploreRate: ptr(0.0)})
	return e
}

// leaf is a worker-ready easy task that edits file.
func (e *env) leaf(title, file string, edit ...func(*store.CreateTaskInput)) model.Task {
	e.t.Helper()
	in := store.CreateTaskInput{ProjectKey: "DSP", Title: title, Difficulty: model.DifficultyEasy, Description: "Do " + title + ".",
		AcceptanceCriteria: "go test ./... passes for the thing", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{file}}
	for _, f := range edit {
		f(&in)
	}
	tk, err := e.st.CreateTask(e.ctx, in)
	if err != nil {
		e.t.Fatal(err)
	}
	return tk
}

func (e *env) launches(want int) {
	e.t.Helper()
	e.link.mu.Lock()
	defer e.link.mu.Unlock()
	if len(e.link.launched) != want {
		e.t.Fatalf("launched %d runs, want %d: %+v", len(e.link.launched), want, e.link.launched)
	}
}

func TestTickAutoDispatchesAReadyLeafToAFreeModel(t *testing.T) {
	e := newAutoEnv(t)
	tk := e.leaf("fix a", "a.go")
	e.tick()
	runs := e.runs(tk.Key)
	if len(runs) != 1 || runs[0].State != model.RunRunning || runs[0].Provider != "gemini" || runs[0].Adapter != "openai_compat" || runs[0].ApprovalTaskKey != "" {
		t.Fatalf("runs: %+v", runs)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusInProgress {
		t.Fatalf("task is %s", got.Status)
	}
	e.tick()
	e.launches(1)
}

func TestTickStartsNothingUnlessModeIsAuto(t *testing.T) {
	for _, mode := range []string{model.DispatchManual, model.DispatchSupervised} {
		e := newAutoEnv(t)
		e.settings(model.DispatchSettingsPatch{Mode: ptr(mode)})
		e.leaf("fix a", "a.go")
		e.tick()
		e.launches(0)
	}
	e := newAutoEnv(t)
	e.settings(model.DispatchSettingsPatch{DispatchPaused: ptr(true)})
	e.leaf("fix a", "a.go")
	e.tick()
	e.launches(0)
}

func TestAutoDispatchSkipsTasksThatAreNotReadyForASmallModel(t *testing.T) {
	e := newAutoEnv(t)
	// A free model in every band, so only the readiness check keeps these tasks back.
	free := model.ExpenseFree
	for band := 4; band <= 6; band++ {
		if _, err := e.st.SaveModelProfile(e.ctx, model.ModelProfile{Band: band, Provider: "groq", ModelSlug: fmt.Sprintf("big-free-%d", band), ExpenseTier: &free, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	e.leaf("no description", "a.go", func(in *store.CreateTaskInput) { in.Description = "" })
	e.leaf("a directory", "internal/store/")
	e.leaf("too hard", "c.go", func(in *store.CreateTaskInput) { in.Difficulty = model.DifficultyHard })
	e.leaf("unrated", "d.go", func(in *store.CreateTaskInput) { in.Difficulty = "" })
	blocker := e.leaf("for the user", "e.go", func(in *store.CreateTaskInput) { in.OwnerRole = model.OwnerUser })
	blocked := e.leaf("blocked", "f.go")
	if _, _, err := e.st.AddDependency(e.ctx, "DSP", blocked.Key, blocker.Key, model.OwnerAgent, "t"); err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.launches(0)
}

func TestAutoDispatchUsesOnlyFreeModels(t *testing.T) {
	e := newEnv(t) // the machine offers only paid subscription models
	e.settings(model.DispatchSettingsPatch{Mode: ptr(model.DispatchAuto), ExploreRate: ptr(0.0)})
	tk := e.leaf("fix a", "a.go")
	e.tick()
	e.launches(0)
	if len(e.runs(tk.Key)) != 0 || e.taskState(tk.Key).Status != model.StatusTodo {
		t.Fatal("a task with no free candidate must be left alone")
	}
}

func TestAutoDispatchNeverAsksForApproval(t *testing.T) {
	e := newAutoEnv(t)
	policy := json.RawMessage(`{"dispatch_leaf":"R3"}`)
	e.settings(model.DispatchSettingsPatch{AutonomyPolicy: &policy})
	tk := e.leaf("fix a", "a.go")
	e.tick()
	e.launches(0)
	if len(e.runs(tk.Key)) != 0 || len(e.userTasks()) != 0 {
		t.Fatalf("runs %+v, user tasks %+v", e.runs(tk.Key), e.userTasks())
	}
}

func TestAutoDispatchDefersFileOverlapWithARunningRun(t *testing.T) {
	e := newAutoEnv(t)
	first := e.leaf("fix a", "a.go")
	second := e.leaf("fix a again", "a.go")
	other := e.leaf("fix b", "b.go")
	e.tick()
	e.launches(2)
	if len(e.runs(other.Key)) != 1 || len(e.runs(first.Key))+len(e.runs(second.Key)) != 1 {
		t.Fatalf("overlapping tasks: %d and %d runs, other %d", len(e.runs(first.Key)), len(e.runs(second.Key)), len(e.runs(other.Key)))
	}
}

func TestAutoDispatchStopsAtTheParallelCap(t *testing.T) {
	e := newAutoEnv(t)
	e.settings(model.DispatchSettingsPatch{SoftParallelRuns: ptr(1), MaxParallelRuns: ptr(2)})
	e.leaf("fix a", "a.go")
	e.leaf("fix b", "b.go")
	e.leaf("fix c", "c.go")
	e.tick()
	e.tick()
	e.launches(2)
	if len(e.userTasks()) != 0 {
		t.Fatalf("the cap must not raise a decision: %+v", e.userTasks())
	}
}

func TestAutoDispatchStartsTasksWithVerifyCmdsFirst(t *testing.T) {
	e := newAutoEnv(t)
	e.settings(model.DispatchSettingsPatch{SoftParallelRuns: ptr(1), MaxParallelRuns: ptr(1)})
	e.leaf("unverified", "a.go", func(in *store.CreateTaskInput) { in.VerifyCmds, in.Priority = nil, ptr(model.Priority(0)) })
	verified := e.leaf("verified", "b.go")
	e.tick()
	e.launches(1)
	if len(e.runs(verified.Key)) != 1 {
		t.Fatal("the task with verify_cmds should go first")
	}
}

func TestAutoDispatchLeavesATaskThatAlreadyHadARun(t *testing.T) {
	e := newAutoEnv(t)
	tk := e.leaf("fix a", "a.go")
	e.tick()
	if _, err := e.o.Cancel(e.ctx, e.runs(tk.Key)[0].ID, "not now"); err != nil {
		t.Fatal(err)
	}
	if e.taskState(tk.Key).Status != model.StatusTodo {
		t.Fatal("cancel should return the task to todo")
	}
	e.tick()
	e.launches(1)
}

func TestAutoDispatchPausesAfterALaunchFailure(t *testing.T) {
	e := newAutoEnv(t)
	e.link.launchErr["gemini-3.5-flash-lite"] = "the checkout is broken"
	e.leaf("fix a", "a.go")
	e.leaf("fix b", "b.go")
	e.tick()
	e.tick()
	e.launches(1)
	e.link.launchErr = map[string]string{}
	e.now = e.now.Add(11 * time.Minute)
	e.tick()
	e.launches(2)
}

func TestAutoDispatchWaitsForAnOfflineMachine(t *testing.T) {
	e := newAutoEnv(t)
	e.o.Online = func(string) (bool, time.Time) { return false, e.now }
	tk := e.leaf("fix a", "a.go")
	e.tick()
	e.launches(0)
	if len(e.runs(tk.Key)) != 0 || len(e.userTasks()) != 0 {
		t.Fatal("an offline machine must not fail the task")
	}
}
