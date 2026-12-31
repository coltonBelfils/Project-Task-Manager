package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"ptm/internal/dossier"
	"ptm/internal/model"
	"ptm/internal/risk"
)

// Dispatch routes and starts one task. A run that needs the user's approval is created
// awaiting_approval behind a for:user decision; Tick launches it once the user resolves it.
func (o *Orchestrator) Dispatch(ctx context.Context, req Request) (model.DispatchRun, error) {
	t, err := o.Store.Task(ctx, req.Project, req.Task)
	if err != nil {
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
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, "dispatch is paused for "+t.ProjectKey, "Unpause it in the project's dispatch settings.")
	}
	switch t.Status {
	case model.StatusDone, model.StatusCancelled:
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s is %s", t.Key, t.Status), "")
	case model.StatusInProgress:
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s is already in progress", t.Key), "Wait for it, or release it first.")
	}
	if active, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, true); err != nil {
		return model.DispatchRun{}, err
	} else if len(active) > 0 {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("%s already has dispatch run %d (%s)", t.Key, active[0].ID, active[0].State), "")
	}
	plan, err := o.pinnedPlan(ctx, t, req.Target, routeOpts{script: len(req.Script) > 0, explore: true, readOnly: req.ReadOnly, agentCaller: req.RequestedByAgent != ""})
	if err != nil {
		return model.DispatchRun{}, err
	}
	if plan.Deferred {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("cannot dispatch %s now (%s): %s", t.Key, plan.DeferCode, plan.DeferReason), "")
	}
	return o.start(ctx, t, plan, plan.Candidates[0], startOpts{parentBranch: req.ParentBranch, script: req.Script,
		requestedByAgent: req.RequestedByAgent, readOnly: req.ReadOnly, asyncLaunch: req.AsyncLaunch})
}

// routeOpts narrows a routing decision.
type routeOpts struct {
	script      bool
	readOnly    bool
	agentCaller bool
	band        int // exact band (Select's Band)
	minBand     int
	exclude     []Exclusion
	machine     string // keep to this machine (where the committed work is)
	explore     bool   // a first dispatch: the plan may start below the starting band (PTM-407)
	freeOnly    bool   // keep to free models
}

func (o *Orchestrator) route(ctx context.Context, t model.Task, ro routeOpts) (Plan, error) {
	in := RouteInput{Task: t, Now: o.now(), Script: ro.script, ReadOnly: ro.readOnly, AgentCaller: ro.agentCaller,
		Band: ro.band, MinBand: ro.minBand, Exclude: ro.exclude,
		Explore: ro.explore && !ro.script && ro.band == 0, FreeOnly: ro.freeOnly}
	var err error
	if o.Dossier != nil && !ro.script { // TPM pre-flight: size the packet the worker will get
		if d, err := o.Dossier(ctx, t.ProjectKey, t.Key); err == nil {
			in.PacketTokens = EstimateTokens(dossier.WorkerBrief(d))
		}
	}
	if in.ProjectRoot, err = o.Store.ProjectRoot(ctx, t.ProjectKey); err != nil {
		return Plan{}, err
	}
	if in.Settings, err = o.Store.Settings(ctx, t.ProjectKey); err != nil {
		return Plan{}, err
	}
	if in.Profiles, err = o.Store.Profiles(ctx, t.ProjectKey); err != nil {
		return Plan{}, err
	}
	if in.Headroom, err = o.headroom(ctx, in.Profiles); err != nil {
		return Plan{}, err
	}
	if in.Explore && in.Settings.ExploreRate > 0 && in.Settings.ExploreDailyCap > 0 && ExploreSampled(t.Key, in.Settings.ExploreRate) {
		if in.ExploredToday, err = o.exploredToday(ctx, t.ProjectKey); err != nil {
			return Plan{}, err
		}
	}
	if in.Health, err = o.Store.Health(ctx); err != nil {
		return Plan{}, err
	}
	if in.Machines, err = o.Store.Machines(ctx); err != nil {
		return Plan{}, err
	}
	if o.Online != nil { // the connection itself, rather than what the store last heard of it
		for i := range in.Machines {
			m := &in.Machines[i]
			m.DisconnectedAt = ""
			if online, since := o.Online(m.Machine); !online {
				m.DisconnectedAt = since.UTC().Format(time.RFC3339Nano)
			}
		}
	}
	if ro.machine != "" {
		ms := in.Machines[:0:0]
		for _, m := range in.Machines {
			if m.Machine == ro.machine {
				ms = append(ms, m)
			}
		}
		in.Machines = ms
	}
	if in.Agents, err = o.Store.Agents(ctx, t.ProjectKey); err != nil {
		return Plan{}, err
	}
	runs, err := o.Store.Runs(ctx, "", "", true)
	if err != nil {
		return Plan{}, err
	}
	for _, r := range runs {
		files := []string(nil)
		if r.ProjectKey == t.ProjectKey && r.TaskKey != t.Key { // other projects have other files
			if rt, err := o.Store.Task(ctx, r.ProjectKey, r.TaskKey); err == nil {
				files = rt.FileRefs
			}
		}
		in.ActiveRuns = append(in.ActiveRuns, ActiveRun{RunID: r.ID, TaskKey: r.TaskKey, Machine: r.Machine, Files: files, Idle: !occupiesMachine(r)})
	}
	return Select(in), nil
}

