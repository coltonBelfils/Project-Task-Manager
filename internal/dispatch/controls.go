package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"ptm/internal/model"
)

// The user's controls over dispatch (PTM-397), reached from the web UI and CLI through
// dispatch_requests: a plan preview, cancel, retry and redirect. Each is the user's own
// decision, so none of them is gated again.

// Target pins routing to a band, a model, or both. The zero Target lets the router choose.
type Target struct {
	Band     int // 1..9: route in exactly this band
	Provider string
	Model    string
	Effort   string // with Provider and Model: also this effort; "" = any
}

func (tg Target) pinsModel() bool { return tg.Provider != "" && tg.Model != "" }

func (tg Target) matches(p model.ModelProfile) bool {
	return strings.EqualFold(tg.Provider, p.Provider) && strings.EqualFold(tg.Model, p.ModelSlug) &&
		(tg.Effort == "" || strings.EqualFold(tg.Effort, p.Effort))
}

// DeferNoMatch: the pinned model is not a usable candidate.
const DeferNoMatch = "NO_MATCHING_CANDIDATE"

// pinnedPlan routes t, keeping to tg. A pinned model with no band routes in the band its
// profile sits in.
func (o *Orchestrator) pinnedPlan(ctx context.Context, t model.Task, tg Target, ro routeOpts) (Plan, error) {
	if tg.Band != 0 {
		if !model.ValidBand(tg.Band, false) {
			return Plan{}, model.NewAppError(model.ErrCodeValidation, "band must be between 1 and 9", "")
		}
		ro.band = tg.Band
	}
	if tg.pinsModel() && ro.band == 0 && !ro.script {
		profiles, err := o.Store.Profiles(ctx, t.ProjectKey)
		if err != nil {
			return Plan{}, err
		}
		for _, p := range profiles {
			if tg.matches(p) {
				ro.band = p.Band
				break
			}
		}
		if ro.band == 0 {
			return Plan{}, model.NewAppError(model.ErrCodeNotFound,
				fmt.Sprintf("no model profile for %s/%s %s", tg.Provider, tg.Model, tg.Effort), "Pick a model from GET /api/v1/dispatch/models.")
		}
	}
	plan, err := o.route(ctx, t, ro)
	if err != nil || plan.Deferred || !tg.pinsModel() {
		return plan, err
	}
	var keep []Candidate
	for _, c := range plan.Candidates {
		if tg.matches(c.Profile) {
			keep = append(keep, c)
		}
	}
	if len(keep) == 0 {
		return plan.deferWith(DeferNoMatch, fmt.Sprintf("%s/%s is not usable in band %d now (disabled, cooling, excluded, or on no online machine)",
			tg.Provider, tg.Model, plan.Band)), nil
	}
	plan.Candidates = keep
	plan.NeedsApproval = keep[0].NeedsApproval
	return plan, nil
}

// Preview is the plan Dispatch would follow for a task now, without starting anything: the
// dispatch API's dry run (spec §5.8).
func (o *Orchestrator) Preview(ctx context.Context, project, task string, tg Target, script bool) (Plan, error) {
	return o.PreviewWithOpts(ctx, project, task, tg, script, false)
}

// PreviewWithOpts is Preview with optional read-only verification routing (skips file-overlap
// checks for runs that make no repository edits).
func (o *Orchestrator) PreviewWithOpts(ctx context.Context, project, task string, tg Target, script, readOnly bool) (Plan, error) {
	if script && readOnly {
		return Plan{}, model.NewAppError(model.ErrCodeValidation, "read_only cannot be combined with script", "")
	}
	t, err := o.Store.Task(ctx, project, task)
	if err != nil {
		return Plan{}, err
	}
	return o.pinnedPlan(ctx, t, tg, routeOpts{script: script, explore: true, readOnly: readOnly})
}

// Cancel stops an active run at the user's request: a launched worker is stopped (runner.cancel)
// and its work so far committed on the task branch, the task goes back to todo, and a run that
// waited for approval drops its approval decision.
func (o *Orchestrator) Cancel(ctx context.Context, runID int64, reason string) (model.DispatchRun, error) {
	return o.cancel(ctx, runID, reason, "")
}

