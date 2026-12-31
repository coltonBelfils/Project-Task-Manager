package dispatch_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/db/dbtest"
	"ptm/internal/dispatch"
	"ptm/internal/link/runner"
	"ptm/internal/model"
	"ptm/internal/orchstore"
	"ptm/internal/store"
)

// fakeLink plays ptm-link and its runners: it answers each command kind from scripted queues
// and records what it was asked to do.
type fakeLink struct {
	mu        sync.Mutex
	cmds      []model.LinkCommand
	verify    []string // queued verify.run outcomes: pass, fail, scope
	merge     []string // queued git.merge / git.resume statuses
	launchErr map[string]string
	// updating is how many runner.launch commands ptm-link refuses while it updates itself.
	updating int
	inspect  map[string]string // thread id -> runner state
	// inspectOut is a stopped worker's output (excerpt) and, for "failed", exit status 2.
	inspectOut map[string]string
	// inspectErr is a stopped API worker's error, as the OpenAI-compatible runner reports it
	// (no exit status).
	inspectErr map[string]string
	// inspectUsage is the usage an API worker reports so far, as the openai_compat runner does.
	inspectUsage map[string]*model.UsageDelta
	// inspectResume is a rate-limited thread's reset time; inspectSeq are states reported
	// before inspect's, one per runner.inspect.
	inspectResume map[string]string
	inspectSeq    []string
	// interrupted marks a missing thread as one ptm-link saved before restarting (PTM-490);
	// deliverErr makes runner.deliver to a thread fail with that error.
	interrupted map[string]bool
	deliverErr  map[string]string
	delivered   []string
	launched    []model.RunnerLaunchPayload
	cancelled   []string
	cancelWhy   []string // runner.cancel reasons, in step with cancelled
	tornDown    []string
	offline     map[string]bool
	// aborted marks branches whose paused merge was aborted; abortErr fails every abort.
	aborted  []string
	abortErr string
	// statusClean makes git.status report no changes; teardownErrCode/teardownErr fail teardown.
	statusClean     bool
	teardownErrCode string
	teardownErr     string
	// api, when set, runs openai_compat launches, inspects, deliveries and cancels on a real
	// runner (against a mock API) in apiDir, as ptm-link would.
	api    runner.Runner
	apiDir string
	// hook, when set, sees each command before the fake takes its lock, so a test can hold one
	// command back while others go on.
	hook func(model.LinkCommand)
}

