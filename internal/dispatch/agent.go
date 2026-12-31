package dispatch

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ptm/internal/model"
)

// requireAgentCaller ensures callerAgent is a live member of project's team and is not a
// dispatched worker (recursion depth max 1).
func (o *Orchestrator) requireAgentCaller(ctx context.Context, project, callerAgent string) error {
	callerAgent = strings.TrimSpace(callerAgent)
	if callerAgent == "" {
		return model.NewAppError(model.ErrCodeValidation, "agent is required to spawn or control dispatch runs",
			"Join the project team with ptm_team {action: \"join\"} and pass your agent name.")
	}
	isWorker, err := o.Store.IsDispatchedAgent(ctx, callerAgent)
	if err != nil {
		return err
	}
	if isWorker {
		return model.NewAppError(model.ErrCodeForbidden, "dispatched workers cannot spawn or control dispatch runs",
			"Recursion depth is capped at 1.")
	}
	agents, err := o.Store.Agents(ctx, project)
	if err != nil {
		return err
	}
	for _, a := range agents {
		if strings.EqualFold(a.Name, callerAgent) && !a.Stale {
			return nil
		}
	}
	return model.NewAppError(model.ErrCodeForbidden,
		fmt.Sprintf("agent %q is not active on project %s's team", callerAgent, project),
		"Join the project team with ptm_team {action: \"join\"} before calling ptm_dispatch.")
}

// notifyRequester sends a best-effort ptm wake notification to the calling user agent that
// spawned run. Consult/reviewer runs do not notify directly.
func (o *Orchestrator) notifyRequester(ctx context.Context, run model.DispatchRun, body string) {
	if run.RequestedByAgent == "" || run.Role == model.RoleConsult {
		return
	}
	_, _ = o.Store.NotifyAgent(ctx, run.ProjectKey, run.RequestedByAgent, run.TaskKey, body, true)
}