// headroom computes each quota pool's daily headroom from today's usage (PTM-469). It reads
// usage only when some profile has a daily limit; otherwise every pool stays unknown.
func (o *Orchestrator) headroom(ctx context.Context, profiles []model.ModelProfile) (Headroom, error) {
	limited := false
	for _, p := range profiles {
		if q, ok := model.QuotaOf(p.Capabilities); ok && p.Enabled && (q.RPD > 0 || q.TPD > 0) {
			limited = true
			break
		}
	}
	if !limited {
		return nil, nil
	}
	usage, err := o.Store.UsageOn(ctx, o.now().Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	return ComputeHeadroom(profiles, usage), nil
}

// exploredToday counts the project's exploring runs (PTM-407) created since UTC midnight.
func (o *Orchestrator) exploredToday(ctx context.Context, project string) (int, error) {
	runs, err := o.Store.Runs(ctx, project, "", false)
	if err != nil {
		return 0, err
	}
	midnight := o.now().Truncate(24 * time.Hour)
	n := 0
	for _, r := range runs {
		if r.ExploreFromBand == 0 {
			continue
		}
		if at, err := time.Parse(time.RFC3339Nano, r.CreatedAt); err == nil && !at.Before(midnight) {
			n++
		}
	}
	return n, nil
}

// fillCost sets the action's cost context for the daily budget (PTM-468): what the user's
// models cost today and what this run is estimated to cost. Scripts and free models cost
// nothing, and with no budget set nothing is looked up.
func (o *Orchestrator) fillCost(ctx context.Context, act *risk.Action, settings model.DispatchSettings, plan Plan, c Candidate) error {
	if settings.DailyBudgetUSD <= 0 || plan.ExecutionMode == model.ExecScript {
		return nil
	}
	if p := c.Profile; p.ExpenseTier != nil && *p.ExpenseTier == model.ExpenseFree {
		return nil
	}
	usd, priced, err := o.Store.EstimateRunCostUSD(ctx, c.Profile.Provider, c.Profile.ModelSlug, plan.Band)
	if err != nil {
		return err
	}
	if !priced {
		act.CostUnknown = true
		return nil
	}
	act.EstimatedCostUSD = usd
	spend, err := o.Store.SpendOn(ctx, o.now().UTC().Format("2006-01-02"))
	if err != nil {
		return err
	}
	act.SpentTodayUSD, act.UnpricedToday = spend.USD, unpricedText(spend.Unpriced)
	return nil
}

// unpricedText names the models with the most unpriced tokens, for the user.
func unpricedText(ms []model.UnpricedModel) string {
	const show = 3
	var parts []string
	for _, m := range ms[:min(len(ms), show)] {
		parts = append(parts, fmt.Sprintf("%s (%d tokens)", m.Name(), m.Tokens()))
	}
	if n := len(ms) - show; n > 0 {
		parts = append(parts, fmt.Sprintf("%d more", n))
	}
	return strings.Join(parts, ", ")
}

// startOpts says how a new run relates to the work before it.
type startOpts struct {
	prev         *model.DispatchRun // the run this one follows (retry, move, failover, consult)
	role, move   string
	purpose      string // a consult's purpose: "" (diagnosis) or model.PurposeReview
	failover     bool
	parentBranch string
	script       []string
	// releaseAgent is the previous worker agent that holds the task; it hands the task over
	// before the new run claims it (or waits for approval).
	releaseAgent string
	// unattended: nobody asked for this run, so return errNeedsUser rather than ask.
	unattended       bool
	requestedByAgent string
	readOnly         bool
	asyncLaunch      bool
}

// evaluateStart grades a candidate run against the project's autonomy policy.
func (o *Orchestrator) evaluateStart(ctx context.Context, t model.Task, plan Plan, c Candidate, so startOpts, requestedBy string, readOnly bool) (level string, gated bool, decision risk.Decision, err error) {
	settings, err := o.Store.Settings(ctx, t.ProjectKey)
	if err != nil {
		return "", false, risk.Decision{}, err
	}
	policy, err := risk.NewPolicy(settings)
	if err != nil {
		return "", false, risk.Decision{}, err
	}
	act := risk.Action{Class: risk.ClassDispatchLeaf}
	switch {
	case plan.ExecutionMode == model.ExecScript:
		act = risk.Action{Class: risk.ClassScript, Command: so.script}
	case model.IsEscalationMove(so.move):
		act.Class = risk.ClassEscalateStrong
	case so.move == model.MoveFailover:
		act.Class = risk.ClassFailover
	case len(t.VerifyCmds) == 0 && so.role != model.RoleConsult && !readOnly:
		act.Class = risk.ClassDispatchUnverified
	}
	active, err := o.Store.Runs(ctx, t.ProjectKey, "", true)
	if err != nil {
		return "", false, risk.Decision{}, err
	}
	act.ParallelRuns = 1
	for _, r := range active {
		if r.TaskKey != t.Key {
			act.ParallelRuns++
		}
	}
	if err := o.fillCost(ctx, &act, settings, plan, c); err != nil {
		return "", false, risk.Decision{}, err
	}
	decision = policy.Evaluate(act)
	level = decision.Level
	needsApproval := c.NeedsApproval || (requestedBy != "" && plan.ExecutionMode != model.ExecScript && risk.AgentNeedsApproval(settings, c.Profile.ExpenseTier))
	gated = needsApproval || decision.Gate == risk.GateUserApproval || (decision.Gate == risk.GateConfirm && settings.Mode == model.DispatchSupervised)
	if needsApproval || decision.Gate == risk.GateUserApproval {
		level = model.RiskR3
	}
	return level, gated, decision, nil
}

// start creates a run for candidate c and launches it, or parks it awaiting the user's approval.
func (o *Orchestrator) start(ctx context.Context, t model.Task, plan Plan, c Candidate, so startOpts) (model.DispatchRun, error) {
	requestedBy := so.requestedByAgent
	readOnly := so.readOnly
	if so.prev != nil && so.role != model.RoleConsult {
		if requestedBy == "" {
			requestedBy = so.prev.RequestedByAgent
		}
		if !readOnly {
			readOnly = so.prev.Meta.ReadOnly
		}
	}
	level, gated, d, err := o.evaluateStart(ctx, t, plan, c, so, requestedBy, readOnly)
	if err != nil {
		return model.DispatchRun{}, err
	}

	if gated && so.unattended {
		return model.DispatchRun{}, errNeedsUser
	}

	all, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, false)
	if err != nil {
		return model.DispatchRun{}, err
	}
	agent := agentName(t.Key, len(all)+1)
	in := model.NewDispatchRun{
		ProjectKey: t.ProjectKey, TaskKey: t.Key, ExecutionMode: plan.ExecutionMode, Machine: c.Machine, Adapter: c.Adapter,
		Provider: c.Profile.Provider, Model: c.Profile.ModelSlug, Effort: c.Profile.Effort, Band: ptr(plan.Band),
		Options: c.Profile.Options, AgentName: agent, RequestedByAgent: requestedBy, RiskLevel: level, Role: so.role, Move: so.move,
		ExploreFromBand: plan.ExploredFrom, Purpose: so.purpose,
		Meta: model.RunMeta{ReadOnly: readOnly},
	}
	if so.prev != nil {
		id := so.prev.ID
		if so.failover {
			in.FailoverFromRunID = &id
		} else {
			in.ParentRunID = &id
		}
		in.ParentBranch, in.TaskBranch = so.prev.ParentBranch, so.prev.TaskBranch
		if so.purpose == model.PurposeReview {
			in.Meta.ReviewRound = so.prev.Meta.ReviewRound
		}
	} else {
		// A child task works on its parent task's integration branch (PTM-529, PTM-535).
		in.ParentBranch = o.chainFor(ctx, t.ProjectKey, t.Key, so.parentBranch).ParentBranch
		in.TaskBranch = strings.ToLower(t.Key)
	}
	if in.ParentBranch == "" {
		in.ParentBranch = o.defaultBranch(ctx, t.ProjectKey, c.Machine)
	}
	if len(so.script) > 0 {
		opts, _ := json.Marshal(map[string]any{"command": so.script})
		in.Options = opts
	}
	if gated && so.purpose == model.PurposeReview {
		return model.DispatchRun{}, errReviewGated // the user's review is the fallback: never ask twice
	}
	if so.releaseAgent != "" && so.releaseAgent != agent && so.role != model.RoleConsult {
		if err := o.Store.Release(ctx, t.ProjectKey, t.Key, so.releaseAgent, "handed to the next dispatch run"); err != nil {
			return model.DispatchRun{}, err
		}
	}
	if so.prev != nil && so.role != model.RoleConsult && so.prev.AgentName != so.releaseAgent && so.prev.AgentName != agent {
		_ = o.Store.Release(ctx, t.ProjectKey, "", so.prev.AgentName, "") // it ended without holding the task
	}
	if gated {
		in.State = model.RunAwaitingApproval
		run, err := o.Store.CreateRun(ctx, in)
		if err != nil {
			return model.DispatchRun{}, err
		}
		// A parked run with no decision to resolve would wait for ever: drop it instead.
		drop := func(err error) (model.DispatchRun, error) {
			_, _ = o.transition(ctx, run, Transition{To: stepCancelled, Set: withNote("could not ask for the user's approval: " + err.Error())})
			return model.DispatchRun{}, fmt.Errorf("ask for approval of run %d: %w", run.ID, err)
		}
		key, err := o.Store.Ask(ctx, t.ProjectKey, approvalQuestion(t, run, d))
		if err != nil {
			return drop(err)
		}
		parked, err := o.transition(ctx, run, Transition{Set: model.DispatchRunPatch{ApprovalTaskKey: &key,
			StatusNote: ptr("waiting for the user's approval (" + key + ")")}})
		if err != nil {
			_ = o.Store.Withdraw(ctx, t.ProjectKey, t.Key, key, "dispatch run "+itoa(run.ID)+" was dropped")
			return drop(err)
		}
		return parked, nil
	}
	run, err := o.Store.StartRun(ctx, in)
	if err != nil {
		return model.DispatchRun{}, err
	}
	if so.asyncLaunch {
		return run, nil
	}
	return o.launch(ctx, run, t, so.prev)
}