func (f *fakeLink) Run(_ context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
	if f.hook != nil {
		f.hook(cmd)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)
	if f.offline[machine] {
		return model.LinkCommandResult{}, model.NewAppError(model.ErrCodeConflict, "ptm-link is not connected on "+machine, "")
	}
	ok := func(v any) (model.LinkCommandResult, error) {
		raw, _ := json.Marshal(v)
		return model.LinkCommandResult{CommandID: cmd.ID, OK: true, Status: model.CommandSucceeded, Result: raw}, nil
	}
	pop := func(q *[]string, def string) string {
		if len(*q) == 0 {
			return def
		}
		v := (*q)[0]
		*q = (*q)[1:]
		return v
	}
	switch cmd.Kind {
	case model.LinkCmdGitBranch:
		var p model.GitBranchPayload
		_ = json.Unmarshal(cmd.Payload, &p)
		return ok(map[string]any{"worktree_path": "/wt/" + p.Branch, "branch": p.Branch, "parent_branch": p.ParentBranch})
	case model.LinkCmdGitEnsureBranches:
		return ok(map[string]any{"ancestors": []any{}})
	case model.LinkCmdGitStatus:
		if f.statusClean {
			return ok(map[string]any{})
		}
		return ok(map[string]any{"untracked": []string{"a.go"}})
	case model.LinkCmdGitCommit:
		return ok(map[string]any{"commit_sha": "abc"})
	case model.LinkCmdVerifyRun:
		switch pop(&f.verify, "pass") {
		case "fail":
			return ok(map[string]any{"status": "failed", "passed": false, "commands": []map[string]any{
				{"cmd": "go test ./...", "status": "failed", "exit_code": 1, "excerpt": "--- FAIL: TestThing"}}})
		case "scope":
			return ok(map[string]any{"status": "failed", "passed": false, "scope": map[string]any{
				"policy": "strict", "status": "failed", "out_of_scope": []string{"secret/other.go"}}})
		}
		return ok(map[string]any{"status": "passed", "passed": true})
	case model.LinkCmdGitMerge, model.LinkCmdGitResume:
		var rp model.GitResumePayload
		if _ = json.Unmarshal(cmd.Payload, &rp); rp.Abort {
			f.aborted = append(f.aborted, rp.Branch)
			if f.abortErr != "" {
				return model.LinkCommandResult{CommandID: cmd.ID, Status: model.CommandFailed, ErrorCode: "COMMAND_FAILED", Error: f.abortErr}, nil
			}
			return ok(map[string]any{"status": model.MergeStatusAborted})
		}
		st := pop(&f.merge, "merged")
		if st == "in_progress" { // git.merge on a worktree whose merge is paused on conflicts
			return model.LinkCommandResult{CommandID: cmd.ID, Status: model.CommandFailed, ErrorCode: "MERGE_IN_PROGRESS",
				Error: "a merge is already in progress in this worktree"}, nil
		}
		out := map[string]any{"status": st, "short_sha": "f00d", "pushed": true}
		if st == "conflict" {
			out["conflict"] = map[string]any{"summary": "1 file conflicts", "files": []map[string]any{{"path": "a.go"}}}
		}
		if st == "scope" || st == "verify_failed" { // ptm-link names files out of scope under policy warn too
			out["status"], out["verify"] = model.MergeStatusVerifyFailed, map[string]any{"status": "failed", "failed_cmd": "go test ./...",
				"excerpt": "--- FAIL: TestMerged", "out_of_scope": []string{"secret/other.go"}}
		}
		if st == "pr_opened" {
			out["pr_number"], out["pr_repo"], out["pr_url"] = 9, "acme/w", "https://github.com/acme/w/pull/9"
		}
		return ok(out)
	case model.LinkCmdRunnerLaunch:
		var p model.RunnerLaunchPayload
		_ = json.Unmarshal(cmd.Payload, &p)
		if f.updating > 0 {
			f.updating--
			return model.LinkCommandResult{CommandID: cmd.ID, Status: model.CommandFailed, ErrorCode: model.ErrCodeLinkUpdating, Error: "ptm-link is updating"}, nil
		}
		f.launched = append(f.launched, p)
		if f.api != nil && p.Adapter == model.AdapterOpenAICompat {
			h, err := f.api.Launch(context.Background(), runner.LaunchSpec{RunID: p.RunID, WorktreePath: f.apiDir, TaskBranch: p.TaskBranch,
				Provider: p.Provider, Model: p.Model, Effort: p.Effort, Options: p.Options, Prompt: p.Prompt, TimeoutSec: p.TimeoutSec})
			if err != nil {
				return model.LinkCommandResult{CommandID: cmd.ID, Status: model.CommandFailed, Error: err.Error()}, nil
			}
			h.WorktreePath = p.WorktreePath
			return ok(model.RunnerHandle(h))
		}
		if msg := f.launchErr[p.Model]; msg != "" {
			return model.LinkCommandResult{CommandID: cmd.ID, Status: model.CommandFailed, Error: msg}, nil
		}
		id := fmt.Sprintf("th-%d", p.RunID)
		wt := p.WorktreePath
		if p.Adapter == "t3" && wt == "" && p.ParentBranch != "" {
			// T3 makes the worktree itself, from the start point, on the task branch.
			wt = "/t3wt/" + p.TaskBranch
		}
		return ok(model.RunnerHandle{Adapter: p.Adapter, ExternalID: id, SessionKey: "t3:" + id, ThreadURL: "https://t3/" + id,
			WorktreePath: wt, Branch: p.TaskBranch})
	case model.LinkCmdGitTeardown:
		var p model.GitTeardownPayload
		_ = json.Unmarshal(cmd.Payload, &p)
		f.tornDown = append(f.tornDown, p.Branch+"@"+p.WorktreePath)
		if f.teardownErrCode != "" || f.teardownErr != "" {
			return model.LinkCommandResult{CommandID: cmd.ID, Status: model.CommandFailed, ErrorCode: f.teardownErrCode, Error: f.teardownErr}, nil
		}
		return ok(map[string]any{"worktree_removed": true, "branch_deleted": true})
	case model.LinkCmdRunnerDeliver:
		var p model.RunnerDeliverPayload
		_ = json.Unmarshal(cmd.Payload, &p)
		f.delivered = append(f.delivered, p.Handle.ExternalID+": "+p.Text)
		if msg := f.deliverErr[p.Handle.ExternalID]; msg != "" {
			return model.LinkCommandResult{CommandID: cmd.ID, Status: model.CommandFailed, ErrorCode: "COMMAND_FAILED", Error: msg}, nil
		}
		if f.api != nil && p.Handle.Adapter == model.AdapterOpenAICompat {
			if err := f.api.Deliver(context.Background(), runner.Handle(p.Handle), p.Text); err != nil {
				return model.LinkCommandResult{CommandID: cmd.ID, Status: model.CommandFailed, ErrorCode: "COMMAND_FAILED", Error: err.Error()}, nil
			}
		}
		return ok(model.RunnerDeliverResult{Delivered: true})
	case model.LinkCmdRunnerInspect:
		var p model.RunnerInspectPayload
		_ = json.Unmarshal(cmd.Payload, &p)
		if f.api != nil && p.Handle.Adapter == model.AdapterOpenAICompat {
			st, err := f.api.Inspect(context.Background(), runner.Handle(p.Handle))
			if err != nil {
				return model.LinkCommandResult{CommandID: cmd.ID, Status: model.CommandFailed, Error: err.Error()}, nil
			}
			return ok(st)
		}
		st := pop(&f.inspectSeq, f.inspect[p.Handle.ExternalID])
		if st == "" {
			st = "running"
		}
		out := map[string]any{"state": st, "excerpt": f.inspectOut[p.Handle.ExternalID]}
		if at := f.inspectResume[p.Handle.ExternalID]; at != "" {
			out["resume_at"] = at
		}
		if u := f.inspectUsage[p.Handle.ExternalID]; u != nil {
			out["usage"] = u
		}
		if st == "missing" && f.interrupted[p.Handle.ExternalID] {
			out["interrupted"] = true
		}
		if msg := f.inspectErr[p.Handle.ExternalID]; msg != "" {
			out["error"] = msg
		} else if st == "failed" {
			out["exit_code"] = 2
		}
		return ok(out)
	case model.LinkCmdRunnerCancel:
		var p model.RunnerCancelPayload
		_ = json.Unmarshal(cmd.Payload, &p)
		f.cancelled = append(f.cancelled, p.Handle.ExternalID)
		f.cancelWhy = append(f.cancelWhy, p.Reason)
		if f.api != nil && p.Handle.Adapter == model.AdapterOpenAICompat {
			_ = f.api.Cancel(context.Background(), runner.Handle(p.Handle), p.Reason)
		}
		return ok(model.RunnerCancelResult{Cancelled: true})
	}
	return model.LinkCommandResult{CommandID: cmd.ID, Error: "unsupported " + cmd.Kind, ErrorCode: "UNSUPPORTED_COMMAND"}, nil
}

