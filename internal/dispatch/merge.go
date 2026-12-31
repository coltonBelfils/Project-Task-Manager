package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"ptm/internal/model"
)

func (o *Orchestrator) merge(ctx context.Context, run model.DispatchRun, t model.Task) (model.DispatchRun, error) {
	run, err := o.transition(ctx, run, Transition{To: stepMerging})
	if err != nil {
		return run, err
	}
	res, m, err := o.gitMerge(ctx, run, t)
	return o.afterMerge(ctx, run, t, res, m, err)
}

// gitMerge runs git.merge for run.
func (o *Orchestrator) gitMerge(ctx context.Context, run model.DispatchRun, t model.Task) (res model.LinkCommandResult, m model.MergeResult, err error) {
	res, err = o.cmd(ctx, run, model.LinkCmdGitMerge, o.mergePayload(ctx, run, t), &m)
	return res, m, err
}

// gitResume runs git.resume for run.
func (o *Orchestrator) gitResume(ctx context.Context, run model.DispatchRun, t model.Task) (res model.LinkCommandResult, m model.MergeResult, err error) {
	res, err = o.cmd(ctx, run, model.LinkCmdGitResume, model.GitResumePayload{GitMergePayload: o.mergePayload(ctx, run, t)}, &m)
	return res, m, err
}

func (o *Orchestrator) mergePayload(ctx context.Context, run model.DispatchRun, t model.Task) model.GitMergePayload {
	strategy, title, body := o.mergeStrategy(ctx, t)
	chain := o.runChain(ctx, run)
	return model.GitMergePayload{Agent: run.AgentName, WorktreeDir: run.WorktreePath,
		Branch: run.TaskBranch, ParentBranch: run.ParentBranch, TaskKey: t.Key,
		RepoDir: o.machineRepo(ctx, run.ProjectKey, run.Machine).RootPath, Head: o.checkedHead(ctx, run),
		RemoveUnmanaged: o.runnerMadeWorktree(ctx, run), Strategy: strategy, PRTitle: title, PRBody: body,
		Ancestors: chain.Ancestors, BaseBranch: chain.BaseBranch}
}

// checkedHead is the commit run's last checkpoint left its branch at ("" if unknown). When a
// merge is repeated after its worktree was removed, it tells ptm-link what must have landed.
func (o *Orchestrator) checkedHead(ctx context.Context, run model.DispatchRun) string {
	for _, kinds := range [][]string{{model.LinkCmdGitStatus, model.LinkCmdGitCommit}, {model.LinkCmdGitStatus}} {
		c, err := o.Store.LastCommand(ctx, run.ID, kinds...)
		if err != nil || c == nil {
			return ""
		}
		if c.Status != model.CommandSucceeded { // nothing to commit: the status before it says where the branch is
			continue
		}
		var r struct {
			CommitSHA  string `json:"commit_sha"`
			HeadCommit string `json:"head_commit"`
		}
		_ = json.Unmarshal(c.Result, &r)
		return orDefault(r.CommitSHA, r.HeadCommit)
	}
	return ""
}

// mergeStrategy is the task's project merge strategy, with the pull request's title and body
// when it is model.MergePR (PTM-472). A lookup failure falls back to direct merging.
func (o *Orchestrator) mergeStrategy(ctx context.Context, t model.Task) (strategy, title, body string) {
	strategy, err := o.Store.MergeStrategy(ctx, t.ProjectKey)
	if err != nil || strategy != model.MergePR {
		return model.MergeDirect, "", ""
	}
	title, body = model.PullRequestText(t.Key, t.Title, t.Description)
	return strategy, title, body
}

func (o *Orchestrator) resumeMerge(ctx context.Context, run model.DispatchRun, rep model.WorkerReport) (model.DispatchRun, error) {
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	run, err = o.transition(ctx, run, Transition{To: stepMerging, Set: model.DispatchRunPatch{TurnFinished: rep.InTurn}})
	if err != nil {
		return run, err
	}
	res, m, err := o.gitResume(ctx, run, t)
	return o.afterResume(ctx, run, t, res, m, err)
}

// afterResume is afterMerge for a resumed merge.
func (o *Orchestrator) afterResume(ctx context.Context, run model.DispatchRun, t model.Task, res model.LinkCommandResult, m model.MergeResult, err error) (model.DispatchRun, error) {
	if err == nil && res.OK && m.Status == model.MergeStatusConflict {
		// Still conflicted: the turn counts as a failed attempt, so a worker that cannot resolve
		// it is not asked forever. The user gets it: a successor would hit the same conflict.
		attempts := run.VerifyAttempts + 1
		if run, err = o.transition(ctx, run, Transition{Set: model.DispatchRunPatch{VerifyAttempts: &attempts}}); err != nil {
			return run, err
		}
		settings, err := o.Store.Settings(ctx, run.ProjectKey)
		if err != nil {
			return run, err
		}
		if attempts > settings.MaxVerifyRetries {
			return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: fmt.Sprintf("the merge conflict is still there after %d attempts", attempts),
				Evidence: conflictText(run, m)})
		}
	}
	return o.afterMerge(ctx, run, t, res, m, err)
}