func runNotification(run model.DispatchRun, outcome, note string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Dispatch run %d (%s, %s/%s", run.ID, run.TaskKey, orDefault(run.Provider, "-"), orDefault(run.Model, "-"))
	if run.Effort != "" {
		fmt.Fprintf(&b, " %s", run.Effort)
	}
	fmt.Fprintf(&b, ", band %d) %s.", run.Band, outcome)
	if n := strings.TrimSpace(note); n != "" {
		fmt.Fprintf(&b, " %s", n)
	}
	if s := strings.TrimSpace(run.Summary); s != "" {
		fmt.Fprintf(&b, "\n\nSummary:\n%s", clip(s, 1200))
	}
	return b.String()
}

// PreviewForAgent previews how a task would route for an agent caller (using the tighter
// agent_approve_from_expense ceiling and skipping FILE_OVERLAP when readOnly is true).
func (o *Orchestrator) PreviewForAgent(ctx context.Context, callerAgent, project, task string, tg Target, readOnly bool) (model.DispatchPlanView, error) {
	if callerAgent = strings.TrimSpace(callerAgent); callerAgent != "" {
		isWorker, err := o.Store.IsDispatchedAgent(ctx, callerAgent)
		if err != nil {
			return model.DispatchPlanView{}, err
		}
		if isWorker {
			return model.DispatchPlanView{}, model.NewAppError(model.ErrCodeForbidden, "dispatched workers cannot preview or spawn dispatch runs",
				"Recursion depth is capped at 1.")
		}
	}
	t, err := o.Store.Task(ctx, project, task)
	if err != nil {
		return model.DispatchPlanView{}, err
	}
	plan, err := o.pinnedPlan(ctx, t, tg, routeOpts{explore: true, readOnly: readOnly, agentCaller: true})
	if err != nil {
		return model.DispatchPlanView{}, err
	}
	return planView(plan, readOnly), nil
}

func planView(p Plan, readOnly bool) model.DispatchPlanView {
	out := model.DispatchPlanView{
		TaskKey:       p.TaskKey,
		ExecutionMode: p.ExecutionMode,
		Band:          p.Band,
		NeedsApproval: p.NeedsApproval,
		Reasons:       p.Reasons,
		Deferred:      p.Deferred,
		DeferCode:     p.DeferCode,
		DeferReason:   p.DeferReason,
		ResumeAt:      p.ResumeAt,
		Overlaps:      p.Overlaps,
		ExploredFrom:  p.ExploredFrom,
		ReadOnly:      readOnly,
	}
	for _, c := range p.Candidates {
		out.Candidates = append(out.Candidates, model.DispatchCandidateView{
			Machine:       c.Machine,
			Adapter:       c.Adapter,
			Provider:      c.Profile.Provider,
			Model:         c.Profile.ModelSlug,
			Effort:        c.Profile.Effort,
			Band:          c.Profile.Band,
			ExpenseTier:   c.Profile.ExpenseTier,
			NeedsApproval: c.NeedsApproval,
		})
	}
	return out
}

// DispatchForAgent validates agent-specific limits and task eligibility, then starts a leaf
// task run on behalf of callerAgent.
func (o *Orchestrator) DispatchForAgent(ctx context.Context, callerAgent string, req Request) (model.DispatchRun, error) {
	if len(req.Script) > 0 {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeForbidden, "agents cannot start script dispatch runs",
			"Scripts are user-only.")
	}
	t, err := o.Store.Task(ctx, req.Project, req.Task)
	if err != nil {
		return model.DispatchRun{}, err
	}
	if err := o.requireAgentCaller(ctx, t.ProjectKey, callerAgent); err != nil {
		return model.DispatchRun{}, err
	}
	ctx, release := o.hold(ctx, t.ID)
	defer release()
	if t, err = o.Store.Task(ctx, t.ProjectKey, t.Key); err != nil {
		return model.DispatchRun{}, err
	}
	settings, err := o.Store.Settings(ctx, t.ProjectKey)
	if err != nil {
		return model.DispatchRun{}, err
	}
	if settings.DispatchPaused {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, "dispatch is paused for "+t.ProjectKey, "The user must unpause it in dispatch settings.")
	}
	if settings.AgentMaxActiveRuns == 0 || settings.AgentMaxSpawnsPerHour == 0 {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeForbidden, "agent spawning is disabled for "+t.ProjectKey,
			"The user can raise agent_max_active_runs and agent_max_spawns_per_hour in dispatch settings.")
	}
	if t.OwnerRole == model.OwnerUser {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeGuardrailUserTask, fmt.Sprintf("%s is a for:user task and cannot be dispatched", t.Key), "")
	}
	if !t.IsLeaf {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("%s has subtasks; only leaf tasks can be dispatched", t.Key), "")
	}
	switch t.Status {
	case model.StatusDone, model.StatusCancelled:
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s is %s", t.Key, t.Status), "")
	case model.StatusInProgress:
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s is already in progress", t.Key), "Wait for it, or release it first.")
	case model.StatusBlocked:
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s is blocked", t.Key), "")
	}
	if len(t.BlockingDeps) > 0 {
		var keys []string
		for _, d := range t.BlockingDeps {
			keys = append(keys, d.Key)
		}
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s is blocked by %s", t.Key, strings.Join(keys, ", ")), "")
	}
	if t.NeedsUpdate {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s needs_update before it can be dispatched", t.Key), "")
	}
	if active, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, true); err != nil {
		return model.DispatchRun{}, err
	} else if len(active) > 0 {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s already has dispatch run %d (%s)", t.Key, active[0].ID, active[0].State), "")
	}

	// Hard caps checked before routing/gating so a saturated agent cannot spam approval tasks.
	projectActive, err := o.Store.Runs(ctx, t.ProjectKey, "", true)
	if err != nil {
		return model.DispatchRun{}, err
	}
	callerActive := 0
	pendingApprovals := 0
	for _, r := range projectActive {
		if r.State == model.RunAwaitingApproval {
			pendingApprovals++
		}
		if strings.EqualFold(r.RequestedByAgent, callerAgent) {
			callerActive++
		}
	}
	if len(projectActive) >= settings.MaxParallelRuns {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict,
			fmt.Sprintf("project %s is at max_parallel_runs (%d/%d)", t.ProjectKey, len(projectActive), settings.MaxParallelRuns),
			"Wait for an active run to finish.")
	}
	if callerActive >= settings.AgentMaxActiveRuns {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict,
			fmt.Sprintf("agent %s is at agent_max_active_runs (%d/%d)", callerAgent, callerActive, settings.AgentMaxActiveRuns),
			"Wait for a run you spawned to finish, or cancel one.")
	}
	spawns, oldest, err := o.Store.AgentSpawnsSince(ctx, t.ProjectKey, o.now().Add(-time.Hour).Format(time.RFC3339Nano))
	if err != nil {
		return model.DispatchRun{}, err
	}
	if spawns >= settings.AgentMaxSpawnsPerHour {
		msg := fmt.Sprintf("project %s reached agent_max_spawns_per_hour (%d/%d)", t.ProjectKey, spawns, settings.AgentMaxSpawnsPerHour)
		if oldest != "" {
			if ot, perr := time.Parse(time.RFC3339Nano, oldest); perr == nil {
				msg += " (next slot at " + ot.Add(time.Hour).UTC().Format(time.RFC3339) + ")"
			}
		}
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, msg, "Wait for an older spawn to age out of the 1-hour window.")
	}

	plan, err := o.pinnedPlan(ctx, t, req.Target, routeOpts{explore: true, readOnly: req.ReadOnly, agentCaller: true})
	if err != nil {
		return model.DispatchRun{}, err
	}
	if plan.Deferred {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("cannot dispatch %s now (%s): %s", t.Key, plan.DeferCode, plan.DeferReason), "")
	}
	so := startOpts{parentBranch: req.ParentBranch, requestedByAgent: callerAgent, readOnly: req.ReadOnly, asyncLaunch: req.AsyncLaunch}
	if _, gated, _, err := o.evaluateStart(ctx, t, plan, plan.Candidates[0], so, callerAgent, req.ReadOnly); err != nil {
		return model.DispatchRun{}, err
	} else if gated {
		if settings.AgentMaxPendingApprovals == 0 {
			return model.DispatchRun{}, model.NewAppError(model.ErrCodeForbidden, "this run needs user approval, and agent_max_pending_approvals is 0",
				"Pick an autonomous model below effective_approve_from_expense, or ask the user to start it.")
		}
		if pendingApprovals >= settings.AgentMaxPendingApprovals {
			return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict,
				fmt.Sprintf("project %s is at agent_max_pending_approvals (%d/%d)", t.ProjectKey, pendingApprovals, settings.AgentMaxPendingApprovals),
				"Wait for the user to answer pending approvals, or pick an autonomous model.")
		}
	}
	return o.start(ctx, t, plan, plan.Candidates[0], so)
}