// continues reports whether next went on with prev's work the way a T3 successor does: on its
// own branch <task>-r<id>, in a new worktree T3 started from prev's branch on the same machine.
func (e *env) continues(next, prev model.DispatchRun) bool {
	e.link.mu.Lock()
	defer e.link.mu.Unlock()
	var p *model.RunnerLaunchPayload
	for i := range e.link.launched {
		if e.link.launched[i].RunID == next.ID {
			p = &e.link.launched[i]
		}
	}
	branch := fmt.Sprintf("%s-r%d", strings.ToLower(next.TaskKey), next.ID)
	return p != nil && next.Machine == prev.Machine && next.TaskBranch == branch && p.TaskBranch == branch &&
		p.StartPoint == prev.TaskBranch && p.WorktreePath == "" && next.WorktreePath == "/t3wt/"+branch &&
		next.ParentBranch == prev.ParentBranch
}

func (f *fakeLink) kinds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.cmds {
		out = append(out, c.Kind)
	}
	return out
}

type env struct {
	t    *testing.T
	ctx  context.Context
	st   *store.Store
	link *fakeLink
	o    *dispatch.Orchestrator
	now  time.Time
}

func newEnv(t *testing.T, machines ...string) *env {
	t.Helper()
	st := store.NewLocal(dbtest.Open(t, filepath.Join(t.TempDir(), "test.db")))
	ctx := context.Background()
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "DSP", Name: "Dispatch", RootPath: "/repo"}); err != nil {
		t.Fatal(err)
	}
	if len(machines) == 0 {
		machines = []string{"mac"}
	}
	for _, m := range machines {
		if _, err := st.UpsertMachineCapabilities(ctx, model.MachineCapabilities{Machine: m, MaxConcurrency: 4, DispatchEnabled: true,
			Adapters: json.RawMessage(`[{"adapter":"t3","available":true,"supports_launch":true,"cancel_mode":"soft_hook_stop",
				"providers":[{"provider":"claude"},{"provider":"antigravity"}]},{"adapter":"script","available":true,"supports_launch":true,"cancel_mode":"hard_kill"}]`),
			Repos: json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"}]`)}); err != nil {
			t.Fatal(err)
		}
	}
	e := &env{t: t, ctx: ctx, st: st, link: &fakeLink{launchErr: map[string]string{}, inspect: map[string]string{}, inspectOut: map[string]string{}, inspectErr: map[string]string{}, inspectUsage: map[string]*model.UsageDelta{}, inspectResume: map[string]string{}, interrupted: map[string]bool{}, deliverErr: map[string]string{}, offline: map[string]bool{}},
		now: time.Now().UTC()}
	e.o = &dispatch.Orchestrator{Store: orchstore.Store{S: st}, Link: e.link, Now: func() time.Time { return e.now },
		Dossier: func(_ context.Context, _, task string) (model.ContextDossier, error) {
			return packetFor(task, ""), nil
		}}
	return e
}

// another is a second orchestrator on the same store and link. The server builds one for each
// event, all with the same locks; nil locks play another process.
func (e *env) another(locks *dispatch.Locks) *dispatch.Orchestrator {
	return &dispatch.Orchestrator{Store: e.o.Store, Link: e.o.Link, Now: e.o.Now, Dossier: e.o.Dossier, Online: e.o.Online, Locks: locks}
}

// packetFor is a dossier whose worker brief starts with packetHead(task).
func packetFor(task, description string) model.ContextDossier {
	var d model.ContextDossier
	d.Task.Key, d.Task.Title, d.Task.Description = task, "PACKET", description
	return d
}

func packetHead(task string) string { return "# " + task + " PACKET\n" }

func (e *env) task(title string, difficulty model.Difficulty) model.Task {
	e.t.Helper()
	tk, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: title, Difficulty: difficulty,
		AcceptanceCriteria: "go test ./... passes for the thing", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{"a.go"}})
	if err != nil {
		e.t.Fatal(err)
	}
	return tk
}

func (e *env) settings(p model.DispatchSettingsPatch) {
	e.t.Helper()
	if _, err := e.st.UpdateDispatchSettings(e.ctx, "DSP", p); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) taskState(key string) model.Task {
	e.t.Helper()
	d, err := e.st.GetTask(e.ctx, "DSP", key)
	if err != nil {
		e.t.Fatal(err)
	}
	return d.Task
}

func (e *env) runs(key string) []model.DispatchRun {
	e.t.Helper()
	rs, err := e.st.ListDispatchRuns(e.ctx, store.DispatchRunFilter{ProjectKey: "DSP", TaskKey: key})
	if err != nil {
		e.t.Fatal(err)
	}
	// oldest first reads better in tests
	for i, j := 0, len(rs)-1; i < j; i, j = i+1, j-1 {
		rs[i], rs[j] = rs[j], rs[i]
	}
	return rs
}

func (e *env) userTasks() []model.Task {
	e.t.Helper()
	ts, err := e.st.ListTasks(e.ctx, store.ListTasksFilter{ProjectKey: "DSP", OwnerRole: ptr(model.OwnerUser)})
	if err != nil {
		e.t.Fatal(err)
	}
	return ts
}

func (e *env) dispatch(key string) model.DispatchRun {
	e.t.Helper()
	r, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: key})
	if err != nil {
		e.t.Fatalf("dispatch %s: %v", key, err)
	}
	return r
}

