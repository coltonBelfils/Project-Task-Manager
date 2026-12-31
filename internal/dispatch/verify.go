package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// TurnEndReport is the report of a worker or consult whose turn ended without ptm_finish.
// last is the session's final message as ptm-link sent it (redacted and cut), or "": a
// consult's advice JSON is in it, so ParseAdvice still finds it.
func TurnEndReport(last string) model.WorkerReport {
	const note = "The worker's turn ended without ptm_finish; ptm verified the worktree."
	if strings.TrimSpace(last) == "" {
		return model.WorkerReport{Outcome: model.OutcomeDone, Summary: note}
	}
	return model.WorkerReport{Outcome: model.OutcomeDone, Summary: note + "\n\nIts final message:\n" + last}
}

// WorkerFinished advances a run whose worker ended its turn or called ptm_finish.
func (o *Orchestrator) WorkerFinished(ctx context.Context, runID int64, rep model.WorkerReport) (model.DispatchRun, error) {
	ctx, run, leave, err := o.enter(ctx, runID)
	defer leave()
	if err != nil || model.RunStateTerminal(run.State) {
		return run, err
	}
	if rep.Outcome == model.OutcomeEscalate && !canEscalate(run) {
		return run, nil // its successor is already on the way
	}
	if run.Role == model.RoleConsult && rep.Outcome != model.OutcomeEscalate {
		return o.consultFinished(ctx, run, rep)
	}
	if rep.Outcome == model.OutcomeEscalate {
		return o.fail(ctx, run, Failure{Trigger: TriggerWorker, Reason: orDefault(rep.Reason, rep.Summary), Evidence: rep.Evidence})
	}
	switch run.State {
	case model.RunRunning, model.RunLaunching:
	case model.RunResolvingConflict:
		return o.resumeMerge(ctx, run, rep)
	default:
		return run, nil // already verifying or merging: a duplicate report
	}
	if rep.Summary != "" {
		if run, err = o.transition(ctx, run, Transition{Set: model.DispatchRunPatch{Summary: &rep.Summary}}); err != nil {
			return run, err
		}
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	if run.ExecutionMode == model.ExecScript {
		return o.succeed(ctx, run, t, "script run "+fmt.Sprint(run.ID)+" passed: "+rep.Summary)
	}
	run, err = o.transition(ctx, run, Transition{To: stepVerifying, Set: model.DispatchRunPatch{TurnFinished: rep.InTurn}})
	if err != nil {
		return run, err
	}
	return o.check(ctx, run, t)
}

// canEscalate reports whether run may still give up on its task: not once ptm is starting its
// successor, nor before it was launched.
func canEscalate(run model.DispatchRun) bool {
	return run.State != model.RunEscalating && CanMove(stepOf(run), stepEscalating)
}

// check commits what the worker left and verifies it. Read-only verification runs enforce zero
// edits, run any verify_cmds, tear down their clean worktree, and succeed without merging.
func (o *Orchestrator) check(ctx context.Context, run model.DispatchRun, t model.Task) (model.DispatchRun, error) {
	if run.Meta.ReadOnly {
		return o.checkReadOnly(ctx, run, t)
	}
	if err := o.checkpoint(ctx, run, t, "checkpoint"); err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "checkpoint commit failed: " + err.Error()})
	}
	v, err := o.verify(ctx, run, t)
	if err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "verification could not run: " + err.Error()})
	}
	return o.verified(ctx, run, t, v)
}

func (o *Orchestrator) checkReadOnly(ctx context.Context, run model.DispatchRun, t model.Task) (model.DispatchRun, error) {
	if run.WorktreePath != "" {
		dirty, err := o.changedPaths(ctx, run)
		if err != nil {
			return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "read-only status check failed: " + err.Error()})
		}
		if len(dirty) > 0 {
			return o.verifyFailed(ctx, run,
				"This is a read-only verification run, but the worktree has changes: "+strings.Join(dirty, ", ")+". Revert all edits and finish again with your findings only.",
				false, "")
		}
	}
	if len(t.VerifyCmds) > 0 {
		v, err := o.verify(ctx, run, t)
		if err != nil {
			return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "verification could not run: " + err.Error()})
		}
		if !verifyPassed(v) {
			return o.verifyFailed(ctx, run, verifyFailures(v), v.Scope.Status == "failed", strings.Join(v.Scope.OutOfScope, ", "))
		}
	}
	if run.WorktreePath != "" {
		res, err := o.cmd(ctx, run, model.LinkCmdGitTeardown, model.GitTeardownPayload{
			Agent: run.AgentName, RepoDir: o.machineRepo(ctx, run.ProjectKey, run.Machine).RootPath,
			Branch: run.TaskBranch, WorktreePath: run.WorktreePath, RemoveUnmanaged: o.runnerMadeWorktree(ctx, run),
		}, nil)
		if err != nil {
			return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "read-only worktree teardown failed: " + err.Error()})
		}
		if !res.OK {
			switch res.ErrorCode {
			case "UNMERGED_BRANCH", "WORKTREE_DIRTY":
				return o.giveUp(ctx, run, Failure{Trigger: TriggerScope, Reason: "read-only verification run modified its branch or worktree: " + cmdError(res)}, o.history(ctx, t))
			case model.ErrCodeNotFound:
			default:
				_ = o.Store.Comment(ctx, run.ProjectKey, run.TaskKey, fmt.Sprintf("Dispatch run %d: read-only worktree cleanup warning: %s", run.ID, cmdError(res)))
			}
		}
	}
	return o.succeed(ctx, run, t, "read-only verification completed (no repository changes)")
}

