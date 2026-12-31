package dispatch

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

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

// IsTooLargeError reports whether a runner error says one request exceeded the model's size or
// tokens-per-minute cap (HTTP 413, request_too_large): waiting does not help, another model does.
func IsTooLargeError(code, msg string) bool {
	s := strings.ToLower(code + " " + msg)
	for _, k := range []string{"request_too_large", "request too large", "413", "context_length_exceeded"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// IsDailyLimitError reports whether a rate-limit note is about a daily (or longer) quota rather
// than a per-minute one, so a cooldown without a reset hint lasts until the quota resets.
func IsDailyLimitError(msg string) bool {
	s := strings.ToLower(msg)
	for _, k := range []string{"quota_exceeded", "per day", "daily", "rpd", "tpd", "requests per day", "tokens per day"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// ErrCodeTooLarge marks a run whose packet overflowed its model's cap; failover excludes that
// model for the task instead of cooling its pool.
const ErrCodeTooLarge = "REQUEST_TOO_LARGE"

// ErrCodeProviderError marks a run stopped by a provider-side API error (a 4xx other than
// 429/413, a 5xx, a network or response failure): failover excludes that model for the task,
// and its pool cools for ProviderErrorCooldown.
const ErrCodeProviderError = "PROVIDER_ERROR"

// MaxConsultTries caps the diagnosis consults one failed run gets when they fail themselves; its
// escalation then goes on without advice.
const MaxConsultTries = 3

// StuckAfter is how long a run may stay between two steps (escalating with no consult going, or
// failing over) before Tick takes the next step itself.
const StuckAfter = 2 * time.Minute

// ProviderErrorCooldown is how long a provider-side API error cools the run's pool: long enough
// that other tasks skip a broken provider for a while, short enough that a blip costs little.
const ProviderErrorCooldown = 10 * time.Minute

// providerErrorCategories are the APIError categories (internal/link/runner/openai_errors.go)
// that say the provider or the adapter failed, not that the model could not do the task.
var providerErrorCategories = []string{"bad_request", "server_error", "overloaded", "model_not_found",
	"auth_error", "network_error", "bad_response", "timeout", "provider_error", "billing_error"}

// IsProviderAPIError reports whether a stopped API worker's error is a provider-side failure as
// the OpenAI-compatible runner words it ("bad_request (HTTP 400): ..."). Such an error says
// nothing about the task's difficulty: the run moves laterally to another provider in its band
// rather than escalating.
func IsProviderAPIError(msg string) bool {
	s := strings.ToLower(strings.TrimSpace(msg))
	for _, c := range providerErrorCategories {
		if rest, ok := strings.CutPrefix(s, c); ok && (rest == "" || strings.HasPrefix(rest, " (http") || strings.HasPrefix(rest, ":")) {
			return true
		}
	}
	return false
}

// cooldownEnd is when a rate-limited run's pool may be used again: the provider's hint when it
// gave one, else for a daily limit the next reset boundary of the profile's quota envelope,
// else "" (the store's default cooldown).
func (o *Orchestrator) cooldownEnd(ctx context.Context, run model.DispatchRun, note, resumeAt string) string {
	if strings.TrimSpace(resumeAt) != "" || !IsDailyLimitError(note) {
		return resumeAt
	}
	profiles, err := o.Store.Profiles(ctx, run.ProjectKey)
	if err != nil {
		return resumeAt
	}
	for _, p := range profiles {
		if !strings.EqualFold(p.Provider, run.Provider) || !strings.EqualFold(p.ModelSlug, run.Model) {
			continue
		}
		if q, ok := model.QuotaOf(p.Capabilities); ok {
			return q.NextReset(o.now()).Format(time.RFC3339)
		}
	}
	return resumeAt
}

// RateLimited handles a run stopped by a provider's rate or quota limit (spec §5.6). It is not
// an escalation and does not count against max_escalations: the work so far is checkpointed,
// the run's quota pool cools down until resumeAt ("" = the store's default), and a successor
// takes over in the same band, on the same machine, branch and worktree, from another pool
// (failover_from_run_id). Every switch counts against max_failovers. When every candidate's
// pool is cooling, the run waits in paused_rate_limit and Tick resumes it. A run whose work is
// already being checked or merged goes on: only the pool cools.
func (o *Orchestrator) RateLimited(ctx context.Context, runID int64, note, resumeAt string) (model.DispatchRun, error) {
	return o.moveOver(ctx, runID, note, resumeAt, false)
}

// ProviderFailed handles a run stopped by a provider-side API error (PTM-411): like a rate
// limit it is not an escalation and fails over within the band (counting against
// max_failovers), but the pool cools only for ProviderErrorCooldown and the failed model is
// excluded for the task.
func (o *Orchestrator) ProviderFailed(ctx context.Context, runID int64, note string) (model.DispatchRun, error) {
	return o.moveOver(ctx, runID, note, "", true)
}

// moveOver is RateLimited and ProviderFailed: checkpoint, cool, and fail over in the band.
func (o *Orchestrator) moveOver(ctx context.Context, runID int64, note, resumeAt string, providerErr bool) (model.DispatchRun, error) {
	ctx, run, leave, err := o.enter(ctx, runID)
	defer leave()
	if err != nil || model.RunStateTerminal(run.State) {
		return run, err
	}
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	what := "rate limited"
	if providerErr {
		what = "provider error"
	}
	note = orDefault(note, what)
	// A request too large for the model's cap says nothing about the pool's quota: fail over
	// without cooling it, and keep that model away from this task (failover's exclusions).
	tooLarge := !providerErr && IsTooLargeError("", note)
	if run.Provider != "" && !tooLarge {
		until := o.cooldownEnd(ctx, run, note, resumeAt)
		if providerErr {
			until = o.now().Add(ProviderErrorCooldown).UTC().Format(time.RFC3339)
		}
		if err := o.Store.CoolPool(ctx, model.QuotaPool(run.Provider, run.Model), note, until); err != nil {
			return run, err
		}
	}
	if !CanMove(stepOf(run), stepFailingOver) || run.State == model.RunFailingOver {
		return run, nil // its work is done, or its successor is on the way: it needs no model now
	}
	if run.ThreadID != "" { // a T3 thread may resume by itself later: stop it editing the worktree
		why := model.StopRateLimit
		if providerErr {
			why = model.StopProviderError
		}
		_, _ = o.cmd(ctx, run, model.LinkCmdRunnerCancel, model.RunnerCancelPayload{Handle: handle(run), Reason: why}, nil)
	}
	code := "RATE_LIMITED"
	switch {
	case providerErr:
		code = ErrCodeProviderError
	case tooLarge:
		code = ErrCodeTooLarge
	}
	if run.Role == model.RoleConsult {
		if run, err = o.transition(ctx, run, Transition{To: stepFailed, Set: model.DispatchRunPatch{ErrorCode: &code, StatusNote: ptr(what + ": " + note)}}); err != nil {
			return run, err
		}
		if isReview(run) {
			return o.reviewEnded(ctx, run, "was stopped ("+what+": "+note+")", true)
		}
		o.leaveConsult(ctx, run)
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
		return o.consult(ctx, failed, t, settings, Failure{Trigger: TriggerVerify, Reason: "consult " + what})
	}
	if run.WorktreePath != "" {
		run, _ = o.saveWork(ctx, run, t, "WIP before "+what+" failover")
	}
	run, err = o.transition(ctx, run, Transition{To: stepFailingOver, Set: model.DispatchRunPatch{ErrorCode: &code, StatusNote: ptr(what + ": " + note)}})
	if err != nil {
		return run, err
	}
	return o.failover(ctx, run, t)
}

// brokenModels excludes the models whose provider failed on, or whose cap was too small for, one
// of a task's runs: trying them on the task again would end the same way.
func brokenModels(runs []model.DispatchRun) []Exclusion {
	var out []Exclusion
	for _, r := range runs {
		if (r.ErrorCode == ErrCodeTooLarge || r.ErrorCode == ErrCodeProviderError) && r.Provider != "" {
			out = append(out, Exclusion{Provider: r.Provider, Model: r.Model})
		}
	}
	return out
}

// failover moves a rate-limited, provider-failed or paused run to a candidate whose pool is
// available.
func (o *Orchestrator) failover(ctx context.Context, run model.DispatchRun, t model.Task) (model.DispatchRun, error) {
	settings, err := o.Store.Settings(ctx, t.ProjectKey)
	if err != nil {
		return run, err
	}
	runs, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, false)
	if err != nil {
		return run, err
	}
	runs = sinceDispatched(runs)
	switches := 0
	for _, r := range runs {
		if r.Move == model.MoveFailover {
			switches++
		}
	}
	plan, err := o.route(ctx, t, routeOpts{band: run.Band, machine: run.Machine, script: run.ExecutionMode == model.ExecScript, exclude: brokenModels(runs)})
	if err != nil {
		return run, err
	}
	if plan.Deferred {
		wait := ""
		switch plan.DeferCode {
		case DeferAllCooling:
			wait = "every band " + itoa(int64(run.Band)) + " candidate is rate limited; resumes after " + orDefault(plan.ResumeAt, "the earliest cooldown ends")
		case DeferOffline: // its work is on that machine
			wait = "waiting for " + run.Machine + " to reconnect before it goes on"
		}
		if wait != "" && run.State == model.RunPausedRateLimit {
			return run, o.note(ctx, run, wait)
		}
		if wait != "" {
			return o.transition(ctx, run, Transition{To: stepPaused, Set: withNote(wait)})
		}
		return o.giveUp(ctx, run, Failure{Trigger: "rate_limited", Reason: "no candidate to fail over to: " + plan.DeferReason}, o.history(ctx, t))
	}
	c := plan.Candidates[0]
	move := model.MoveFailover
	if c.Profile.Provider == run.Provider && c.Profile.ModelSlug == run.Model && c.Profile.Effort == run.Effort {
		move = model.MoveResume // the same model again once its cooldown ended: not a switch
	} else if switches >= settings.MaxFailovers {
		return o.giveUp(ctx, run, Failure{Trigger: "max_failovers",
			Reason: fmt.Sprintf("rate limits and provider errors forced %d provider switches (max_failovers %d)", switches, settings.MaxFailovers)}, o.history(ctx, t))
	}
	holder := o.holder(ctx, t, run)
	if run, err = o.finishFailed(ctx, run, orDefault(run.StatusNote, "rate limited")+"; continued by a "+move+" run"); err != nil {
		return run, err
	}
	next, err := o.start(ctx, t, plan, c, startOpts{prev: &run, role: model.RoleWorker, move: move, failover: true, releaseAgent: holder})
	if err != nil {
		return o.giveUp(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not start the " + move + " run: " + err.Error()}, o.history(ctx, t))
	}
	return next, nil
}

// Tick advances runs that wait on the user or on time: approved runs launch, rejected ones are
// cancelled, reviewed changes merge (or stop if the review was rejected), and merges waiting
// for their turn retry. Then, in projects in mode auto, ready tasks start (auto.go).
func (o *Orchestrator) Tick(ctx context.Context) error {
	runs, err := o.Store.Runs(ctx, "", "", true)
	if err != nil {
		return err
	}
	var errs []string
	for _, r := range runs {
		if err := o.tickRun(ctx, r); err != nil && !moved(err) {
			errs = append(errs, err.Error())
		}
	}
	if err := o.autoDispatch(ctx); err != nil {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		return model.NewAppError(model.ErrCodeGeneral, "dispatch tick: "+strings.Join(errs, "; "), "")
	}
	return nil
}

// tickRun is Tick for one run. It holds the task and reads the run again first, so it acts on
// the run as it is after any event that changed it since Tick listed the runs. A run something
// else is working on now is left for the next Tick, so one task's long step does not hold up
// the others.
func (o *Orchestrator) tickRun(ctx context.Context, r model.DispatchRun) error {
	ctx, release, ok := o.tryHold(ctx, r.TaskID)
	if !ok {
		return nil
	}
	defer release()
	r, err := o.Store.Run(ctx, r.ID)
	if err != nil || model.RunStateTerminal(r.State) {
		return err
	}
	if r, err = o.checkAway(ctx, r); err != nil || model.RunStateTerminal(r.State) {
		return err
	}
	switch {
	case launchLost(r) && o.online(r.Machine):
		err = o.settleLaunch(ctx, r)
	case stepOf(r) == stepQueued && o.online(r.Machine):
		_, err = o.launchQueued(ctx, r)
	case liveOnMachine(r.State):
		if err = o.checkOffline(ctx, r); err == nil && workerTurn(r.State) && hookless(r) && o.online(r.Machine) {
			err = o.poll(ctx, r)
		}
	case r.State == model.RunAwaitingApproval:
		err = o.checkApproval(ctx, r)
	case stepOf(r) == stepLinkUpdating && o.online(r.Machine):
		var t model.Task
		if t, err = o.Store.Task(ctx, r.ProjectKey, r.TaskKey); err == nil {
			_, err = o.launch(ctx, r, t, o.previousRun(ctx, r))
		}
	case r.State == model.RunPausedRateLimit && o.online(r.Machine):
		var t model.Task
		if t, err = o.Store.Task(ctx, r.ProjectKey, r.TaskKey); err == nil {
			_, err = o.failover(ctx, r, t)
		}
	case r.State == model.RunEscalating && o.online(r.Machine):
		err = o.resumeEscalation(ctx, r)
	case r.State == model.RunFailingOver && o.stuck(r) && o.online(r.Machine):
		var t model.Task
		if t, err = o.Store.Task(ctx, r.ProjectKey, r.TaskKey); err == nil {
			_, err = o.failover(ctx, r, t)
		}
	case stepOf(r) == stepAwaitingReview:
		err = o.checkReview(ctx, r)
	case stepOf(r) == stepReviewing:
		err = o.checkReviewer(ctx, r)
	case stepOf(r) == stepMergeQueued:
		var t model.Task
		if t, err = o.Store.Task(ctx, r.ProjectKey, r.TaskKey); err == nil {
			_, err = o.merge(ctx, r, t)
		}
	case stepOf(r) == stepVerifying || stepOf(r) == stepMerging:
		err = o.resumeStep(ctx, r)
	}
	return err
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
		why := "the user rejected the run (" + at.Key + " cancelled)"
		run, err := o.transition(ctx, run, Transition{To: stepCancelled, Set: withNote(why)})
		if err == nil && run.Role == model.RoleConsult {
			_, err = o.withoutAdvice(ctx, run, Failure{Trigger: TriggerVerify, Reason: "no consult: " + why})
		} else if err == nil {
			o.notifyRequester(ctx, run, fmt.Sprintf("Dispatch run %d (%s) was rejected by the user (%s cancelled).", run.ID, run.TaskKey, at.Key))
		}
		return err
	case model.StatusDone:
		_, err := o.Approved(ctx, run.ID)
		return err
	}
	return nil
}

// Approved launches a run whose approval the user gave.
func (o *Orchestrator) Approved(ctx context.Context, runID int64) (model.DispatchRun, error) {
	ctx, run, release, err := o.enter(ctx, runID)
	defer release()
	if err != nil {
		return run, err
	}
	if run.State != model.RunAwaitingApproval {
		return run, nil
	}
	// The store refuses to leave awaiting_approval until the user resolved the approval task.
	run, err = o.transition(ctx, run, Transition{To: stepQueued})
	if err != nil {
		return run, err
	}
	return o.launchQueued(ctx, run)
}

// launchQueued has run's agent take the task over from the run before it and launches run. The
// agent may hold the task already, when a server that stopped left the run queued.
func (o *Orchestrator) launchQueued(ctx context.Context, run model.DispatchRun) (model.DispatchRun, error) {
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	prev := o.previousRun(ctx, run)
	if run.Role != model.RoleConsult && prev != nil && prev.AgentName != run.AgentName {
		_ = o.Store.Release(ctx, t.ProjectKey, t.Key, prev.AgentName, "handed to dispatch run "+itoa(run.ID))
	}
	if _, err := o.Store.ClaimRun(ctx, run.ID); err != nil {
		if run.Role == model.RoleConsult {
			return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not join the consult's agent: " + err.Error()})
		}
		return o.giveUp(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not claim the task: " + err.Error()}, "")
	}
	return o.launch(ctx, run, t, prev)
}

// previousRun is the run that run fails over from or retries, or nil.
func (o *Orchestrator) previousRun(ctx context.Context, run model.DispatchRun) *model.DispatchRun {
	for _, id := range []*int64{run.FailoverFromRunID, run.ParentRunID} {
		if id != nil {
			if p, err := o.Store.Run(ctx, *id); err == nil {
				return &p
			}
		}
	}
	return nil
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// handoff tells a failover or resumed run where the work stands.
func (o *Orchestrator) handoff(ctx context.Context, run, prev model.DispatchRun) string {
	return "## Continue earlier work\nRun " + itoa(prev.ID) + " (" + prev.Provider + "/" + prev.Model +
		") stopped before finishing (" + orDefault(prev.StatusNote, "interrupted") + "). Its work is committed on branch " +
		run.TaskBranch + " in this worktree. Review what is there (git log and git diff against " + run.ParentBranch +
		") and finish the task."
}

// Run states a launched worker can be in while its machine is away.
func liveOnMachine(state string) bool {
	switch state {
	case model.RunLaunching, model.RunRunning, model.RunResolvingConflict, model.RunOrphaned:
		return true
	}
	return false
}

// resumeText is what an interrupted API worker is told when it is resumed.
const resumeText = "ptm-link restarted and your run was interrupted. Your conversation and the worktree are as you left them: continue the task from where you were."

// resumeInterrupted resumes an interrupted hookless run with runner.deliver, once per turn of
// its worker: an interruption that comes back is relaunched. It reports false when the run must take the relaunch path instead: it is not interrupted,
// it was resumed before, or the delivery failed.
func (o *Orchestrator) resumeInterrupted(ctx context.Context, run model.DispatchRun, st model.RunnerStatus) (bool, error) {
	if !st.Interrupted || !hookless(run) || run.Meta.ResumedOnce {
		return false, nil
	}
	if err := o.deliver(ctx, run, resumeText); err != nil {
		return false, nil // the saved conversation cannot continue: relaunch as before
	}
	_, err := o.transition(ctx, run, Transition{To: workingStep(run), Set: withNote("resumed after ptm-link restarted"),
		Meta: func(m *model.RunMeta) { m.ResumedOnce = true }})
	return true, err
}

// workingStep is the step a run goes on in when its worker is at work again: with a merge paused
// on conflicts, the worker's next finished turn resumes that merge.
func workingStep(run model.DispatchRun) Step {
	if run.Meta.MergePaused {
		return stepConflict
	}
	return stepRunning
}

// hookless reports whether run's worker lives inside ptm-link (a script, or a model called
// over an OpenAI-compatible API) rather than in an agent harness. No agent hooks report when
// such a worker stops, so the server asks ptm-link (runner.inspect) on each Tick.
func hookless(run model.DispatchRun) bool {
	if run.ThreadID == "" {
		return false
	}
	return run.Adapter == model.AdapterScript || run.Adapter == model.AdapterOpenAICompat
}

func (o *Orchestrator) online(machine string) bool {
	ok, _ := o.machineOnline(machine)
	return ok
}

func (o *Orchestrator) machineOnline(machine string) (online bool, since time.Time) {
	if o.Online == nil {
		return true, time.Time{}
	}
	return o.Online(machine)
}

// inspect asks the run's machine how its worker is doing. A handle ptm-link no longer knows
// reports "missing".
func (o *Orchestrator) inspect(ctx context.Context, run model.DispatchRun) (model.RunnerStatus, error) {
	var st model.RunnerStatus
	res, err := o.cmd(ctx, run, model.LinkCmdRunnerInspect, model.RunnerInspectPayload{Handle: handle(run)}, &st)
	if err != nil {
		return st, err
	}
	if !res.OK {
		if res.ErrorCode != model.ErrCodeNotFound {
			return st, fmt.Errorf("inspect: %s", cmdError(res))
		}
		st.State = "missing"
	}
	// An API worker has no hooks to report its tokens: record what ptm-link counted (PTM-438).
	if st.Usage != nil {
		if err := o.Store.RecordRunUsage(ctx, run.ID, *st.Usage); err != nil {
			return st, fmt.Errorf("record usage: %w", err)
		}
	}
	return st, nil
}

// poll advances a running hookless run once its worker has stopped.
func (o *Orchestrator) poll(ctx context.Context, run model.DispatchRun) error {
	st, err := o.inspect(ctx, run)
	if err != nil {
		return err
	}
	if st.State == "missing" { // ptm-link restarted: resume an interrupted run, else relaunch once
		return o.reconcileStatus(ctx, run, st)
	}
	_, _, err = o.stopped(ctx, run, st)
	return err
}

// stopped acts on a hookless worker that has stopped: succeeded goes on to verification (or
// completes a script), failed and timed_out fail the run with the worker's output, and
// rate_limited fails over. It reports false while the worker is still going, and for states
// it leaves to the caller (missing, cancelled).
func (o *Orchestrator) stopped(ctx context.Context, run model.DispatchRun, st model.RunnerStatus) (model.DispatchRun, bool, error) {
	switch st.State {
	case model.RunnerStateSucceeded:
		r, err := o.WorkerFinished(ctx, run.ID, model.WorkerReport{Outcome: model.OutcomeDone, Summary: strings.TrimSpace(st.Excerpt)})
		return r, true, err
	case model.RunnerStateRateLimited:
		r, err := o.RateLimited(ctx, run.ID, orDefault(st.Error, "rate limited"), st.ResumeAt)
		return r, true, err
	case model.RunnerStateFailed, model.RunnerStateTimedOut:
		reason := orDefault(st.Error, st.State)
		if st.ExitCode != nil {
			reason = fmt.Sprintf("exit status %d", *st.ExitCode)
			if st.Error != "" {
				reason += ": " + st.Error
			}
		}
		if run.ExecutionMode == model.ExecScript {
			// A script has no model to retry or escalate: the user decides.
			r, err := o.giveUp(ctx, run, Failure{Trigger: TriggerScript, Reason: "the script failed: " + reason, Evidence: st.Excerpt}, "")
			return r, true, err
		}
		if IsRateLimitError("", st.Error) || IsTooLargeError("", st.Error) {
			r, err := o.RateLimited(ctx, run.ID, st.Error, st.ResumeAt)
			return r, true, err
		}
		if IsProviderAPIError(st.Error) {
			// The provider or the adapter failed, not the model (PTM-411): move laterally.
			r, err := o.ProviderFailed(ctx, run.ID, st.Error)
			return r, true, err
		}
		r, err := o.fail(ctx, run, Failure{Trigger: TriggerWorker, Reason: "the model stopped: " + reason, Evidence: st.Excerpt})
		return r, true, err
	}
	return run, false, nil
}

// Reconnected reconciles a machine's runs when its ptm-link connects again (spec §5.6):
// runner.inspect each launched run; a run still going is kept (an orphaned one comes back),
// a rate-limited one fails over, and a lost one is relaunched in place once, on the same
// worktree with its committed WIP, before it goes to the user.
func (o *Orchestrator) Reconnected(ctx context.Context, machine string) error {
	runs, err := o.Store.Runs(ctx, "", "", true)
	if err != nil {
		return err
	}
	var errs []string
	for _, r := range runs {
		if !reconcilable(r, machine) {
			continue
		}
		if err := o.reconcile(ctx, machine, r.ID); err != nil && !moved(err) {
			errs = append(errs, fmt.Sprintf("run %d: %v", r.ID, err))
		}
	}
	if len(errs) > 0 {
		return model.NewAppError(model.ErrCodeGeneral, "reconcile "+machine+": "+strings.Join(errs, "; "), "")
	}
	return nil
}

// reconcilable reports whether a reconnected machine has run to reconcile. A run with no thread
// is still launching, which its launch or Tick settles, unless it was orphaned meanwhile.
func reconcilable(run model.DispatchRun, machine string) bool {
	return run.Machine == machine && liveOnMachine(run.State) && (run.ThreadID != "" || run.State == model.RunOrphaned)
}

// reconcile is Reconnected for one run. It waits for whatever works on the task, since the
// machine reconnects only once, and then reads the run again.
func (o *Orchestrator) reconcile(ctx context.Context, machine string, id int64) error {
	ctx, run, release, err := o.enter(ctx, id)
	defer release()
	if err != nil || !reconcilable(run, machine) {
		return err
	}
	if launchLost(run) {
		return o.settleLaunch(ctx, run)
	}
	st, err := o.inspect(ctx, run)
	if err != nil {
		return err
	}
	return o.reconcileStatus(ctx, run, st)
}

func (o *Orchestrator) reconcileStatus(ctx context.Context, run model.DispatchRun, st model.RunnerStatus) error {
	var err error
	if hookless(run) && st.State != model.RunnerStateMissing && st.State != model.RunnerStateCancelled {
		// A script or API worker that ended while the machine was away has its result.
		if run.State == model.RunOrphaned {
			if run, err = o.transition(ctx, run, Transition{To: workingStep(run), Set: withNote("machine reconnected")}); err != nil {
				return err
			}
		}
		if _, done, err := o.stopped(ctx, run, st); done || err != nil {
			return err
		}
	}
	switch st.State {
	case "running", "idle", "launching":
		if run.State == model.RunOrphaned {
			_, err = o.transition(ctx, run, Transition{To: workingStep(run), Set: withNote("machine reconnected")})
		} else if run.Meta.OfflineSince != "" {
			_, err = o.transition(ctx, run, Transition{Set: withNote(""), Meta: func(m *model.RunMeta) { m.OfflineSince = "" }})
		}
		return err
	case "rate_limited":
		_, err = o.RateLimited(ctx, run.ID, orDefault(st.Error, "rate limited while the machine was away"), st.ResumeAt)
		return err
	}
	// An API worker ptm-link saved before restarting keeps its conversation: resume it.
	if resumed, err := o.resumeInterrupted(ctx, run, st); resumed || err != nil {
		return err
	}
	// The worker is gone (missing, failed, cancelled, timed out): relaunch it once in place.
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return err
	}
	if run.State == model.RunOrphaned {
		if run, err = o.transition(ctx, run, Transition{To: workingStep(run)}); err != nil {
			return err
		}
	}
	reason := "the worker " + orDefault(st.State, "vanished") + " while its machine was away"
	if st.Error != "" {
		reason += ": " + st.Error
	}
	if run.Role == model.RoleConsult {
		_, err = o.fail(ctx, run, Failure{Trigger: TriggerLost, Reason: reason})
		return err
	}
	if run.Move == model.MoveResume {
		_, err = o.fail(ctx, run, Failure{Trigger: TriggerLost, Reason: reason + " (already relaunched once)"})
		return err
	}
	run, _ = o.saveWork(ctx, run, t, "WIP before relaunch")
	run, err = o.transition(ctx, run, Transition{To: stepFailingOver, Set: withNote(reason)})
	if err != nil {
		return err
	}
	plan, err := o.route(ctx, t, routeOpts{band: run.Band, machine: run.Machine})
	if err != nil {
		return err
	}
	var c *Candidate
	for i := range plan.Candidates {
		if p := plan.Candidates[i].Profile; p.Provider == run.Provider && p.ModelSlug == run.Model && p.Effort == run.Effort {
			c = &plan.Candidates[i]
			break
		}
	}
	if c == nil { // its model is not available now: the usual failover rules apply
		_, err = o.failover(ctx, run, t)
		return err
	}
	holder := o.holder(ctx, t, run)
	if run, err = o.finishFailed(ctx, run, reason+"; relaunched"); err != nil {
		return err
	}
	if _, err = o.start(ctx, t, plan, *c, startOpts{prev: &run, role: model.RoleWorker, move: model.MoveResume, failover: true, releaseAgent: holder}); err != nil {
		_, err = o.giveUp(ctx, run, Failure{Trigger: TriggerLaunch, Reason: "could not relaunch the lost worker: " + err.Error()}, o.history(ctx, t))
	}
	return err
}

// checkOffline marks runs on a machine that has been away past the grace period, and orphans
// them past OrphanAfter. An orphan is never relaunched elsewhere: its worktree may hold
// commits that exist only on that machine. Reconnected brings it back.
func (o *Orchestrator) checkOffline(ctx context.Context, run model.DispatchRun) error {
	if !liveOnMachine(run.State) || run.State == model.RunOrphaned {
		return nil
	}
	online, since := o.machineOnline(run.Machine)
	if online {
		return nil
	}
	gone := since.UTC().Format(time.RFC3339)
	grace, orphan := o.ReconnectGrace, o.OrphanAfter
	if grace <= 0 {
		grace = DefaultReconnectGrace
	}
	if orphan <= 0 {
		orphan = DefaultOrphanAfter
	}
	away := o.now().Sub(since)
	switch {
	case away >= orphan:
		if _, err := o.transition(ctx, run, Transition{To: stepOrphaned, Set: withNote(fmt.Sprintf(
			"orphaned: %s offline since %s; waiting for it to reconnect (its worktree may hold unpushed work)", run.Machine, gone)),
			Meta: func(m *model.RunMeta) { m.OfflineSince = gone }}); err != nil {
			return err
		}
		return o.Store.Comment(ctx, run.ProjectKey, run.TaskKey, fmt.Sprintf("Dispatch run %d is orphaned: %s has been offline since %s. "+
			"ptm waits for it to reconnect rather than redo the work elsewhere, since its worktree may hold unpushed commits.",
			run.ID, run.Machine, gone))
	case away >= grace && run.Meta.OfflineSince == "":
		_, err := o.transition(ctx, run, Transition{Set: withNote("machine offline since " + gone), Meta: func(m *model.RunMeta) { m.OfflineSince = gone }})
		return err
	}
	return nil
}

// checkAway asks the user, once per absence, whether to go on waiting for a run whose machine has
// been away for AskAfter, and withdraws the question when the machine is back (leave does when
// the run ends). Resolving it goes on waiting; cancelling it cancels the run.
func (o *Orchestrator) checkAway(ctx context.Context, run model.DispatchRun) (model.DispatchRun, error) {
	key := run.Meta.AwayTaskKey
	online, since := o.machineOnline(run.Machine)
	if online {
		if key == "" {
			return run, nil
		}
		if err := o.Store.Withdraw(ctx, run.ProjectKey, run.TaskKey, key, run.Machine+" is connected again"); err != nil {
			return run, err
		}
		return o.transition(ctx, run, Transition{Meta: func(m *model.RunMeta) { m.AwayTaskKey = "" }})
	}
	if key != "" {
		d, err := o.Store.Task(ctx, run.ProjectKey, key)
		if err != nil || d.Status != model.StatusCancelled {
			return run, err
		}
		return o.Cancel(ctx, run.ID, fmt.Sprintf("%s stays offline (%s cancelled)", run.Machine, key))
	}
	limit := o.AskAfter
	if limit <= 0 {
		limit = DefaultAskAfter
	}
	// A live or interrupted run first notes that its machine is away, with the command it waits
	// for: changing the run before that would make the command look like an earlier step's.
	waits := run.Meta.OfflineSince != ""
	switch run.State {
	case model.RunQueued, model.RunPausedRateLimit, model.RunEscalating, model.RunFailingOver: // waits for no command
		waits = true
	}
	if !waits || o.now().Sub(since) < limit {
		return run, nil
	}
	if run.State == model.RunEscalating { // while its consult is open, that run asks if it has to
		if open, err := o.Store.Runs(ctx, run.ProjectKey, run.TaskKey, true); err != nil || len(open) > 1 {
			return run, err
		}
	}
	gone := since.UTC().Format("2006-01-02 15:04 UTC")
	text := fmt.Sprintf("Dispatch run %d of %s (%s) needs %s, whose ptm-link has not been connected since %s. ptm does not start the work again elsewhere, "+
		"because commits may exist only on that machine. The run goes on by itself, and this question goes away, when the machine reconnects.\n\n"+
		"Giving the run up returns %s to the ready tasks; if its agent is still working when the machine comes back, stop it there.",
		run.ID, run.TaskKey, run.State, run.Machine, gone, run.TaskKey)
	if run.TaskBranch != "" {
		text += " Its branch is " + run.TaskBranch + "."
	}
	// It blocks no task: a decision the user cancels would block the task for good.
	key, err := o.Store.Ask(ctx, run.ProjectKey, Question{
		Title:   fmt.Sprintf("%s has been offline since %s: keep waiting for it to finish %s?", run.Machine, gone, run.TaskKey),
		Context: text,
		Options: []string{"Keep waiting: resolve this decision", "Give the run up: cancel this decision"},
	})
	if err != nil {
		return run, err
	}
	out, err := o.transition(ctx, run, Transition{Meta: func(m *model.RunMeta) { m.AwayTaskKey = key }})
	if err != nil {
		_ = o.Store.Withdraw(ctx, run.ProjectKey, run.TaskKey, key, "dispatch run "+itoa(run.ID)+" has moved on")
	}
	return out, err
}