func (e *env) finished(r model.DispatchRun, rep model.WorkerReport) model.DispatchRun {
	e.t.Helper()
	out, err := e.o.WorkerFinished(e.ctx, r.ID, rep)
	if err != nil {
		e.t.Fatalf("worker finished run %d: %v", r.ID, err)
	}
	return out
}

func TestDispatchHappyPathMergesIntoParentBranch(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Do the thing", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	if r.State != model.RunRunning || r.Band != 4 || r.Provider != "claude" || r.Model != "claude-sonnet-5-5" ||
		r.ParentBranch != "main" || r.TaskBranch != strings.ToLower(tk.Key) || r.WorktreePath != "/t3wt/"+strings.ToLower(tk.Key) ||
		r.ThreadID == "" || r.AgentName == "" {
		t.Fatalf("launched run: %+v", r)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusInProgress || got.ClaimedBy != r.AgentName {
		t.Fatalf("task after launch: status=%s claimed_by=%s", got.Status, got.ClaimedBy)
	}
	// T3 makes the worktree itself (PTM-413): no existing worktree in the payload, a new task
	// branch started from the parent branch.
	if p := e.link.launched[0]; !strings.HasPrefix(p.Prompt, packetHead(tk.Key)+"\n\n## When finished\n") || p.WorktreePath != "" ||
		p.StartPoint != "main" || p.TaskBranch != r.TaskBranch || p.ParentBranch != "main" || p.Agent != r.AgentName || p.Effort != "medium" {
		t.Fatalf("launch payload: %+v", p)
	}
	// PTM-409: a T3 worker has the full ptm MCP, no ptm_finish: it ends its turn or escalates.
	if p := e.link.launched[0].Prompt; strings.Contains(p, "ptm_finish") || !strings.Contains(p, "end your turn") ||
		!strings.Contains(p, `ptm_update {task: "`+tk.Key+`", action: "escalate"`) {
		t.Fatalf("T3 stop section: %s", p)
	}
	r = e.finished(r, model.WorkerReport{Summary: "Implemented the thing in a.go."})
	if r.State != model.RunSucceeded {
		t.Fatalf("run after finish: %+v", r)
	}
	got := e.taskState(tk.Key)
	if got.Status != model.StatusDone || !strings.Contains(got.Resolution, "Implemented the thing") || !strings.Contains(got.Resolution, "merged f00d into main") {
		t.Fatalf("task after merge: %s %q", got.Status, got.Resolution)
	}
	want := []string{"runner.launch", "git.status", "git.commit", "verify.run", "git.merge"}
	if k := e.link.kinds(); strings.Join(k, ",") != strings.Join(want, ",") {
		t.Fatalf("commands %v, want %v", k, want)
	}
	var mp model.GitMergePayload
	_ = json.Unmarshal(e.link.cmds[len(e.link.cmds)-1].Payload, &mp)
	if mp.WorktreeDir != r.WorktreePath || mp.Branch != r.TaskBranch || mp.ParentBranch != "main" || !mp.RemoveUnmanaged {
		t.Fatalf("merge payload: %+v", mp)
	}
	if as, _ := e.st.ListAgents(e.ctx, "DSP"); len(as) != 0 {
		t.Fatalf("the run's agent should have left: %+v", as)
	}
}

// PTM-472: with merge_strategy pr the run ends when its pull request is open; the task waits
// blocked on the PR with the run's resolution, and completes when the PR merges.
// The host hears of a completed task once, and only when the task really closed.
func TestTaskCompletedHook(t *testing.T) {
	e := newEnv(t)
	var heard []string
	e.o.Hooks.TaskCompleted = func(ctx context.Context, run model.DispatchRun) {
		if got := e.taskState(run.TaskKey); got.Status != model.StatusDone {
			t.Errorf("heard of %s while it is %s", run.TaskKey, got.Status)
		}
		heard = append(heard, run.TaskKey+"@"+run.Machine)
	}
	tk := e.task("Works", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	e.finished(r, model.WorkerReport{Summary: "Done."})
	if want := tk.Key + "@" + r.Machine; len(heard) != 1 || heard[0] != want || r.Machine == "" {
		t.Fatalf("heard %v, want %s", heard, want)
	}

	r = e.dispatch(e.task("Cannot close", model.DifficultyMedium).Key)
	e.breakStore("complete")
	e.finished(r, model.WorkerReport{Summary: "Done."})
	if len(heard) != 1 {
		t.Fatalf("heard of a task that did not close: %v", heard)
	}
}

func TestDispatchPRStrategyBlocksTaskOnItsPullRequest(t *testing.T) {
	e := newEnv(t)
	pr := "pr"
	if err := e.st.SetTeamSettings(e.ctx, "DSP", nil, nil, &pr, model.OwnerUser, ""); err != nil {
		t.Fatal(err)
	}
	e.link.merge = []string{"pr_opened"}
	tk := e.task("Protected work", model.DifficultyMedium)
	r := e.finished(e.dispatch(tk.Key), model.WorkerReport{Summary: "Implemented it in a.go."})
	if r.State != model.RunSucceeded || !strings.Contains(r.StatusNote, "pull/9") {
		t.Fatalf("run after pr_opened: %+v", r)
	}
	var mp model.GitMergePayload
	_ = json.Unmarshal(e.link.cmds[len(e.link.cmds)-1].Payload, &mp)
	if mp.Strategy != model.MergePR || mp.PRTitle != tk.Key+": Protected work" {
		t.Fatalf("merge payload: %+v", mp)
	}
	got := e.taskState(tk.Key)
	if got.Status != model.StatusBlocked || got.WaitKind != model.WaitGHPR || got.WaitTarget != "acme/w#9" ||
		!strings.Contains(got.Resolution, "Implemented it in a.go.") {
		t.Fatalf("task after pr_opened: %+v", got)
	}
	if as, _ := e.st.ListAgents(e.ctx, "DSP"); len(as) != 0 {
		t.Fatalf("the run's agent should have left: %+v", as)
	}
}

func TestDispatchIntoNonMainParentBranch(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Feature work", model.DifficultyMedium)
	r, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key, ParentBranch: "release-2"})
	if err != nil {
		t.Fatal(err)
	}
	e.finished(r, model.WorkerReport{Summary: "done"})
	var merge model.GitMergePayload
	for _, c := range e.link.cmds {
		if c.Kind == model.LinkCmdGitMerge {
			_ = json.Unmarshal(c.Payload, &merge)
		}
		if c.Kind == model.LinkCmdGitBranch {
			var b model.GitBranchPayload
			_ = json.Unmarshal(c.Payload, &b)
			if b.ParentBranch != "release-2" {
				t.Fatalf("git.branch parent: %+v", b)
			}
		}
	}
	if merge.ParentBranch != "release-2" || merge.Branch != strings.ToLower(tk.Key) {
		t.Fatalf("git.merge payload: %+v", merge)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusDone || !strings.Contains(got.Resolution, "into release-2") {
		t.Fatalf("task: %s %q", got.Status, got.Resolution)
	}
}

// PTM-535: a dispatched child task works on its parent task's integration branch: ptm-link
// creates it before T3 cuts the worktree from it, and the merge carries the chain.
func TestDispatchChildTaskUsesParentTaskBranch(t *testing.T) {
	e := newEnv(t)
	epic, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Epic", Kind: model.KindEpic})
	if err != nil {
		t.Fatal(err)
	}
	tk, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: "Child", ParentRef: epic.Key, Difficulty: model.DifficultyMedium,
		AcceptanceCriteria: "go test ./... passes for the thing", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{"a.go"}})
	if err != nil {
		t.Fatal(err)
	}
	epicBranch := strings.ToLower(epic.Key)
	r := e.dispatch(tk.Key)
	if r.ParentBranch != epicBranch || r.State != model.RunRunning {
		t.Fatalf("run: %+v", r)
	}
	if k := e.link.kinds(); len(k) < 2 || k[0] != model.LinkCmdGitEnsureBranches || k[1] != model.LinkCmdRunnerLaunch {
		t.Fatalf("commands %v: want git.ensure_branches before runner.launch", k)
	}
	var ep model.GitEnsureBranchesPayload
	_ = json.Unmarshal(e.link.cmds[0].Payload, &ep)
	if len(ep.Ancestors) != 1 || ep.Ancestors[0].Branch != epicBranch || ep.RepoDir != "/repo" {
		t.Fatalf("ensure payload: %+v", ep)
	}
	if p := e.link.launched[0]; p.StartPoint != epicBranch || p.ParentBranch != epicBranch {
		t.Fatalf("launch payload: %+v", p)
	}
	e.finished(r, model.WorkerReport{Summary: "done"})
	var mp model.GitMergePayload
	_ = json.Unmarshal(e.link.cmds[len(e.link.cmds)-1].Payload, &mp)
	if mp.ParentBranch != epicBranch || len(mp.Ancestors) != 1 || mp.Ancestors[0].TaskKey != epic.Key {
		t.Fatalf("merge payload: %+v", mp)
	}

	// A top-level task sends no ensure command and no chain.
	top := e.task("Top", model.DifficultyMedium)
	n := len(e.link.cmds)
	rt := e.dispatch(top.Key)
	if rt.ParentBranch != "main" || e.link.cmds[n].Kind != model.LinkCmdRunnerLaunch {
		t.Fatalf("top-level run %+v, first command %s", rt, e.link.cmds[n].Kind)
	}
}

