package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"ptm/internal/dossier"
	"ptm/internal/model"
)

// join puts a run's agent on the team before launch, so the launched session binds to it: a
// worker claims the task as it; a consult only joins, since the task stays with the failed worker.
func (o *Orchestrator) join(ctx context.Context, t model.Task, agent, machine, role string) error {
	if role == model.RoleConsult {
		return o.Store.Join(ctx, t.ProjectKey, agent, machine)
	}
	return o.Store.Claim(ctx, t.ProjectKey, t.Key, agent, machine)
}

func agentName(taskKey string, attempt int) string {
	name := fmt.Sprintf("d-%s-%d", strings.ToLower(taskKey), attempt)
	if len(name) > 24 {
		name = name[len(name)-24:]
		name = strings.TrimLeft(name, "-")
	}
	return name
}

// defaultBranch is the default branch of the machine's checkout of project, or "main".
func (o *Orchestrator) defaultBranch(ctx context.Context, project, machine string) string {
	if repo := o.machineRepo(ctx, project, machine); repo.DefaultBranch != "" {
		return repo.DefaultBranch
	}
	return "main"
}

// machineRepo finds the machine's checkout of project.
func (o *Orchestrator) machineRepo(ctx context.Context, project, machine string) model.MachineRepo {
	machines, err := o.Store.Machines(ctx)
	if err != nil {
		return model.MachineRepo{}
	}
	root, _ := o.Store.ProjectRoot(ctx, project)
	for _, m := range machines {
		if m.Machine != machine {
			continue
		}
		var repos []model.MachineRepo
		_ = json.Unmarshal(m.Repos, &repos)
		for _, r := range repos {
			if r.ProjectKey == project || (root != "" && filepath.Clean(r.RootPath) == filepath.Clean(root)) {
				return r
			}
		}
	}
	return model.MachineRepo{}
}

// chainFor resolves task's branch chain (model.ResolveBranchChain) from its parent tasks
// and an explicit parent branch. A lookup failure gives the explicit branch alone.
func (o *Orchestrator) chainFor(ctx context.Context, project, task, explicitParent string) model.BranchChain {
	parents, err := o.Store.Ancestors(ctx, project, task)
	if err != nil {
		return model.BranchChain{ParentBranch: explicitParent}
	}
	return model.ResolveBranchChain(parents, explicitParent)
}

// runChain is the part of run's task's branch chain that starts at the run's parent
// branch, or empty when that branch is not a parent task's (a top-level task, or a run
// started before its parent task had a branch): ptm-link then syncs nothing.
func (o *Orchestrator) runChain(ctx context.Context, run model.DispatchRun) model.BranchChain {
	c := o.chainFor(ctx, run.ProjectKey, run.TaskKey, run.ParentBranch)
	if len(c.Ancestors) == 0 || c.ParentBranch != run.ParentBranch || c.Ancestors[0].Branch != run.ParentBranch {
		return model.BranchChain{ParentBranch: run.ParentBranch}
	}
	return c
}