// CancelForAgent stops an active run spawned by callerAgent without self-notifying.
func (o *Orchestrator) CancelForAgent(ctx context.Context, callerAgent string, runID int64, reason string) (model.DispatchRun, error) {
	run, err := o.Store.Run(ctx, runID)
	if err != nil {
		return model.DispatchRun{}, err
	}
	if err := o.requireAgentCaller(ctx, run.ProjectKey, callerAgent); err != nil {
		return model.DispatchRun{}, err
	}
	if !strings.EqualFold(run.RequestedByAgent, callerAgent) {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeForbidden, fmt.Sprintf("dispatch run %d was not spawned by agent %q", run.ID, callerAgent),
			"Agents can only control runs they spawned.")
	}
	return o.cancel(ctx, runID, reason, callerAgent)
}

// RetryForAgent starts a failed or cancelled run spawned by callerAgent again, refusing to
// bypass any open for:user blocking decision.
func (o *Orchestrator) RetryForAgent(ctx context.Context, callerAgent string, runID int64, tg Target, asyncLaunch bool) (model.DispatchRun, error) {
	run, err := o.Store.Run(ctx, runID)
	if err != nil {
		return model.DispatchRun{}, err
	}
	if err := o.requireAgentCaller(ctx, run.ProjectKey, callerAgent); err != nil {
		return model.DispatchRun{}, err
	}
	if !strings.EqualFold(run.RequestedByAgent, callerAgent) {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeForbidden, fmt.Sprintf("dispatch run %d was not spawned by agent %q", run.ID, callerAgent),
			"Agents can only control runs they spawned.")
	}
	if run.State != model.RunFailed && run.State != model.RunCancelled {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("dispatch run %d is %s: only a failed or cancelled run can be retried", run.ID, run.State), "")
	}
	if run.ExecutionMode == model.ExecScript {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeForbidden, "agents cannot retry script dispatch runs", "Scripts are user-only.")
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return model.DispatchRun{}, err
	}
	for _, b := range t.BlockingDeps {
		if b.OwnerRole == model.OwnerUser {
			return model.DispatchRun{}, model.NewAppError(model.ErrCodeGuardrailUserTask,
				fmt.Sprintf("%s is blocked by for:user decision %s", t.Key, b.Key),
				"Ask the user to resolve it before retrying.")
		}
	}
	if tg == (Target{}) {
		if tg, err = o.retryTarget(ctx, run); err != nil {
			return model.DispatchRun{}, err
		}
	}
	return o.DispatchForAgent(ctx, callerAgent, Request{
		Project:      run.ProjectKey,
		Task:         run.TaskKey,
		ParentBranch: run.ParentBranch,
		Target:       tg,
		ReadOnly:     run.Meta.ReadOnly,
		AsyncLaunch:  asyncLaunch,
	})
}