func TestVerifyFailureIsDeliveredThenRetried(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Flaky", model.DifficultyMedium)
	e.link.verify = []string{"fail", "pass"}
	r := e.dispatch(tk.Key)
	r = e.finished(r, model.WorkerReport{Summary: "first try"})
	if r.State != model.RunRunning || r.VerifyAttempts != 1 {
		t.Fatalf("after failed verify: %+v", r)
	}
	if len(e.link.delivered) != 1 || !strings.Contains(e.link.delivered[0], "--- FAIL: TestThing") || !strings.Contains(e.link.delivered[0], "attempt 1 of 3") {
		t.Fatalf("delivered: %q", e.link.delivered)
	}
	r = e.finished(r, model.WorkerReport{Summary: "fixed"})
	if r.State != model.RunSucceeded || e.taskState(tk.Key).Status != model.StatusDone {
		t.Fatalf("after retry: %+v", r)
	}
}

func TestApprovalGatesExpensiveRuns(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(3)}) // band 4 sonnet medium is E3
	tk := e.task("Costly", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	if r.State != model.RunAwaitingApproval || r.RiskLevel != model.RiskR3 || r.ApprovalTaskKey == "" || len(e.link.launched) != 0 {
		t.Fatalf("gated run: %+v launched=%d", r, len(e.link.launched))
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusTodo {
		t.Fatalf("a gated task must not be claimed: %s", got.Status)
	}
	// An agent cannot approve it, and nothing launches until the user does.
	if _, err := e.o.Approved(e.ctx, r.ID); err == nil {
		t.Fatal("launched without the user's approval")
	}
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	if len(e.link.launched) != 0 {
		t.Fatal("tick launched an unapproved run")
	}
	if _, err := e.st.CompleteTask(e.ctx, "DSP", r.ApprovalTaskKey, "approved", true, false, false, model.OwnerUser, "user"); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	r, _ = e.st.GetDispatchRun(e.ctx, r.ID)
	if r.State != model.RunRunning || len(e.link.launched) != 1 || !e.link.launched[0].ApprovedR3 {
		t.Fatalf("approved run: %+v", r)
	}
}

func TestRejectedApprovalCancelsTheRun(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(3)})
	tk := e.task("Costly", model.DifficultyMedium)
	r := e.dispatch(tk.Key)
	if _, _, err := e.st.CancelTask(e.ctx, "DSP", r.ApprovalTaskKey, "no", false, model.OwnerUser, "user"); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ = e.st.GetDispatchRun(e.ctx, r.ID); r.State != model.RunCancelled || len(e.link.launched) != 0 {
		t.Fatalf("rejected run: %+v", r)
	}
}