// launch prepares the worktree (git.branch), sends runner.launch with the worker packet and
// records the handle. A consult runs read-only in the same worktree as the run it diagnoses,
// except on an adapter that makes its own worktree (T3), where every run gets a new one
// started from the latest earlier run's branch (ownWorktreeBranch).
func (o *Orchestrator) launch(ctx context.Context, run model.DispatchRun, t model.Task, prev *model.DispatchRun) (model.DispatchRun, error) {
	run, err := o.transition(ctx, run, Transition{To: stepLaunching, Set: withNote("")})
	if err != nil {
		return run, err
	}
	repo := o.machineRepo(ctx, t.ProjectKey, run.Machine)
	worktree := ""
	if prev != nil && prev.Machine == run.Machine {
		worktree = prev.WorktreePath
	}
	script := run.ExecutionMode == model.ExecScript
	startPoint := ""
	chain := o.runChain(ctx, run)
	if len(chain.Ancestors) > 0 && worktree == "" && !script && createsOwnWorktree(run.Adapter) {
		// T3 cuts its worktree from the parent branch, so that branch must exist first.
		res, err := o.cmd(ctx, run, model.LinkCmdGitEnsureBranches, model.GitEnsureBranchesPayload{Agent: run.AgentName,
			RepoDir: repo.RootPath, Fetch: true, Ancestors: chain.Ancestors, BaseBranch: chain.BaseBranch}, nil)
		if err != nil {
			return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not create the parent task's branch: " + err.Error()})
		}
		if !res.OK {
			return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not create the parent task's branch: " + cmdError(res)})
		}
	}
	if createsOwnWorktree(run.Adapter) && !script {
		// T3 cannot run a thread in an existing worktree, so every run gets a new one from T3:
		// the first from the parent branch, a successor from its predecessor's committed branch
		// on a branch of its own (PTM-413). ptm-link adopts it after the launch.
		var err error
		if run.TaskBranch, startPoint, err = o.ownWorktreeBranch(ctx, run, t); err != nil {
			return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not name the task branch: " + err.Error()})
		}
		worktree = ""
	} else if worktree == "" && !script {
		var wt struct {
			WorktreePath string `json:"worktree_path"`
			Branch       string `json:"branch"`
		}
		res, err := o.cmd(ctx, run, model.LinkCmdGitBranch, model.GitBranchPayload{Agent: run.AgentName, RepoDir: repo.RootPath,
			TaskKey: t.Key, TaskCreatedAt: t.CreatedAt, Fetch: true, Branch: run.TaskBranch, ParentBranch: run.ParentBranch, Ancestors: chain.Ancestors, BaseBranch: chain.BaseBranch}, &wt)
		if err != nil {
			return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not prepare the task worktree: " + err.Error()})
		}
		if !res.OK {
			return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not prepare the task worktree: " + cmdError(res)})
		}
		worktree = wt.WorktreePath
		if wt.Branch != "" {
			run.TaskBranch = wt.Branch
		}
	}
	prompt, err := o.prompt(ctx, run, t)
	if err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not build the worker packet: " + err.Error()})
	}
	payload := model.RunnerLaunchPayload{
		Adapter: run.Adapter, Agent: run.AgentName, RunID: run.ID, ProjectKey: t.ProjectKey, TaskKey: t.Key, Title: t.Title,
		RepoPath: repo.RootPath, WorktreePath: worktree, ParentBranch: run.ParentBranch, TaskBranch: run.TaskBranch,
		StartPoint: startPoint, Provider: run.Provider, Model: run.Model, Effort: run.Effort, Options: stringOptions(run.Options), Prompt: prompt,
	}
	if isReview(run) && run.Adapter == model.AdapterOpenAICompat {
		// The reviewer gives its verdict as finish arguments (PTM-519).
		if payload.Options == nil {
			payload.Options = map[string]string{}
		}
		payload.Options[optFinish] = finishReview
	}
	if script {
		var opts struct {
			Command []string `json:"command"`
		}
		_ = json.Unmarshal(run.Options, &opts)
		payload.Command, payload.Options, payload.Prompt = opts.Command, nil, ""
	}
	if run.RiskLevel == model.RiskR3 && run.ApprovalTaskKey != "" {
		payload.ApprovedR3 = true
	}
	if !script && o.WorkerToken != nil && o.usesWorkerMCP(ctx, run.Machine, run.Adapter) {
		w, err := o.WorkerToken(ctx, run)
		if err != nil {
			return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not mint the worker token: " + err.Error()})
		}
		payload.WorkerMCP = &w
	}
	res, err := o.cmd(ctx, run, model.LinkCmdRunnerLaunch, payload, nil)
	if err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: err.Error()})
	}
	return o.launched(ctx, run, payload, res)
}

// launched takes the result of run's runner.launch, which sent p: it records the worker's
// handle, or handles the failure.
func (o *Orchestrator) launched(ctx context.Context, run model.DispatchRun, p model.RunnerLaunchPayload, res model.LinkCommandResult) (model.DispatchRun, error) {
	run.TaskBranch = p.TaskBranch
	var h model.RunnerHandle
	if res.OK && len(res.Result) > 0 {
		if err := json.Unmarshal(res.Result, &h); err != nil {
			return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "runner.launch result: " + err.Error()})
		}
	}
	if !res.OK {
		if res.ErrorCode == model.ErrCodeLinkUpdating {
			// Nothing started: the run waits, and Tick launches it once ptm-link has restarted.
			return o.transition(ctx, run, Transition{To: stepLinkUpdating, Set: model.DispatchRunPatch{TaskBranch: &run.TaskBranch,
				StatusNote: ptr("waiting for ptm-link on " + run.Machine + " to finish updating")}})
		}
		if IsRateLimitError(res.ErrorCode, res.Error) || IsTooLargeError(res.ErrorCode, res.Error) {
			return o.RateLimited(ctx, run.ID, res.Error, "")
		}
		return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: cmdError(res)})
	}
	patch := model.DispatchRunPatch{ThreadID: &h.ExternalID, TaskBranch: &run.TaskBranch, StatusNote: ptr("")}
	if h.ThreadURL != "" {
		patch.ThreadURL = &h.ThreadURL
	}
	worktree := p.WorktreePath
	if h.WorktreePath != "" && h.WorktreePath != p.RepoPath {
		worktree = h.WorktreePath
		if h.Branch != "" && h.Branch != run.ParentBranch {
			patch.TaskBranch = &h.Branch
		}
	}
	if worktree != "" {
		patch.WorktreePath = &worktree
	}
	out, err := o.transition(ctx, run, Transition{To: stepRunning, Set: patch})
	if moved(err) {
		// The run was cancelled (or otherwise ended) while it launched: stop the worker that
		// just started, which nothing else knows the handle of.
		if h.Adapter == "" {
			h.Adapter = run.Adapter
		}
		_, _ = o.cmd(ctx, run, model.LinkCmdRunnerCancel, model.RunnerCancelPayload{Handle: h, Reason: model.StopUser}, nil)
	}
	return out, err
}