// RedirectForAgent replaces an active worker run spawned by callerAgent with one in another
// band or on another model, enforcing agent approval limits and preserving read_only.
func (o *Orchestrator) RedirectForAgent(ctx context.Context, callerAgent string, runID int64, tg Target, reason string, asyncLaunch bool) (model.DispatchRun, error) {
	ctx, run, release, err := o.enter(ctx, runID)
	defer release()
	if err != nil {
		return run, err
	}
	if err := o.requireAgentCaller(ctx, run.ProjectKey, callerAgent); err != nil {
		return run, err
	}
	if !strings.EqualFold(run.RequestedByAgent, callerAgent) {
		return run, model.NewAppError(model.ErrCodeForbidden, fmt.Sprintf("dispatch run %d was not spawned by agent %q", run.ID, callerAgent),
			"Agents can only control runs they spawned.")
	}
	if model.RunStateTerminal(run.State) {
		return run, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("dispatch run %d is already %s", run.ID, run.State), "Retry it instead.")
	}
	if run.Role == model.RoleConsult || run.ExecutionMode == model.ExecScript {
		return run, model.NewAppError(model.ErrCodeConflict, "only a worker run on a model can be redirected", "Cancel it instead.")
	}
	if tg.Band == 0 && !tg.pinsModel() {
		return run, model.NewAppError(model.ErrCodeValidation, "redirect needs a band, or a provider and model", "")
	}
	settings, err := o.Store.Settings(ctx, run.ProjectKey)
	if err != nil {
		return run, err
	}
	if settings.DispatchPaused {
		return run, model.NewAppError(model.ErrCodeConflict, "dispatch is paused for "+run.ProjectKey, "The user must unpause it in dispatch settings.")
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	ro := routeOpts{readOnly: run.Meta.ReadOnly, agentCaller: true}
	if run.WorktreePath != "" {
		ro.machine = run.Machine
	}
	plan, err := o.pinnedPlan(ctx, t, tg, ro)
	if err != nil {
		return run, err
	}
	if plan.Deferred {
		return run, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("cannot redirect run %d (%s): %s", run.ID, plan.DeferCode, plan.DeferReason), "")
	}
	c := plan.Candidates[0]
	so := startOpts{role: model.RoleWorker, requestedByAgent: callerAgent, readOnly: run.Meta.ReadOnly, asyncLaunch: asyncLaunch}
	if run.State == model.RunAwaitingApproval {
		so.parentBranch = run.ParentBranch
	} else {
		so.move = model.MoveResume
	}
	if _, gated, _, err := o.evaluateStart(ctx, t, plan, c, so, callerAgent, run.Meta.ReadOnly); err != nil {
		return run, err
	} else if gated {
		if settings.AgentMaxPendingApprovals == 0 {
			return run, model.NewAppError(model.ErrCodeForbidden, "this redirect needs user approval, and agent_max_pending_approvals is 0",
				"Pick an autonomous model below effective_approve_from_expense.")
		}
		if run.State != model.RunAwaitingApproval {
			active, err := o.Store.Runs(ctx, run.ProjectKey, "", true)
			if err != nil {
				return run, err
			}
			pending := 0
			for _, r := range active {
				if r.State == model.RunAwaitingApproval {
					pending++
				}
			}
			if pending >= settings.AgentMaxPendingApprovals {
				return run, model.NewAppError(model.ErrCodeConflict,
					fmt.Sprintf("project %s is at agent_max_pending_approvals (%d/%d)", run.ProjectKey, pending, settings.AgentMaxPendingApprovals),
					"Wait for the user to answer pending approvals, or pick an autonomous model.")
			}
		}
	}
	note := fmt.Sprintf("redirected by agent %s to %s/%s band %d", callerAgent, c.Profile.Provider, c.Profile.ModelSlug, plan.Band)
	if r := strings.TrimSpace(reason); r != "" {
		note += ": " + r
	}
	if run.State == model.RunAwaitingApproval {
		run, err = o.transition(ctx, run, Transition{To: stepCancelled, Set: model.DispatchRunPatch{StatusNote: &note, ErrorCode: ptr("")}})
		if err != nil {
			return run, err
		}
		return o.start(ctx, t, plan, c, so)
	}
	run = o.stop(ctx, run, t, model.StopRedirect, "WIP before redirect")
	holder := o.holder(ctx, t, run)
	run, err = o.transition(ctx, run, Transition{To: stepCancelled, Set: model.DispatchRunPatch{StatusNote: &note}})
	if err != nil {
		return run, err
	}
	so.prev, so.releaseAgent = &run, holder
	next, err := o.start(ctx, t, plan, c, so)
	if err != nil {
		_ = o.Store.Release(ctx, run.ProjectKey, run.TaskKey, holder, "redirect failed")
		return run, fmt.Errorf("redirect run %d: %w", run.ID, err)
	}
	return next, nil
}