func TestMergeConflictGoesBackToTheWorker(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Conflicting", model.DifficultyMedium)
	e.link.merge = []string{"conflict", "merged"}
	r := e.dispatch(tk.Key)
	r = e.finished(r, model.WorkerReport{Summary: "done"})
	if r.State != model.RunResolvingConflict || len(e.link.delivered) != 1 || !strings.Contains(e.link.delivered[0], "a.go") {
		t.Fatalf("conflict: %+v delivered=%q", r, e.link.delivered)
	}
	r = e.finished(r, model.WorkerReport{Summary: "resolved"})
	if r.State != model.RunSucceeded {
		t.Fatalf("after resume: %+v", r)
	}
	if k := e.link.kinds(); k[len(k)-1] != model.LinkCmdGitResume {
		t.Fatalf("expected git.resume last: %v", k)
	}
}

func TestQueuedMergeRetriesOnTick(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Busy main", model.DifficultyMedium)
	e.link.merge = []string{"queued", "merged"}
	r := e.dispatch(tk.Key)
	r = e.finished(r, model.WorkerReport{Summary: "done"})
	if r.State != model.RunMerging || r.Phase != model.PhaseMergeQueued {
		t.Fatalf("queued merge: %+v", r)
	}
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ = e.st.GetDispatchRun(e.ctx, r.ID); r.State != model.RunSucceeded {
		t.Fatalf("after tick: %+v", r)
	}
}

// PTM-449: ptm-link refuses launches while it drains before restarting into an update. The
// run waits and is launched again; it is not a failed attempt.
func TestLaunchRefusedByUpdatingLinkIsRetriedOnTick(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Launch during an update", model.DifficultyMedium)
	e.link.updating = 2
	r := e.dispatch(tk.Key)
	if r.State != model.RunQueued || r.Phase != model.PhaseLinkUpdating {
		t.Fatalf("refused launch: %+v", r)
	}
	for range 2 {
		if err := e.o.Tick(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	got, err := e.st.GetDispatchRun(e.ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != model.RunRunning || got.ErrorCode != "" || got.ThreadID == "" || len(e.link.launched) != 1 {
		t.Fatalf("after the update: %+v launched=%d", got, len(e.link.launched))
	}
	if rs := e.runs(tk.Key); len(rs) != 1 {
		t.Fatalf("runs: %+v", rs)
	}
}

func TestScriptRunCompletesWithoutAModel(t *testing.T) {
	e := newEnv(t)
	tk := e.task("Regenerate", model.DifficultyTrivial)
	r, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key, Script: []string{"make", "generate"}})
	if err != nil {
		t.Fatal(err)
	}
	if r.ExecutionMode != model.ExecScript || r.Band != 0 || r.Adapter != "script" || len(e.link.launched) != 1 ||
		strings.Join(e.link.launched[0].Command, " ") != "make generate" || e.link.launched[0].Prompt != "" {
		t.Fatalf("script run: %+v launched=%+v", r, e.link.launched)
	}
	if r = e.finished(r, model.WorkerReport{Summary: "exit 0"}); r.State != model.RunSucceeded || e.taskState(tk.Key).Status != model.StatusDone {
		t.Fatalf("script finished: %+v", r)
	}
}

func ptr[T any](v T) *T { return &v }

func TestWorkerStopNamesOnlyTheAdaptersTools(t *testing.T) {
	if s := dispatch.WorkerStop("openai_compat", "X-1"); !strings.Contains(s, "call finish once") || strings.Contains(s, "ptm_") {
		t.Fatalf("openai_compat: %s", s)
	}
	for _, a := range []string{"t3", "claude_cli", ""} {
		if s := dispatch.WorkerStop(a, "X-1"); strings.Contains(s, "ptm_finish") || !strings.Contains(s, "Do not call ptm_done") {
			t.Fatalf("%q: %s", a, s)
		}
	}
}

// unverifiedTask is a task with no verify_cmds: nothing can test a worker's change to it.
func (e *env) unverifiedTask(title string) model.Task {
	e.t.Helper()
	tk, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: title, Difficulty: model.DifficultyEasy,
		AcceptanceCriteria: "the wording reads well", FileRefs: []string{"README.md"}})
	if err != nil {
		e.t.Fatal(err)
	}
	return tk
}