// conflictText tells a worker which conflicts the merge into its branch left.
func conflictText(run model.DispatchRun, m model.MergeResult) string {
	var text strings.Builder
	text.WriteString("Merging " + run.ParentBranch + " into your branch hit conflicts. Resolve them in the worktree, keeping both sides' intent, then finish again; ptm resumes the merge.\n\n")
	if m.Conflict != nil {
		text.WriteString(m.Conflict.Summary)
		for _, f := range m.Conflict.Files {
			text.WriteString("\n- " + f.Path)
		}
	}
	return text.String()
}

// cleanupPredecessors removes the worktrees and branches earlier runs of the task left on the
// machine: each T3 successor worked in a new worktree on a branch of its own
// (ownWorktreeBranch), and the merged branch contains theirs. Other adapters reuse one
// worktree, so for them there is nothing to remove. Teardown refuses dirty
// worktrees and unmerged branches, so nothing unmerged is lost. It returns what failed.
func (o *Orchestrator) cleanupPredecessors(ctx context.Context, run model.DispatchRun) string {
	runs, err := o.Store.Runs(ctx, run.ProjectKey, run.TaskKey, false)
	if err != nil {
		return err.Error()
	}
	seen := map[string]bool{run.WorktreePath: true}
	var warns []string
	for _, r := range runs {
		if r.ID == run.ID || r.Machine != run.Machine || r.WorktreePath == "" || seen[r.WorktreePath] ||
			r.TaskBranch == "" || r.TaskBranch == run.ParentBranch {
			continue
		}
		seen[r.WorktreePath] = true
		res, err := o.cmd(ctx, run, model.LinkCmdGitTeardown, model.GitTeardownPayload{Agent: run.AgentName,
			RepoDir: o.machineRepo(ctx, run.ProjectKey, run.Machine).RootPath, Branch: r.TaskBranch,
			WorktreePath: r.WorktreePath, RemoveUnmanaged: true}, nil)
		switch {
		case err != nil:
			warns = append(warns, r.TaskBranch+": "+err.Error())
		case !res.OK && res.ErrorCode != model.ErrCodeNotFound:
			warns = append(warns, r.TaskBranch+": "+cmdError(res))
		}
	}
	return strings.Join(warns, "; ")
}

func (o *Orchestrator) afterMerge(ctx context.Context, run model.DispatchRun, t model.Task, res model.LinkCommandResult, m model.MergeResult, err error) (model.DispatchRun, error) {
	if err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: err.Error()})
	}
	if !res.OK {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: cmdError(res)})
	}
	if paused := m.Status == model.MergeStatusConflict; paused != run.Meta.MergePaused {
		if run, err = o.transition(ctx, run, Transition{Meta: func(m *model.RunMeta) { m.MergePaused = paused }}); err != nil {
			return run, err
		}
	}
	switch m.Status {
	case model.MergeStatusMerged:
		note := fmt.Sprintf("merged %s into %s", orDefault(m.ShortSHA, m.CommitSHA), run.ParentBranch)
		if m.Pushed {
			note += " and pushed"
		}
		if m.CleanupWarning != "" {
			note += " (cleanup: " + m.CleanupWarning + ")"
		}
		if w := o.cleanupPredecessors(ctx, run); w != "" {
			note += " (earlier runs' worktrees: " + w + ")"
		}
		return o.succeed(ctx, run, t, note)
	case model.MergeStatusPROpened:
		return o.awaitPR(ctx, run, t, m)
	case model.MergeStatusQueued:
		return o.transition(ctx, run, Transition{To: stepMergeQueued, Set: withNote("waiting for the merge turn on " + run.ParentBranch)})
	case model.MergeStatusConflict:
		text := conflictText(run, m)
		if run.Band <= 2 {
			return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "merge conflict on a small-model band", Evidence: text})
		}
		// Delivered before the state says the worker is resolving: until then its last turn still
		// reads as finished, which a poll would take for the conflict being resolved.
		if err := o.deliver(ctx, run, text); err != nil {
			return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "could not deliver the conflict packet: " + err.Error(), Evidence: text})
		}
		return o.transition(ctx, run, Transition{To: stepConflict, Set: withNote("merge conflict sent to the worker")})
	case model.MergeStatusVerifyFailed:
		ex, scope, rejected := "", "", false
		if m.Verify != nil {
			ex = strings.TrimSpace(fmt.Sprintf("$ %s\n%s\n%s", m.Verify.FailedCmd, m.Verify.Excerpt, m.Verify.Summary))
			// Files out of scope are named under policy warn too, where they reject nothing.
			scope, rejected = strings.Join(m.Verify.OutOfScope, ", "), t.FileScopePolicy == model.FileScopeStrict && len(m.Verify.OutOfScope) > 0
		}
		// The merge is over: from here on this is a failed verification like any other.
		if run, err = o.transition(ctx, run, Transition{To: stepVerifying}); err != nil {
			return run, err
		}
		return o.verifyFailed(ctx, run, "after merging "+run.ParentBranch+":\n"+ex, rejected, scope)
	}
	return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "merge ended " + orDefault(m.Status, "without a status")})
}

