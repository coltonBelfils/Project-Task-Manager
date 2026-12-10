package dispatch

import (
	"context"
	"strconv"
	"strings"

	"ptm/internal/model"
)

// IsRateLimitError reports whether a runner error is a provider rate or quota limit.
func IsRateLimitError(code, msg string) bool {
	s := strings.ToLower(code + " " + msg)
	for _, k := range []string{"rate_limit", "rate limit", "quota_exceeded", "quota", "429", "concurrency_limit", "too many requests"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// RateLimited handles a run stopped by a provider limit. (Failover lands in PTM-366.)
func (o *Orchestrator) RateLimited(ctx context.Context, runID int64, note, resumeAt string) (model.DispatchRun, error) {
	run, err := o.Store.Run(ctx, runID)
	if err != nil || model.RunStateTerminal(run.State) {
		return run, err
	}
	return o.giveUp(ctx, run, Failure{Trigger: "rate_limited", Reason: note}, "")
}

// Tick advances runs that wait on the user or on time: approved runs launch, rejected ones are
// cancelled, and merges waiting for their turn retry.
func (o *Orchestrator) Tick(ctx context.Context) error {
	runs, err := o.Store.Runs(ctx, "", "", true)
	if err != nil {
		return err
	}
	var errs []string
	for _, r := range runs {
		var err error
		switch {
		case r.State == model.RunAwaitingApproval:
			err = o.checkApproval(ctx, r)
		case r.State == model.RunMerging && r.ErrorCode == ErrCodeMergeQueued:
			var t model.Task
			if t, err = o.Store.Task(ctx, r.ProjectKey, r.TaskKey); err == nil {
				_, err = o.merge(ctx, r, t)
			}
		}
		if err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return model.NewAppError(model.ErrCodeGeneral, "dispatch tick: "+strings.Join(errs, "; "), "")
	}
	return nil
}

// checkApproval launches a run once the user resolved its approval, and cancels it if they
// cancelled the decision.
func (o *Orchestrator) checkApproval(ctx context.Context, run model.DispatchRun) error {
	if run.ApprovalTaskKey == "" {
		return nil
	}
	at, err := o.Store.Task(ctx, run.ProjectKey, run.ApprovalTaskKey)
	if err != nil {
		return err
	}
	switch at.Status {
	case model.StatusCancelled:
		_, err := o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled),
			StatusNote: ptr("the user rejected the run (" + at.Key + " cancelled)")})
		return err
	case model.StatusDone:
		_, err := o.Approved(ctx, run.ID)
		return err
	}
	return nil
}

// Approved launches a run whose approval the user gave.
func (o *Orchestrator) Approved(ctx context.Context, runID int64) (model.DispatchRun, error) {
	run, err := o.Store.Run(ctx, runID)
	if err != nil {
		return run, err
	}
	if run.State != model.RunAwaitingApproval {
		return run, nil
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	// The store refuses to leave awaiting_approval until the user resolved the approval task.
	run, err = o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunQueued), ExpectState: model.RunAwaitingApproval})
	if err != nil {
		return run, err
	}
	var prev *model.DispatchRun
	for _, id := range []*int64{run.FailoverFromRunID, run.ParentRunID} {
		if id != nil {
			if p, err := o.Store.Run(ctx, *id); err == nil {
				prev = &p
				break
			}
		}
	}
	if run.Role != model.RoleConsult {
		if prev != nil && prev.AgentName != run.AgentName {
			_ = o.Store.Release(ctx, t.ProjectKey, t.Key, prev.AgentName, "handed to dispatch run "+itoa(run.ID))
		}
		if err := o.Store.Claim(ctx, t.ProjectKey, t.Key, run.AgentName, run.Machine); err != nil {
			return o.giveUp(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not claim the task: " + err.Error()}, "")
		}
	}
	return o.launch(ctx, run, t, prev)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// handoff tells a failover or resumed run where the work stands.
func (o *Orchestrator) handoff(ctx context.Context, run, prev model.DispatchRun) string {
	return "## Continue earlier work\nRun " + itoa(prev.ID) + " (" + prev.Provider + "/" + prev.Model +
		") stopped before finishing (" + orDefault(prev.StatusNote, "interrupted") + "). Its work is committed on branch " +
		run.TaskBranch + " in this worktree. Review what is there (git log and git diff against " + run.ParentBranch +
		") and finish the task."
}