// LaunchQueued launches a run left in queued state (for example by AsyncLaunch). If Tick or
// a cancellation already moved it past queued, it returns the run as-is without error.
func (o *Orchestrator) LaunchQueued(ctx context.Context, runID int64) (model.DispatchRun, error) {
	ctx, run, leave, err := o.enter(ctx, runID)
	defer leave()
	if err != nil {
		return run, err
	}
	if stepOf(run) != stepQueued {
		return run, nil
	}
	return o.launchQueued(ctx, run)
}

func approvalQuestion(t model.Task, run model.DispatchRun, d risk.Decision) Question {
	what := fmt.Sprintf("%s/%s (%s effort, band %d) on %s", run.Provider, run.Model, orDefault(run.Effort, "default"), run.Band, run.Machine)
	if run.ExecutionMode == model.ExecScript {
		what = "a script on " + run.Machine
	}
	why := "it uses an expensive model (expense tier at or above the approval line, or unknown)"
	if run.RiskLevel != model.RiskR3 || d.Gate == risk.GateUserApproval {
		why = d.Reason
	}
	blocks := []string{t.Key}
	if run.Role == model.RoleConsult {
		// The failed worker holds the task, and goes on without the consult if the user says no:
		// a cancelled decision would keep the task blocked. The store still gates the run on it.
		blocks = nil
	}
	return Question{
		Title:   fmt.Sprintf("Approve dispatching %s to %s?", t.Key, orDefault(run.Model, "a script")),
		Context: fmt.Sprintf("Dispatch run %d for %s (%s) would run %s. It needs your approval because %s.\nResolve this to launch it; cancel it to drop the run.", run.ID, t.Key, t.Title, what, why),
		Options: []string{"Approve: resolve this decision", "Reject: cancel this decision"},
		Blocks:  blocks,
	}
}