func (o *Orchestrator) cancel(ctx context.Context, runID int64, reason, byAgent string) (model.DispatchRun, error) {
	ctx, run, leave, err := o.enter(ctx, runID)
	defer leave()
	if err != nil {
		return run, err
	}
	if byAgent != "" && !strings.EqualFold(run.RequestedByAgent, byAgent) {
		return run, model.NewAppError(model.ErrCodeForbidden, fmt.Sprintf("dispatch run %d was not spawned by agent %q", run.ID, byAgent),
			"Agents can only control runs they spawned.")
	}
	if model.RunStateTerminal(run.State) {
		return run, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("dispatch run %d is already %s", run.ID, run.State), "")
	}
	note := "cancelled by the user"
	if byAgent != "" {
		note = "cancelled by agent " + byAgent
	}
	if r := strings.TrimSpace(reason); r != "" {
		note += ": " + r
	}
	cancelled := Transition{To: stepCancelled, Set: model.DispatchRunPatch{StatusNote: &note, ErrorCode: ptr("")}}
	if run.State == model.RunAwaitingApproval {
		if run, err = o.transition(ctx, run, cancelled); err != nil {
			return run, err
		}
		if run.Role == model.RoleConsult { // as below: the failed worker still waits on it
			_, err = o.withoutAdvice(ctx, run, Failure{Trigger: TriggerVerify, Reason: "the consult was " + note})
		} else if byAgent == "" {
			o.notifyRequester(ctx, run, fmt.Sprintf("Dispatch run %d (%s) was %s.", run.ID, run.TaskKey, note))
		}
		return run, err
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	run = o.stop(ctx, run, t, model.StopUser, "WIP before cancel")
	if run.Role == model.RoleConsult {
		// The task stays with the failed worker: escalation moves on without the advice.
		if run, err = o.transition(ctx, run, cancelled); err != nil {
			return run, err
		}
		if _, err := o.withoutAdvice(ctx, run, Failure{Trigger: TriggerVerify, Reason: "the consult was " + note}); err != nil {
			return run, err
		}
		return run, nil
	}
	holder := o.holder(ctx, t, run)
	if run, err = o.transition(ctx, run, cancelled); err != nil {
		return run, err
	}
	_ = o.Store.Release(ctx, run.ProjectKey, run.TaskKey, holder, "dispatch run "+itoa(run.ID)+" "+note)
	if run.AgentName != holder {
		_ = o.Store.Release(ctx, run.ProjectKey, "", run.AgentName, "")
	}
	if byAgent == "" {
		o.notifyRequester(ctx, run, fmt.Sprintf("Dispatch run %d (%s) was %s.", run.ID, run.TaskKey, note))
	}
	return run, nil
}

// stop halts a launched worker, telling it why (reason, a model.Stop* value), and commits what
// it has done; it reports trouble on the run rather than failing, since the run ends either way.
func (o *Orchestrator) stop(ctx context.Context, run model.DispatchRun, t model.Task, reason, why string) model.DispatchRun {
	if run.ThreadID != "" {
		if res, err := o.cmd(ctx, run, model.LinkCmdRunnerCancel, model.RunnerCancelPayload{Handle: handle(run), Reason: reason}, nil); err != nil || !res.OK {
			msg := ""
			if err != nil {
				msg = err.Error()
			} else {
				msg = cmdError(res)
			}
			_ = o.Store.Comment(ctx, run.ProjectKey, run.TaskKey, fmt.Sprintf("Dispatch run %d: could not stop the worker (%s); stop it in its thread %s.",
				run.ID, msg, orDefault(run.ThreadURL, run.ThreadID)))
		}
	}
	if run.WorktreePath != "" && run.Role != model.RoleConsult && !run.Meta.ReadOnly {
		var err error
		if run, err = o.saveWork(ctx, run, t, why); err != nil {
			_ = o.Store.Comment(ctx, run.ProjectKey, run.TaskKey, fmt.Sprintf("Dispatch run %d: could not commit its work before stopping: %s", run.ID, err))
		}
	}
	return run
}

