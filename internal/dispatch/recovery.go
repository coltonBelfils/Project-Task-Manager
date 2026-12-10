package dispatch

import (
	"context"
	"fmt"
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

// RateLimited handles a run stopped by a provider's rate or quota limit (spec §5.6). It is not
// an escalation and does not count against max_escalations: the work so far is checkpointed,
// the run's quota pool cools down until resumeAt ("" = the store's default), and a successor
// takes over in the same band, on the same machine, branch and worktree, from another pool
// (failover_from_run_id). Every switch counts against max_failovers. When every candidate's
// pool is cooling, the run waits in paused_rate_limit and Tick resumes it.
func (o *Orchestrator) RateLimited(ctx context.Context, runID int64, note, resumeAt string) (model.DispatchRun, error) {
	run, err := o.Store.Run(ctx, runID)
	if err != nil || model.RunStateTerminal(run.State) {
		return run, err
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	note = orDefault(note, "rate limited")
	if run.Provider != "" {
		if err := o.Store.CoolPool(ctx, model.QuotaPool(run.Provider, run.Model), note, resumeAt); err != nil {
			return run, err
		}
	}
	if run.ThreadID != "" { // a T3 thread may resume by itself later: stop it editing the worktree
		_, _ = o.cmd(ctx, run, model.LinkCmdRunnerCancel, model.RunnerCancelPayload{Handle: handle(run)}, nil)
	}
	if run.Role == model.RoleConsult {
		o.finishFailed(ctx, run, "rate limited: "+note)
		if run.ParentRunID == nil {
			return run, nil
		}
		failed, err := o.Store.Run(ctx, *run.ParentRunID)
		if err != nil {
			return run, err
		}
		settings, err := o.Store.Settings(ctx, t.ProjectKey)
		if err != nil {
			return run, err
		}
		return o.consult(ctx, failed, t, settings, Failure{Trigger: TriggerVerify, Reason: "consult rate limited"})
	}
	if run.WorktreePath != "" {
		_ = o.checkpoint(ctx, run, t, "WIP before rate-limit failover")
	}
	run, err = o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunFailingOver), ErrorCode: ptr("RATE_LIMITED"),
		StatusNote: ptr("rate limited: " + note)})
	if err != nil {
		return run, err
	}
	return o.failover(ctx, run, t)
}

// failover moves a rate-limited or paused run to a candidate whose pool is available.
func (o *Orchestrator) failover(ctx context.Context, run model.DispatchRun, t model.Task) (model.DispatchRun, error) {
	settings, err := o.Store.Settings(ctx, t.ProjectKey)
	if err != nil {
		return run, err
	}
	runs, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, false)
	if err != nil {
		return run, err
	}
	switches := 0
	for _, r := range runs {
		if r.Move == model.MoveFailover {
			switches++
		}
	}
	plan, err := o.route(ctx, t, routeOpts{band: run.Band, machine: run.Machine, script: run.ExecutionMode == model.ExecScript})
	if err != nil {
		return run, err
	}
	if plan.Deferred {
		if plan.DeferCode == DeferAllCooling {
			if run.State == model.RunPausedRateLimit {
				return run, nil // still cooling
			}
			until := orDefault(plan.ResumeAt, "the earliest cooldown ends")
			return o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunPausedRateLimit),
				StatusNote: ptr("every band " + itoa(int64(run.Band)) + " candidate is rate limited; resumes after " + until)})
		}
		return o.giveUp(ctx, run, Failure{Trigger: "rate_limited", Reason: "no candidate to fail over to: " + plan.DeferReason}, o.history(ctx, t))
	}
	c := plan.Candidates[0]
	move := model.MoveFailover
	if c.Profile.Provider == run.Provider && c.Profile.ModelSlug == run.Model && c.Profile.Effort == run.Effort {
		move = model.MoveResume // the same model again once its cooldown ended: not a switch
	} else if switches >= settings.MaxFailovers {
		return o.giveUp(ctx, run, Failure{Trigger: "max_failovers",
			Reason: fmt.Sprintf("rate limits forced %d provider switches (max_failovers %d)", switches, settings.MaxFailovers)}, o.history(ctx, t))
	}
	holder := o.holder(ctx, t, run)
	o.finishFailed(ctx, run, orDefault(run.StatusNote, "rate limited")+"; continued by a "+move+" run")
	next, err := o.start(ctx, t, plan, c, startOpts{prev: &run, role: model.RoleWorker, move: move, failover: true, releaseAgent: holder})
	if err != nil {
		return o.giveUp(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not start the " + move + " run: " + err.Error()}, o.history(ctx, t))
	}
	return next, nil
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
		case r.State == model.RunPausedRateLimit:
			var t model.Task
			if t, err = o.Store.Task(ctx, r.ProjectKey, r.TaskKey); err == nil {
				_, err = o.failover(ctx, r, t)
			}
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