// usesWorkerMCP reports whether adapter on machine connects its session to the worker MCP
// profile (model.RunnerCapabilities.WorkerMCP), so its launch needs a run-bound worker token.
func (o *Orchestrator) usesWorkerMCP(ctx context.Context, machine, adapter string) bool {
	machines, err := o.Store.Machines(ctx)
	if err != nil {
		return false
	}
	for _, m := range machines {
		if m.Machine != machine {
			continue
		}
		var caps []model.RunnerCapabilities
		_ = json.Unmarshal(m.Adapters, &caps)
		for _, c := range caps {
			if c.Adapter == adapter {
				return c.WorkerMCP
			}
		}
	}
	return false
}

// createsOwnWorktree reports whether the adapter makes the task worktree itself at launch
// (T3), so ptm must not prepare one with git.branch.
func createsOwnWorktree(adapter string) bool { return adapter == model.AdapterT3 }

// runnerMadeWorktree reports whether run's worktree was made by a T3 launch, this run's or an
// earlier one's that a non-T3 successor (a free-API failover, say) went on in. ptm-link adopted
// it as unmanaged, so merge must be told to remove it.
func (o *Orchestrator) runnerMadeWorktree(ctx context.Context, run model.DispatchRun) bool {
	if createsOwnWorktree(run.Adapter) {
		return true
	}
	if run.WorktreePath == "" {
		return false
	}
	runs, err := o.Store.Runs(ctx, run.ProjectKey, run.TaskKey, false)
	if err != nil {
		return false
	}
	for _, r := range runs {
		if createsOwnWorktree(r.Adapter) && r.Machine == run.Machine && r.WorktreePath == run.WorktreePath {
			return true
		}
	}
	return false
}

// ownWorktreeBranch names the branch a self-worktree run works on and the ref its worktree
// starts from. A task's first run takes the task branch from the parent branch. Any later run
// gets <task key>-r<run id>, since a branch can be checked out in only one worktree and an
// earlier run may hold it. It starts from the branch of the latest earlier run that had a
// worktree on this machine and did not merge (its work was checkpointed there; a consult is
// read-only, so it is skipped), else from the parent branch.
func (o *Orchestrator) ownWorktreeBranch(ctx context.Context, run model.DispatchRun, t model.Task) (branch, start string, err error) {
	runs, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, false)
	if err != nil {
		return "", "", err
	}
	start = run.ParentBranch
	var latest int64
	earlier := false
	for _, r := range runs {
		if r.ID >= run.ID {
			continue
		}
		earlier = true
		if r.ID > latest && r.Machine == run.Machine && r.WorktreePath != "" && r.State != model.RunSucceeded && r.Role != model.RoleConsult &&
			r.TaskBranch != "" && r.TaskBranch != run.ParentBranch {
			latest, start = r.ID, r.TaskBranch
		}
	}
	if earlier {
		return successorBranch(t.Key, run.ID), start, nil
	}
	branch = run.TaskBranch
	if branch == "" || branch == run.ParentBranch {
		branch = strings.ToLower(t.Key)
	}
	return branch, start, nil
}

func successorBranch(taskKey string, runID int64) string {
	return fmt.Sprintf("%s-r%d", strings.ToLower(taskKey), runID)
}

func stringOptions(raw json.RawMessage) map[string]string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || len(m) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, v := range m {
		switch x := v.(type) {
		case string:
			out[k] = x
		case nil:
		default:
			b, _ := json.Marshal(x)
			out[k] = string(b)
		}
	}
	return out
}

// prompt is the worker packet plus whatever this run must know about the runs before it.
func (o *Orchestrator) prompt(ctx context.Context, run model.DispatchRun, t model.Task) (string, error) {
	base := ""
	if o.Dossier != nil {
		d, err := o.Dossier(ctx, t.ProjectKey, t.Key)
		if err != nil {
			return "", err
		}
		base = dossier.WorkerBrief(d)
	}
	brief, err := o.brief(ctx, run, t)
	if err != nil {
		return "", err
	}
	if run.Role != model.RoleConsult { // a consult's brief says how it finishes
		brief = strings.TrimSpace(brief + "\n\n## When finished\n" + WorkerStop(run.Adapter, t.Key))
	}
	if base == "" {
		return brief, nil
	}
	return base + "\n\n" + brief, nil
}

// deliver sends text to the run's worker (runner.deliver), clipped to MaxDeliverBytes.
func (o *Orchestrator) deliver(ctx context.Context, run model.DispatchRun, text string) error {
	if len(text) > MaxDeliverBytes {
		text = text[:MaxDeliverBytes-len("\n…[truncated]")] + "\n…[truncated]"
	}
	res, err := o.cmd(ctx, run, model.LinkCmdRunnerDeliver, model.RunnerDeliverPayload{Handle: handle(run), Text: text}, nil)
	if err != nil {
		return err
	}
	if !res.OK {
		return errors.New(cmdError(res))
	}
	return nil
}