// Retry starts a failed or cancelled run's task again, as a new first attempt on the same
// parent branch (the task branch, and any work committed on it, is reused). The retry is the
// user's answer to the "how should it continue?" decision a failed run raised, so that decision
// is resolved first; otherwise it would keep the task blocked. A zero tg keeps the failed run's
// model and effort (or its band, if that model has no profile any more).
func (o *Orchestrator) Retry(ctx context.Context, runID int64, tg Target) (model.DispatchRun, error) {
	ctx, run, release, err := o.enter(ctx, runID)
	defer release()
	if err != nil {
		return run, err
	}
	if run.State != model.RunFailed && run.State != model.RunCancelled {
		return run, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("dispatch run %d is %s: only a failed or cancelled run can be retried", run.ID, run.State), "")
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	runs, err := o.Store.Runs(ctx, run.ProjectKey, run.TaskKey, false)
	if err != nil {
		return run, err
	}
	for _, b := range t.BlockingDeps {
		if b.Inherited || !slices.ContainsFunc(runs, func(r model.DispatchRun) bool { return r.GiveUpTaskKey == b.Key }) {
			continue
		}
		if err := o.Store.Answer(ctx, run.ProjectKey, b.Key, fmt.Sprintf("Dispatch it again: the user retried run %d.", run.ID)); err != nil {
			return run, fmt.Errorf("answer %s: %w", b.Key, err)
		}
	}
	req := Request{Project: run.ProjectKey, Task: run.TaskKey, ParentBranch: run.ParentBranch, Target: tg}
	if run.ExecutionMode == model.ExecScript {
		req.Script = scriptCommand(run)
	} else if tg == (Target{}) {
		if req.Target, err = o.retryTarget(ctx, run); err != nil {
			return run, err
		}
	}
	return o.Dispatch(ctx, req)
}

// retryTarget pins a retry to the run's model and effort, or to its band when that model has
// no profile any more.
func (o *Orchestrator) retryTarget(ctx context.Context, run model.DispatchRun) (Target, error) {
	if run.Provider == "" || run.Model == "" {
		if model.ValidBand(run.Band, false) {
			return Target{Band: run.Band}, nil
		}
		return Target{}, nil
	}
	tg := Target{Provider: run.Provider, Model: run.Model, Effort: run.Effort}
	profiles, err := o.Store.Profiles(ctx, run.ProjectKey)
	if err != nil {
		return Target{}, err
	}
	for _, p := range profiles {
		if tg.matches(p) {
			return tg, nil
		}
	}
	if model.ValidBand(run.Band, false) {
		return Target{Band: run.Band}, nil
	}
	return Target{}, nil
}

// Redirect replaces an active run with one in another band or on another model, on the same
// machine, branch and worktree, so the work so far carries over (move resume).
func (o *Orchestrator) Redirect(ctx context.Context, runID int64, tg Target, reason string) (model.DispatchRun, error) {
	ctx, run, release, err := o.enter(ctx, runID)
	defer release()
	if err != nil {
		return run, err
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
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	ro := routeOpts{}
	if run.WorktreePath != "" {
		ro.machine = run.Machine // never fork committed but unpushed work onto another machine
	}
	plan, err := o.pinnedPlan(ctx, t, tg, ro)
	if err != nil {
		return run, err
	}
	if plan.Deferred {
		return run, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("cannot redirect run %d (%s): %s", run.ID, plan.DeferCode, plan.DeferReason), "")
	}
	if run.State == model.RunAwaitingApproval {
		if _, err := o.Cancel(ctx, run.ID, "redirected"); err != nil {
			return run, err
		}
		return o.Dispatch(ctx, Request{Project: run.ProjectKey, Task: run.TaskKey, ParentBranch: run.ParentBranch, Target: tg})
	}
	run = o.stop(ctx, run, t, model.StopRedirect, "WIP before redirect")
	holder := o.holder(ctx, t, run)
	c := plan.Candidates[0]
	note := fmt.Sprintf("redirected by the user to %s/%s band %d", c.Profile.Provider, c.Profile.ModelSlug, plan.Band)
	if r := strings.TrimSpace(reason); r != "" {
		note += ": " + r
	}
	run, err = o.transition(ctx, run, Transition{To: stepCancelled, Set: model.DispatchRunPatch{StatusNote: &note}})
	if err != nil {
		return run, err
	}
	next, err := o.start(ctx, t, plan, c, startOpts{prev: &run, role: model.RoleWorker, move: model.MoveResume, releaseAgent: holder})
	if err != nil {
		_ = o.Store.Release(ctx, run.ProjectKey, run.TaskKey, holder, "redirect failed")
		return run, fmt.Errorf("redirect run %d: %w", run.ID, err)
	}
	return next, nil
}

// scriptCommand is a script run's argv.
func scriptCommand(run model.DispatchRun) []string {
	var opts struct {
		Command []string `json:"command"`
	}
	_ = json.Unmarshal(run.Options, &opts)
	return opts.Command
}