// runResolution is the task resolution a finished run leaves: the worker's summary and how
// the run went.
func runResolution(run model.DispatchRun, note string) string {
	resolution := strings.TrimSpace(run.Summary)
	if resolution == "" {
		resolution = "Done by dispatch run " + fmt.Sprint(run.ID) + "."
	}
	return resolution + fmt.Sprintf("\n\nDispatched: %s/%s %s, band %d on %s; verified by ptm-link; %s.",
		orDefault(run.Provider, "script"), orDefault(run.Model, "-"), run.Effort, run.Band, run.Machine, note)
}

// awaitPR ends a run whose merge opened a pull request (merge strategy pr, PTM-472): the run
// succeeded, and the task waits blocked on the PR with the run's resolution; ptm completes it
// when the PR merges, or surfaces it for review if the PR is closed unmerged.
func (o *Orchestrator) awaitPR(ctx context.Context, run model.DispatchRun, t model.Task, m model.MergeResult) (model.DispatchRun, error) {
	if m.PRRepo == "" || m.PRNumber <= 0 {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "the merge opened a pull request but did not say which"})
	}
	note := fmt.Sprintf("opened pull request %s for %s; the task completes when it merges", orDefault(m.PRURL, fmt.Sprintf("%s#%d", m.PRRepo, m.PRNumber)), run.ParentBranch)
	if err := o.Store.AwaitPR(ctx, t.ProjectKey, t.Key, run.AgentName, PullRequest{Repo: m.PRRepo, Number: m.PRNumber, URL: m.PRURL},
		runResolution(run, note)); err != nil {
		return o.landed(ctx, run, t, note, fmt.Errorf("await pull request for %s: %w", t.Key, err))
	}
	_ = o.Store.Release(ctx, t.ProjectKey, "", run.AgentName, "")
	out, err := o.transition(ctx, run, Transition{To: stepSucceeded, Set: model.DispatchRunPatch{StatusNote: &note, ErrorCode: ptr("")}})
	if err == nil {
		o.notifyRequester(ctx, out, runNotification(out, "opened a PR", note))
	}
	return out, err
}

// succeed finishes a run and its task.
func (o *Orchestrator) succeed(ctx context.Context, run model.DispatchRun, t model.Task, note string) (model.DispatchRun, error) {
	resolution := runResolution(run, note)
	if err := o.Store.Complete(ctx, t.ProjectKey, t.Key, run.AgentName, resolution); err != nil {
		return o.landed(ctx, run, t, note, fmt.Errorf("complete %s: %w", t.Key, err))
	}
	if o.Hooks.TaskCompleted != nil {
		o.Hooks.TaskCompleted(ctx, run)
	}
	_ = o.Store.Release(ctx, t.ProjectKey, "", run.AgentName, "")
	out, err := o.transition(ctx, run, Transition{To: stepSucceeded, Set: model.DispatchRunPatch{StatusNote: &note, ErrorCode: ptr("")}})
	if err == nil {
		o.notifyRequester(ctx, out, runNotification(out, "succeeded", note))
	}
	return out, err
}

// landed ends a run whose work landed (note says how) but whose task ptm could not close: the
// user gets it, since nothing would take the run any further. A run that never merged (a
// script) keeps its state and returns err, so its next poll tries again.
func (o *Orchestrator) landed(ctx context.Context, run model.DispatchRun, t model.Task, note string, err error) (model.DispatchRun, error) {
	if run.State != model.RunMerging {
		return run, err
	}
	return o.giveUp(ctx, run, Failure{Trigger: TriggerMerge, Reason: "the work has already landed (" + note +
		"), so do not dispatch it again; only the task could not be closed: " + err.Error()}, o.history(ctx, t))
}