// changedPaths lists staged, unstaged, untracked, and conflicted paths in run's worktree.
func (o *Orchestrator) changedPaths(ctx context.Context, run model.DispatchRun) ([]string, error) {
	var st struct {
		Staged, Unstaged []struct {
			Path     string `json:"path"`
			OrigPath string `json:"orig_path"`
		}
		Untracked, Conflicted []string
	}
	res, err := o.cmd(ctx, run, model.LinkCmdGitStatus, model.GitStatusPayload{Agent: run.AgentName, Dir: run.WorktreePath}, &st)
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, errors.New(cmdError(res))
	}
	seen := map[string]bool{}
	var files []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			files = append(files, p)
		}
	}
	for _, c := range append(st.Staged, st.Unstaged...) {
		add(c.Path)
		add(c.OrigPath)
	}
	for _, p := range append(st.Untracked, st.Conflicted...) {
		add(p)
	}
	return files, nil
}

// verified takes the step after verification: back to the worker, to a reviewer, or the merge.
func (o *Orchestrator) verified(ctx context.Context, run model.DispatchRun, t model.Task, v model.VerifyResult) (model.DispatchRun, error) {
	if !verifyPassed(v) {
		return o.verifyFailed(ctx, run, verifyFailures(v), v.Scope.Status == "failed", strings.Join(v.Scope.OutOfScope, ", "))
	}
	if needsReview(t) {
		return o.startReview(ctx, run, t)
	}
	return o.merge(ctx, run, t)
}

// checkpoint commits the worktree's changes; nothing to commit is fine.
func (o *Orchestrator) checkpoint(ctx context.Context, run model.DispatchRun, t model.Task, why string) error {
	if run.WorktreePath == "" {
		return nil
	}
	// The engine never adds blindly: commit exactly the paths the worktree has changed. It still
	// refuses secrets.
	files, err := o.changedPaths(ctx, run)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	res, err := o.cmd(ctx, run, model.LinkCmdGitCommit, model.GitCommitPayload{Agent: run.AgentName, WorktreeDir: run.WorktreePath,
		TaskKey: t.Key, TaskTitle: t.Title, Files: files, Message: fmt.Sprintf("%s: %s (dispatch run %d)", t.Key, why, run.ID)}, nil)
	if err != nil {
		return err
	}
	if !res.OK && res.ErrorCode != "NOTHING_TO_COMMIT" {
		return errors.New(cmdError(res))
	}
	return nil
}

func verifyPassed(v model.VerifyResult) bool {
	return v.Passed || v.Status == model.VerifyStatusNoChecks
}

// verifyFailures is what a worker needs of a failed verification.
func verifyFailures(v model.VerifyResult) string {
	var b strings.Builder
	for _, c := range v.Commands {
		if c.Status == "passed" {
			continue
		}
		fmt.Fprintf(&b, "$ %s  (exit %d, %s)\n%s\n", c.Cmd, c.ExitCode, c.Status, strings.TrimSpace(c.Excerpt))
	}
	if v.Scope.Status == "failed" || v.Scope.Status == "warned" {
		fmt.Fprintf(&b, "File scope %s (policy %s): %s %s\n", v.Scope.Status, v.Scope.Policy, v.Scope.Reason, strings.Join(v.Scope.OutOfScope, ", "))
	}
	return strings.TrimSpace(b.String())
}

func (o *Orchestrator) verify(ctx context.Context, run model.DispatchRun, t model.Task) (model.VerifyResult, error) {
	var v model.VerifyResult
	res, err := o.cmd(ctx, run, model.LinkCmdVerifyRun, model.VerifyRunPayload{Agent: run.AgentName, TaskKey: t.Key, Dir: run.WorktreePath,
		Commands: t.VerifyCmds, FileRefs: t.FileRefs, Policy: string(t.FileScopePolicy)}, &v)
	if err != nil {
		return v, err
	}
	if !res.OK {
		return v, errors.New(cmdError(res))
	}
	return v, nil
}

// verifyFailed sends the failure back to the worker while retries remain, else escalates.
func (o *Orchestrator) verifyFailed(ctx context.Context, run model.DispatchRun, excerpt string, scopeRejected bool, outOfScope string) (model.DispatchRun, error) {
	attempts := run.VerifyAttempts + 1
	run, err := o.transition(ctx, run, Transition{Set: model.DispatchRunPatch{VerifyAttempts: &attempts}})
	if err != nil {
		return run, err
	}
	if scopeRejected {
		return o.fail(ctx, run, Failure{Trigger: TriggerScope, Reason: "edited files outside the task's file_refs under a strict policy: " + outOfScope, Evidence: excerpt})
	}
	settings, err := o.Store.Settings(ctx, run.ProjectKey)
	if err != nil {
		return run, err
	}
	if attempts > settings.MaxVerifyRetries {
		return o.fail(ctx, run, Failure{Trigger: TriggerVerify, Reason: fmt.Sprintf("verification failed %d times", attempts), Evidence: excerpt})
	}
	msg := fmt.Sprintf("ptm verification failed (attempt %d of %d). Fix this in the same worktree, then finish again; do not merge or mark the task done yourself.\n\n%s",
		attempts, settings.MaxVerifyRetries+1, excerpt)
	if err := o.deliver(ctx, run, msg); err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerVerify, Reason: "could not deliver the verify failure: " + err.Error(), Evidence: excerpt})
	}
	return o.transition(ctx, run, Transition{To: stepRunning,
		Set: withNote(fmt.Sprintf("verify failed (%d/%d), sent back to the worker", attempts, settings.MaxVerifyRetries+1))})
}