// PTM-420: a run on a task with no verify_cmds never merges by itself; it waits for the
// user's review of its diff, and the review's approval merges it.
func TestUnverifiedRunWaitsForReviewThenMerges(t *testing.T) {
	e := newEnv(t)
	tk := e.unverifiedTask("Reword the README")
	r := e.dispatch(tk.Key)
	if r.State != model.RunRunning {
		t.Fatalf("launched run: %+v", r)
	}
	r = e.reviewDefers(e.finished(r, model.WorkerReport{Summary: "Reworded the intro."})) // PTM-428: the reviewer model goes first
	if r.State != model.RunVerifying || r.Phase != model.PhaseAwaitingReview || r.ReviewTaskKey == "" {
		t.Fatalf("run after finish: %+v", r)
	}
	for _, k := range e.link.kinds() {
		if k == model.LinkCmdGitMerge {
			t.Fatal("merged before the review")
		}
	}
	rv := e.taskState(r.ReviewTaskKey)
	if rv.OwnerRole != model.OwnerUser || !strings.Contains(rv.Description, "git diff main..."+r.TaskBranch) ||
		!strings.Contains(rv.Description, "Reworded the intro.") {
		t.Fatalf("review decision: %+v", rv)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusInProgress {
		t.Fatalf("task while in review: %s", got.Status)
	}
	// Nothing happens until the user reviews it; a duplicate report changes nothing.
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	if r = e.finished(r, model.WorkerReport{Summary: "again"}); r.State != model.RunVerifying {
		t.Fatalf("after tick and duplicate report: %+v", r)
	}
	if _, err := e.st.CompleteTask(e.ctx, "DSP", r.ReviewTaskKey, "looks good", true, false, false, model.OwnerUser, "user"); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ = e.st.GetDispatchRun(e.ctx, r.ID); r.State != model.RunSucceeded {
		t.Fatalf("after approval: %+v", r)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusDone || !strings.Contains(got.Resolution, "merged f00d into main") {
		t.Fatalf("task after review: %s %q", got.Status, got.Resolution)
	}
}

// PTM-420: rejecting the review stops the run without merging and hands the task to the user.
func TestRejectedReviewStopsTheRunWithoutMerging(t *testing.T) {
	e := newEnv(t)
	tk := e.unverifiedTask("Reword the README")
	r := e.reviewDefers(e.finished(e.dispatch(tk.Key), model.WorkerReport{Summary: "Reworded."}))
	if _, _, err := e.st.CancelTask(e.ctx, "DSP", r.ReviewTaskKey, "too terse", false, model.OwnerUser, "user"); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Tick(e.ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ = e.st.GetDispatchRun(e.ctx, r.ID); r.State != model.RunFailed || r.ErrorCode != "REVIEW_REJECTED" {
		t.Fatalf("after rejection: %+v", r)
	}
	for _, k := range e.link.kinds() {
		if k == model.LinkCmdGitMerge {
			t.Fatal("a rejected change merged")
		}
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusTodo || got.ClaimedBy != "" {
		t.Fatalf("task after rejection: %s %s", got.Status, got.ClaimedBy)
	}
	var asked bool
	for _, u := range e.userTasks() {
		if strings.HasPrefix(u.Title, "Dispatch of "+tk.Key+" failed") && strings.Contains(u.Description, "too terse") {
			asked = true
		}
	}
	if !asked {
		t.Fatalf("no follow-up decision: %+v", e.userTasks())
	}
}

// PTM-420: cancelling a run in review withdraws the review decision.
func TestCancellingARunInReviewWithdrawsTheReview(t *testing.T) {
	e := newEnv(t)
	tk := e.unverifiedTask("Reword the README")
	r := e.reviewDefers(e.finished(e.dispatch(tk.Key), model.WorkerReport{Summary: "Reworded."}))
	if _, err := e.o.Cancel(e.ctx, r.ID, "not now"); err != nil {
		t.Fatal(err)
	}
	if rv := e.taskState(r.ReviewTaskKey); rv.Status != model.StatusCancelled {
		t.Fatalf("review after cancel: %s", rv.Status)
	}
	if got := e.taskState(tk.Key); got.Status != model.StatusTodo {
		t.Fatalf("task after cancel: %s", got.Status)
	}
}

// PTM-407: a sampled first dispatch starts one band below the starting band and the run records
// the band it explored from; the project's daily cap stops exploration until the next UTC day.
func TestDispatchExploresBelowTheStartingBandUpToTheDailyCap(t *testing.T) {
	e := newEnv(t)
	e.settings(model.DispatchSettingsPatch{ExploreRate: ptr(0.5), ExploreDailyCap: ptr(1)})
	var sampled []model.Task
	for i := 0; len(sampled) < 3; i++ {
		tk, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: fmt.Sprintf("Hard thing %d", i),
			Difficulty: model.DifficultyHard, AcceptanceCriteria: "go test ./... passes", VerifyCmds: []string{"go test ./..."},
			FileRefs: []string{fmt.Sprintf("f%d.go", i)}})
		if err != nil {
			t.Fatal(err)
		}
		if dispatch.ExploreSampled(tk.Key, 0.5) {
			sampled = append(sampled, tk)
		}
	}

	plan, err := e.o.Preview(e.ctx, "DSP", sampled[0].Key, dispatch.Target{}, false)
	if err != nil || plan.Band != 4 || plan.ExploredFrom != 5 {
		t.Fatalf("preview = %+v, %v", plan, err)
	}
	if r := e.dispatch(sampled[0].Key); r.Band != 4 || r.ExploreFromBand != 5 {
		t.Fatalf("exploring run: band %d, explore_from_band %d", r.Band, r.ExploreFromBand)
	}
	// The cap of one is spent today: the next sampled task starts at its band.
	if r := e.dispatch(sampled[1].Key); r.Band != 5 || r.ExploreFromBand != 0 {
		t.Fatalf("capped run: band %d, explore_from_band %d", r.Band, r.ExploreFromBand)
	}
	// A new UTC day resets the cap.
	e.now = e.now.Add(24 * time.Hour)
	if r := e.dispatch(sampled[2].Key); r.Band != 4 || r.ExploreFromBand != 5 {
		t.Fatalf("next day's run: band %d, explore_from_band %d", r.Band, r.ExploreFromBand)
	}
}

// An adapter that reports worker_mcp gets a run-bound worker token at launch (PTM-494); one
// that does not gets none, and a failed mint fails the launch without starting a worker.
func TestLaunchMintsWorkerTokenForWorkerMCPAdapters(t *testing.T) {
	e := newEnv(t)
	var minted []model.DispatchRun
	mintErr := error(nil)
	e.o.WorkerToken = func(_ context.Context, run model.DispatchRun) (model.WorkerMCP, error) {
		minted = append(minted, run)
		if mintErr != nil {
			return model.WorkerMCP{}, mintErr
		}
		return model.WorkerMCP{Path: "/mcp?worker=" + run.TaskKey + "&agent=" + run.AgentName, Token: fmt.Sprintf("ptm_w_run%d", run.ID)}, nil
	}

	task := func(title, file string) model.Task {
		tk, err := e.st.CreateTask(e.ctx, store.CreateTaskInput{ProjectKey: "DSP", Title: title, Difficulty: model.DifficultyMedium,
			AcceptanceCriteria: "go test ./... passes", VerifyCmds: []string{"go test ./..."}, FileRefs: []string{file}})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	e.dispatch(task("No worker mode", "a.go").Key)
	if len(minted) != 0 || e.link.launched[0].WorkerMCP != nil {
		t.Fatalf("minted for an adapter without worker_mcp: %v %+v", minted, e.link.launched[0].WorkerMCP)
	}

	if _, err := e.st.UpsertMachineCapabilities(e.ctx, model.MachineCapabilities{Machine: "mac", MaxConcurrency: 4, DispatchEnabled: true,
		Adapters: json.RawMessage(`[{"adapter":"t3","available":true,"supports_launch":true,"cancel_mode":"soft_hook_stop","worker_mcp":true,
			"providers":[{"provider":"claude"}]}]`),
		Repos: json.RawMessage(`[{"root_path":"/repo","project_key":"DSP","default_branch":"main"}]`)}); err != nil {
		t.Fatal(err)
	}
	r := e.dispatch(task("Worker mode", "b.go").Key)
	if r.State != model.RunRunning || len(minted) != 1 || minted[0].ID != r.ID || minted[0].AgentName != r.AgentName {
		t.Fatalf("run %+v, minted %+v", r, minted)
	}
	if w := e.link.launched[1].WorkerMCP; w == nil || w.Token != fmt.Sprintf("ptm_w_run%d", r.ID) ||
		w.Path != "/mcp?worker="+r.TaskKey+"&agent="+r.AgentName {
		t.Fatalf("launch worker_mcp: %+v", w)
	}

	mintErr = fmt.Errorf("no such task")
	tk := task("Mint fails", "c.go")
	if _, err := e.o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key}); err != nil {
		t.Logf("dispatch: %v", err)
	}
	if len(e.link.launched) != 2 {
		t.Fatalf("a worker launched without its token: %d launches", len(e.link.launched))
	}
	runs := e.runs(tk.Key)
	if len(runs) == 0 || runs[0].State != model.RunFailed || !strings.Contains(runs[0].StatusNote, "could not mint the worker token") {
		t.Fatalf("failed mint run: %+v", runs)
	}
}

// PTM-447: two orchestrators that share no in-process task lock (as two server processes
// would) dispatch one task at the same moment: the database lets exactly one run exist, the
// other call gets CONFLICT, and the winner keeps its claim on the task.
func TestConcurrentDispatchOfOneTaskCreatesOneRun(t *testing.T) {
	for _, gated := range []bool{false, true} {
		t.Run(fmt.Sprintf("gated=%v", gated), func(t *testing.T) {
			e := newEnv(t)
			if gated {
				e.settings(model.DispatchSettingsPatch{ApproveFromExpense: ptr(3)})
			}
			tk := e.task("Raced", model.DifficultyMedium)
			orchs := []*dispatch.Orchestrator{e.o, e.another(nil)}
			errs := make([]error, len(orchs))
			runs := make([]model.DispatchRun, len(orchs))
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i, o := range orchs {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					runs[i], errs[i] = o.Dispatch(e.ctx, dispatch.Request{Project: "DSP", Task: tk.Key})
				}()
			}
			close(start)
			wg.Wait()
			won := -1
			for i, err := range errs {
				if err == nil {
					if won >= 0 {
						t.Fatalf("both dispatches succeeded: %+v / %+v", runs[won], runs[i])
					}
					won = i
				} else if !strings.Contains(err.Error(), "already") {
					t.Errorf("loser: want a conflict, got %v", err)
				}
			}
			if won < 0 {
				t.Fatalf("no dispatch succeeded: %v", errs)
			}
			if rs := e.runs(tk.Key); len(rs) != 1 {
				t.Fatalf("want exactly one run, got %d: %+v", len(rs), rs)
			}
			got := e.taskState(tk.Key)
			if gated {
				if got.Status != model.StatusTodo || len(e.userTasks()) != 1 {
					t.Fatalf("gated: task %s, %d approval tasks", got.Status, len(e.userTasks()))
				}
			} else if got.Status != model.StatusInProgress || got.ClaimedBy != runs[won].AgentName {
				t.Fatalf("the winner lost its claim: status %s claimed by %q, run agent %q", got.Status, got.ClaimedBy, runs[won].AgentName)
			}
		})
	}
}
