package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ptm/internal/model"
)

// The orchestrator drives dispatch_runs through the lifecycle of spec §5.5–5.6
// (docs/superpowers/specs/2026-12-10-ptm-dispatch-design.md): gate, route, pre-claim, launch,
// then, from the harness side, checkpoint commit, zero-token verify, merge into the recorded
// parent branch and ptm_done. It is event driven and keeps its state in dispatch_runs, so any
// Pi process can drive a run: Dispatch starts one, WorkerFinished and RateLimited report what a
// worker did, Reconnected reconciles a machine's runs, and Tick advances runs that wait on time
// or on the user (approvals, merge turns, cooldowns, orphans) and, in mode auto, starts ready
// tasks.

// Store is what the orchestrator reads and writes. store.Orchestration implements it.
type Store interface {
	Task(ctx context.Context, project, key string) (model.Task, error)
	ProjectRoot(ctx context.Context, project string) (string, error)
	Settings(ctx context.Context, project string) (model.DispatchSettings, error)
	Profiles(ctx context.Context, project string) ([]model.ModelProfile, error)
	Health(ctx context.Context) ([]model.ProviderHealth, error)
	Machines(ctx context.Context) ([]model.MachineCapabilities, error)
	Agents(ctx context.Context, project string) ([]model.Agent, error)
	// Runs lists runs newest first; project "" means all the user's projects.
	Runs(ctx context.Context, project, task string, activeOnly bool) ([]model.DispatchRun, error)
	Run(ctx context.Context, id int64) (model.DispatchRun, error)
	CreateRun(ctx context.Context, in model.NewDispatchRun) (model.DispatchRun, error)
	UpdateRun(ctx context.Context, id int64, p model.DispatchRunPatch) (model.DispatchRun, error)
	// LastCommand is the link command of one of kinds sent last for a run, or nil if none was.
	LastCommand(ctx context.Context, runID int64, kinds ...string) (*model.LinkCommand, error)
	// Claim joins agent (no session yet) and starts task as it.
	Claim(ctx context.Context, project, task, agent, machine string) error
	// Join joins agent (no session yet) without claiming anything: a consult's agent, which
	// its launched session binds to so its hooks reach the run.
	Join(ctx context.Context, project, agent, machine string) error
	// Release hands task back to todo if agent holds it, and removes agent from the team.
	Release(ctx context.Context, project, task, agent, reason string) error
	// Complete closes task; one that is done already stays as it is.
	Complete(ctx context.Context, project, task, agent, resolution string) error
	// MergeStrategy is the project's merge strategy: model.MergeDirect or model.MergePR.
	MergeStrategy(ctx context.Context, project string) (string, error)
	// Ancestors lists the keys of the tasks above task, nearest parent first.
	Ancestors(ctx context.Context, project, task string) ([]string, error)
	// AwaitPR stores resolution and blocks task until pr merges; ptm then completes it. A task
	// that waits on pr already stays as it is.
	AwaitPR(ctx context.Context, project, task, agent string, pr PullRequest, resolution string) error
	// Ask creates a for:user decision that Blocks wait on and returns its key.
	Ask(ctx context.Context, project string, q Question) (string, error)
	Comment(ctx context.Context, project, task, body string) error
	// MarkEscalated records that run failed for its model's capability, so its attempt closes
	// as escalated, not released, and counts against its band.
	MarkEscalated(ctx context.Context, runID int64, reason string) error
	// CoolPool puts a quota pool (model.QuotaPool) in cooldown until resumeAt ("" = default).
	CoolPool(ctx context.Context, pool, note, resumeAt string) error
	// RecordRunUsage records the token usage runner.inspect reported for a hookless run: its
	// running total, of which only the growth since the last call is counted.
	RecordRunUsage(ctx context.Context, runID int64, usage model.UsageDelta) error
	// Withdraw cancels an open decision the orchestrator raised (an approval), because the user
	// cancelled what it was about. Only the user's own controls call it.
	Withdraw(ctx context.Context, project, key, reason string) error
	// Answer resolves an open decision the orchestrator raised with the user's answer, because
	// the user acted on it through their own controls (a retry answers "how should it continue?").
	Answer(ctx context.Context, project, key, answer string) error
	// AutoProjects lists the keys of the projects whose dispatch mode is auto and not paused.
	AutoProjects(ctx context.Context) ([]string, error)
	// Ready lists a project's unblocked, unclaimed, up-to-date agent leaves, most urgent first.
	Ready(ctx context.Context, project string) ([]model.Task, error)
	// SpentUSD is the list-price cost of the user's model usage on day (YYYY-MM-DD, UTC).
	SpentUSD(ctx context.Context, day string) (float64, error)
	// UsageOn totals the user's token and request usage on day (YYYY-MM-DD, UTC) per
	// provider and model, across all their projects, for quota headroom (PTM-469).
	UsageOn(ctx context.Context, day string) ([]model.UsageDelta, error)
	// EstimateRunCostUSD estimates one run's list-price cost on provider/model at band;
	// priced is false when the model has no price.
	EstimateRunCostUSD(ctx context.Context, provider, model string, band int) (usd float64, priced bool, err error)
}

// PullRequest is the pull request a pr-strategy merge opened for a task (PTM-472).
type PullRequest struct {
	Repo   string // owner/repo
	Number int
	URL    string
}

// Question is a for:user decision the orchestrator raises.
type Question struct {
	Title   string
	Context string
	Options []string
	Blocks  []string
}

// Link runs one command on a ptm-link machine and waits for its result (remote.App.RunLinkCommand).
type Link interface {
	Run(ctx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error)
}

// LinkFunc adapts a function to Link.
type LinkFunc func(ctx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error)

func (f LinkFunc) Run(ctx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
	return f(ctx, machine, cmd)
}

// Orchestrator timing defaults (spec "Calls to Check" 5).
const (
	DefaultReconnectGrace = 90 * time.Second
	DefaultOrphanAfter    = 10 * time.Minute
	// MaxDeliverBytes caps failure excerpts and conflict packets sent back to a worker.
	MaxDeliverBytes = 4096
)

// Orchestrator drives dispatch runs for one user.
type Orchestrator struct {
	Store Store
	Link  Link
	// Packet builds the body of the worker's launch prompt (mcp.WorkerBrief of the task's dossier);
	// prompt adds the adapter's "When finished" section (WorkerStop).
	Packet func(ctx context.Context, project, task string) (string, error)
	// Now defaults to time.Now.
	Now func() time.Time
	// Online reports whether a machine's ptm-link is connected and, if not, since when it has
	// been gone. nil means every machine is online.
	Online func(machine string) (online bool, since time.Time)
	// ReconnectGrace and OrphanAfter default to DefaultReconnectGrace and DefaultOrphanAfter.
	ReconnectGrace time.Duration
	OrphanAfter    time.Duration
	// LockTask, when set, serializes starting a task between Dispatch and auto-dispatch, which
	// run concurrently in the server.
	LockTask func(project, task string) (unlock func())
	// LockRun, when set, holds one run while Tick or Reconnected handles it. The server takes the
	// same per-run lock for every event it hands a run (a worker's report, a cancel, a redirect),
	// so a sweep never moves a run while an event is changing it (PTM-446), and marks the
	// event's context with HoldingRun. An event about a consult or reviewer also takes the lock
	// of the worker run that waits for it (enter). It is not reentrant.
	LockRun func(runID int64) (unlock func())
	// SettleDelay is the pause between reads of a thread still running when its turn ended
	// (TurnEnded); 0 = 2s.
	SettleDelay time.Duration
	// WorkerToken mints a worker token bound to run (PTM-494), for an adapter whose machine
	// reports worker_mcp. nil: no adapter gets one.
	WorkerToken func(ctx context.Context, run model.DispatchRun) (model.WorkerMCP, error)
}

// Request asks for one task to be dispatched.
type Request struct {
	Project string
	Task    string
	// ParentBranch is where the work merges; default the machine checkout's default branch.
	ParentBranch string
	// Script runs this argv as a zero-token script (band 0) instead of a model.
	Script []string
	// Target pins the band or model (PTM-397); the zero Target lets the router choose.
	Target Target
}

// Report is what a worker run ended with: its ptm_finish (done or escalate) or its turn ending.
type Report struct {
	Outcome  string // "done" (default) or "escalate"
	Summary  string // the worker's report
	Reason   string // why it escalated
	Evidence string // failing command output etc., for escalation
	InTurn   bool   // reported with ptm_finish: the worker's turn has yet to end
}

// Report outcomes.
const (
	OutcomeDone     = "done"
	OutcomeEscalate = "escalate"
)

// TurnEndReport is the report of a worker or consult whose turn ended without ptm_finish.
// last is the session's final message as ptm-link sent it (redacted and cut), or "": a
// consult's advice JSON is in it, so ParseAdvice still finds it.
func TurnEndReport(last string) Report {
	const note = "The worker's turn ended without ptm_finish; ptm verified the worktree."
	if strings.TrimSpace(last) == "" {
		return Report{Outcome: OutcomeDone, Summary: note}
	}
	return Report{Outcome: OutcomeDone, Summary: note + "\n\nIts final message:\n" + last}
}

// Failure triggers (spec §5.6 capability escalation).
const (
	TriggerWorker = "worker_escalated"
	TriggerVerify = "verify_exhausted"
	TriggerScope  = "scope_rejected"
	TriggerLaunch = "launch_failed"
	TriggerMerge  = "merge_failed"
	TriggerLost   = "run_lost"
	TriggerScript = "script_failed"
	TriggerReview = "review_rejected"
)

// Failure is why a run could not finish.
type Failure struct {
	Trigger  string
	Reason   string
	Evidence string
}

// Error codes recorded on runs.
const (
	ErrCodeMergeQueued = "MERGE_QUEUED"
	// ErrCodeAwaitingReview marks a verifying run that passed its checks but whose task has no
	// verify_cmds: nothing tested the change, so it waits for the user to review the diff
	// (ApprovalTaskKey) before it merges (PTM-420).
	ErrCodeAwaitingReview = "AWAITING_REVIEW"
)

func (o *Orchestrator) now() time.Time {
	if o.Now != nil {
		return o.Now().UTC()
	}
	return time.Now().UTC()
}

func ptr[T any](v T) *T { return &v }

// lockRun holds run id until the returned func is called (Orchestrator.LockRun).
func (o *Orchestrator) lockRun(id int64) func() {
	if o.LockRun == nil {
		return func() {}
	}
	return o.LockRun(id)
}

// moved reports whether err is the store refusing a run update because the run is no longer
// in the state (or has no longer the error code, or is already finished) the caller read:
// another event moved it first. Every state-changing UpdateRun is such a compare-and-set
// (ExpectState); a sweep that loses one skips the run.
func moved(err error) bool {
	var ae *model.AppError
	return errors.As(err, &ae) && ae.Code == model.ErrCodeConflict
}

// Dispatch routes and starts one task. A run that needs the user's approval is created
// awaiting_approval behind a for:user decision; Tick launches it once the user resolves it.
func (o *Orchestrator) Dispatch(ctx context.Context, req Request) (model.DispatchRun, error) {
	defer o.lockTask(req.Project, req.Task)()
	t, err := o.Store.Task(ctx, req.Project, req.Task)
	if err != nil {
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
	plan, err := o.pinnedPlan(ctx, t, req.Target, routeOpts{script: len(req.Script) > 0, explore: true})
	if err != nil {
		return model.DispatchRun{}, err
	}
	if plan.Deferred {
		return model.DispatchRun{}, model.NewAppError(model.ErrCodeConflict, fmt.Sprintf("cannot dispatch %s now (%s): %s", t.Key, plan.DeferCode, plan.DeferReason), "")
	}
	return o.start(ctx, t, plan, plan.Candidates[0], startOpts{parentBranch: req.ParentBranch, script: req.Script})
}

// routeOpts narrows a routing decision.
type routeOpts struct {
	script  bool
	band    int // exact band (Select's Band)
	minBand int
	exclude []Exclusion
	machine string // keep to this machine (where the committed work is)
	explore bool   // a first dispatch: the plan may start below the starting band (PTM-407)
	// freeOnly keeps to free models; onlineOnly to machines whose ptm-link is connected.
	freeOnly, onlineOnly bool
}

func (o *Orchestrator) route(ctx context.Context, t model.Task, ro routeOpts) (Plan, error) {
	in := RouteInput{Task: t, Now: o.now(), Script: ro.script, Band: ro.band, MinBand: ro.minBand, Exclude: ro.exclude,
		Explore: ro.explore && !ro.script && ro.band == 0, FreeOnly: ro.freeOnly}
	var err error
	if o.Packet != nil && !ro.script { // TPM pre-flight: size the packet the worker will get
		if pkt, err := o.Packet(ctx, t.ProjectKey, t.Key); err == nil {
			in.PacketTokens = EstimateTokens(pkt)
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
	if ro.onlineOnly {
		in.Machines = slices.DeleteFunc(in.Machines, func(m model.MachineCapabilities) bool { return !o.online(m.Machine) })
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
func (o *Orchestrator) fillCost(ctx context.Context, act *Action, settings model.DispatchSettings, plan Plan, c Candidate) error {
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
	act.SpentTodayUSD, err = o.Store.SpentUSD(ctx, o.now().UTC().Format("2006-01-02"))
	return err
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
	unattended bool
}

// start creates a run for candidate c and launches it, or parks it awaiting the user's approval.
func (o *Orchestrator) start(ctx context.Context, t model.Task, plan Plan, c Candidate, so startOpts) (model.DispatchRun, error) {
	settings, err := o.Store.Settings(ctx, t.ProjectKey)
	if err != nil {
		return model.DispatchRun{}, err
	}
	policy, err := NewPolicy(settings)
	if err != nil {
		return model.DispatchRun{}, err
	}
	act := Action{Class: ClassDispatchLeaf}
	switch {
	case plan.ExecutionMode == model.ExecScript:
		act = Action{Class: ClassScript, Command: so.script}
	case model.IsEscalationMove(so.move):
		act.Class = ClassEscalateStrong
	case so.move == model.MoveFailover:
		act.Class = ClassFailover
	case len(t.VerifyCmds) == 0 && so.role != model.RoleConsult:
		act.Class = ClassDispatchUnverified
	}
	active, err := o.Store.Runs(ctx, t.ProjectKey, "", true)
	if err != nil {
		return model.DispatchRun{}, err
	}
	act.ParallelRuns = 1
	for _, r := range active {
		if r.TaskKey != t.Key {
			act.ParallelRuns++
		}
	}
	if err := o.fillCost(ctx, &act, settings, plan, c); err != nil {
		return model.DispatchRun{}, err
	}
	d := policy.Evaluate(act)
	risk := d.Level
	gated := c.NeedsApproval || d.Gate == GateUserApproval || (d.Gate == GateConfirm && settings.Mode == model.DispatchSupervised)
	if c.NeedsApproval || d.Gate == GateUserApproval {
		risk = model.RiskR3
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
		Options: c.Profile.Options, AgentName: agent, RiskLevel: risk, Role: so.role, Move: so.move,
		ExploreFromBand: plan.ExploredFrom, Purpose: so.purpose,
	}
	if so.prev != nil {
		id := so.prev.ID
		if so.failover {
			in.FailoverFromRunID = &id
		} else {
			in.ParentRunID = &id
		}
		in.ParentBranch, in.TaskBranch = so.prev.ParentBranch, so.prev.TaskBranch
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
			_, _ = o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunCancelled),
				StatusNote: ptr("could not ask for the user's approval: " + err.Error()), ExpectState: model.RunAwaitingApproval})
			return model.DispatchRun{}, fmt.Errorf("ask for approval of run %d: %w", run.ID, err)
		}
		key, err := o.Store.Ask(ctx, t.ProjectKey, approvalQuestion(t, run, d))
		if err != nil {
			return drop(err)
		}
		parked, err := o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{ApprovalTaskKey: &key,
			StatusNote: ptr("waiting for the user's approval (" + key + ")"), ExpectState: model.RunAwaitingApproval})
		if err != nil {
			_ = o.Store.Withdraw(ctx, t.ProjectKey, key, "dispatch run "+itoa(run.ID)+" was dropped")
			return drop(err)
		}
		return parked, nil
	}
	if err := o.join(ctx, t, agent, c.Machine, so.role); err != nil {
		return model.DispatchRun{}, err
	}
	run, err := o.Store.CreateRun(ctx, in)
	if err != nil {
		if !o.agentHasActiveRun(ctx, t, agent) {
			_ = o.Store.Release(ctx, t.ProjectKey, t.Key, agent, "dispatch run could not be created")
		}
		return model.DispatchRun{}, err
	}
	return o.launch(ctx, run, t, so.prev)
}

// agentHasActiveRun reports whether an active worker run of t already uses agent. Two racing
// starts of one task pick the same agent name, and the database lets only one create its run
// (PTM-447): the loser must not release the claim, which is the winner's.
func (o *Orchestrator) agentHasActiveRun(ctx context.Context, t model.Task, agent string) bool {
	active, err := o.Store.Runs(ctx, t.ProjectKey, t.Key, true)
	if err != nil {
		return false
	}
	for _, r := range active {
		if r.Role == model.RoleWorker && r.AgentName == agent {
			return true
		}
	}
	return false
}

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

func approvalQuestion(t model.Task, run model.DispatchRun, d Decision) Question {
	what := fmt.Sprintf("%s/%s (%s effort, band %d) on %s", run.Provider, run.Model, orDefault(run.Effort, "default"), run.Band, run.Machine)
	if run.ExecutionMode == model.ExecScript {
		what = "a script on " + run.Machine
	}
	why := "it uses an expensive model (expense tier at or above the approval line, or unknown)"
	if run.RiskLevel != model.RiskR3 || d.Gate == GateUserApproval {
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

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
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
	keys, err := o.Store.Ancestors(ctx, project, task)
	if err != nil {
		return model.BranchChain{ParentBranch: explicitParent}
	}
	return model.ResolveBranchChain(keys, explicitParent)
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
	run, err := o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunLaunching), StatusNote: ptr(""), ErrorCode: ptr(""),
		ExpectState: run.State})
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
			TaskKey: t.Key, Branch: run.TaskBranch, ParentBranch: run.ParentBranch, Ancestors: chain.Ancestors, BaseBranch: chain.BaseBranch}, &wt)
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
	if isReview(run) && run.Adapter == adapterOpenAICompat {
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
	var h model.RunnerHandle
	res, err := o.cmd(ctx, run, model.LinkCmdRunnerLaunch, payload, &h)
	if err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: err.Error()})
	}
	if !res.OK {
		if res.ErrorCode == model.ErrCodeLinkUpdating {
			// Nothing started: the run waits, and Tick launches it once ptm-link has restarted.
			return o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunQueued), TaskBranch: &run.TaskBranch,
				ErrorCode: ptr(model.ErrCodeLinkUpdating), StatusNote: ptr("waiting for ptm-link on " + run.Machine + " to finish updating"),
				ExpectState: model.RunLaunching})
		}
		if IsRateLimitError(res.ErrorCode, res.Error) || IsTooLargeError(res.ErrorCode, res.Error) {
			return o.RateLimited(ctx, run.ID, res.Error, "")
		}
		return o.fail(ctx, run, Failure{Trigger: TriggerLaunch, Reason: cmdError(res)})
	}
	patch := model.DispatchRunPatch{State: ptr(model.RunRunning), ThreadID: &h.ExternalID, TaskBranch: &run.TaskBranch,
		StatusNote: ptr(""), ExpectState: model.RunLaunching}
	if h.ThreadURL != "" {
		patch.ThreadURL = &h.ThreadURL
	}
	if h.WorktreePath != "" && h.WorktreePath != repo.RootPath {
		worktree = h.WorktreePath
		if h.Branch != "" && h.Branch != run.ParentBranch {
			patch.TaskBranch = &h.Branch
		}
	}
	if worktree != "" {
		patch.WorktreePath = &worktree
	}
	out, err := o.Store.UpdateRun(ctx, run.ID, patch)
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
// profile (runner.Capabilities.WorkerMCP), so its launch needs a run-bound worker token.
func (o *Orchestrator) usesWorkerMCP(ctx context.Context, machine, adapter string) bool {
	machines, err := o.Store.Machines(ctx)
	if err != nil {
		return false
	}
	for _, m := range machines {
		if m.Machine != machine {
			continue
		}
		var caps []struct {
			Adapter   string `json:"adapter"`
			WorkerMCP bool   `json:"worker_mcp"`
		}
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
func createsOwnWorktree(adapter string) bool { return adapter == "t3" }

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
	if o.Packet != nil {
		p, err := o.Packet(ctx, t.ProjectKey, t.Key)
		if err != nil {
			return "", err
		}
		base = p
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

// handle rebuilds the runner handle of a launched run.
func handle(run model.DispatchRun) model.RunnerHandle {
	h := model.RunnerHandle{Adapter: run.Adapter, ExternalID: run.ThreadID, ThreadURL: run.ThreadURL,
		WorktreePath: run.WorktreePath, Branch: run.TaskBranch}
	if run.Adapter == "t3" && run.ThreadID != "" {
		h.SessionKey = "t3:" + run.ThreadID
	}
	return h
}

// cmd runs one link command for run on its machine and decodes a successful result into out.
func (o *Orchestrator) cmd(ctx context.Context, run model.DispatchRun, kind string, payload, out any) (model.LinkCommandResult, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return model.LinkCommandResult{}, err
	}
	res, err := o.Link.Run(ctx, run.Machine, model.LinkCommand{Kind: kind, ProjectKey: run.ProjectKey, TaskKey: run.TaskKey,
		RunID: run.ID, Payload: raw})
	if err != nil {
		return res, err
	}
	if res.OK && out != nil && len(res.Result) > 0 {
		if err := json.Unmarshal(res.Result, out); err != nil {
			return res, fmt.Errorf("%s result: %w", kind, err)
		}
	}
	return res, nil
}

func cmdError(res model.LinkCommandResult) string {
	msg := strings.TrimSpace(res.Error)
	if res.ErrorCode != "" {
		msg = res.ErrorCode + ": " + msg
	}
	if msg == "" {
		msg = "failed (" + orDefault(res.Status, "no status") + ")"
	}
	return msg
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

// WorkerFinished advances a run whose worker ended its turn or called ptm_finish.
func (o *Orchestrator) WorkerFinished(ctx context.Context, runID int64, rep Report) (model.DispatchRun, error) {
	ctx, run, leave, err := o.enter(ctx, runID)
	defer leave()
	if err != nil || model.RunStateTerminal(run.State) {
		return run, err
	}
	if run.Role == model.RoleConsult && rep.Outcome != OutcomeEscalate {
		return o.consultFinished(ctx, run, rep)
	}
	if rep.Outcome == OutcomeEscalate {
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
		if run, err = o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{Summary: &rep.Summary, ExpectState: run.State}); err != nil {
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
	run, err = o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunVerifying), TurnFinished: rep.InTurn, ExpectState: run.State})
	if err != nil {
		return run, err
	}
	return o.check(ctx, run, t)
}

// check commits what the worker left and verifies it.
func (o *Orchestrator) check(ctx context.Context, run model.DispatchRun, t model.Task) (model.DispatchRun, error) {
	if err := o.checkpoint(ctx, run, t, "checkpoint"); err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "checkpoint commit failed: " + err.Error()})
	}
	v, err := o.verify(ctx, run, t)
	if err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "verification could not run: " + err.Error()})
	}
	return o.verified(ctx, run, t, v)
}

// verified takes the step after verification: back to the worker, to a reviewer, or the merge.
func (o *Orchestrator) verified(ctx context.Context, run model.DispatchRun, t model.Task, v verifyResult) (model.DispatchRun, error) {
	if !v.passed() {
		return o.verifyFailed(ctx, run, v.text(), v.Scope.Status == "failed", strings.Join(v.Scope.OutOfScope, ", "))
	}
	if needsReview(t) {
		return o.startReview(ctx, run, t)
	}
	return o.merge(ctx, run, t)
}

// needsReview reports whether a worker's change must be reviewed before it merges: its task has
// no verify_cmds, so verification checked only the file scope and nothing ran the change.
func needsReview(t model.Task) bool {
	for _, c := range t.VerifyCmds {
		if strings.TrimSpace(c) != "" {
			return false
		}
	}
	return true
}

// reviewTitle is the title of the decision awaitReview raises for a run.
func reviewTitle(run model.DispatchRun) string {
	return fmt.Sprintf("Review run %d's change to %s before it merges?", run.ID, run.TaskKey)
}

// awaitReview parks a checked-in, scope-verified run whose task has no verify_cmds behind a
// for:user review of its diff. The run stays verifying with ErrCodeAwaitingReview; Tick merges
// it once the user resolves the review and stops it if they cancel the review. notes says what
// the automated reviewer (PTM-428) found, or why there was none.
func (o *Orchestrator) awaitReview(ctx context.Context, run model.DispatchRun, t model.Task, notes string) (model.DispatchRun, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Dispatch run %d (%s/%s %s, band %d on %s) finished %s (%s), and it passed the file-scope check. "+
		"The task has no verify_cmds, so nothing tested the change: ptm will not merge it until you review the diff.\n\n",
		run.ID, orDefault(run.Provider, "-"), orDefault(run.Model, "-"), orDefault(run.Effort, "default"), run.Band, run.Machine, t.Key, t.Title)
	fmt.Fprintf(&b, "The change is committed on branch %s", run.TaskBranch)
	if run.WorktreePath != "" {
		fmt.Fprintf(&b, " (worktree %s on %s)", run.WorktreePath, run.Machine)
	}
	fmt.Fprintf(&b, ". Review it with: git diff %s...%s", run.ParentBranch, run.TaskBranch)
	if run.ThreadURL != "" {
		fmt.Fprintf(&b, "\nWorker thread: %s", run.ThreadURL)
	}
	if s := strings.TrimSpace(run.Summary); s != "" {
		if len(s) > 2000 {
			s = s[:2000] + "\n…[truncated]"
		}
		b.WriteString("\n\nThe worker's report:\n" + s)
	}
	if ac := strings.TrimSpace(t.AcceptanceCriteria); ac != "" {
		b.WriteString("\n\nAcceptance criteria:\n" + ac)
	}
	if n := strings.TrimSpace(notes); n != "" {
		b.WriteString("\n\nAutomated review: " + clip(n, 2500))
	}
	b.WriteString("\n\nResolve this to merge the change into " + run.ParentBranch + " and complete " + t.Key +
		"; cancel it to stop the run, keep the branch, and decide what happens next.")
	// Claim the run for the user's review before asking, so two routes to the same fallback (a
	// reviewer's report and Tick's checkReviewer) never raise the review twice.
	run, err := o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{ErrorCode: ptr(ErrCodeAwaitingReview), ApprovalTaskKey: ptr(""),
		ExpectState: run.State, ExpectErrorCode: &run.ErrorCode})
	if err != nil {
		return run, err
	}
	key, err := o.Store.Ask(ctx, run.ProjectKey, Question{
		Title:   reviewTitle(run),
		Context: b.String(),
		Options: []string{"Approve: resolve this decision to merge", "Reject: cancel this decision"},
		Blocks:  []string{t.Key},
	})
	if err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "could not ask for a review: " + err.Error()})
	}
	return o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{ApprovalTaskKey: &key,
		StatusNote:  ptr("checks passed; no verify_cmds, so waiting for the user's review of the diff (" + key + ")"),
		ExpectState: run.State, ExpectErrorCode: ptr(ErrCodeAwaitingReview)})
}

// checkReview merges a run awaiting review once the user resolved the review, and stops it if
// they cancelled it: the task goes back to todo and the user decides what happens next.
func (o *Orchestrator) checkReview(ctx context.Context, run model.DispatchRun) error {
	if run.ApprovalTaskKey == "" {
		return nil
	}
	rv, err := o.Store.Task(ctx, run.ProjectKey, run.ApprovalTaskKey)
	if err != nil {
		return err
	}
	switch rv.Status {
	case model.StatusDone:
		if rv.OwnerRole != model.OwnerUser {
			// An agent closed the review (the user had handed it to agents, PTM-521): that is
			// not an approval, so say so on the run instead of waiting in silence.
			note := fmt.Sprintf("%s was completed with owner %s, not by the user, so ptm does not merge on it: set its owner back to "+
				"User to approve the change as the user, or cancel the run", rv.Key, orDefault(string(rv.OwnerRole), "agent"))
			if run.StatusNote != note {
				_, err := o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{StatusNote: &note,
					ExpectState: run.State, ExpectErrorCode: ptr(ErrCodeAwaitingReview)})
				return err
			}
			return nil
		}
		t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
		if err != nil {
			return err
		}
		_, err = o.merge(ctx, run, t)
		return err
	case model.StatusCancelled:
		reason := "the user rejected the change in review (" + rv.Key + " cancelled)"
		if r := strings.TrimSpace(rv.Resolution); r != "" {
			reason += ": " + r
		}
		_, err := o.giveUp(ctx, run, Failure{Trigger: TriggerReview, Reason: reason}, "")
		return err
	}
	return nil
}

// checkpoint commits the worktree's changes; nothing to commit is fine.
func (o *Orchestrator) checkpoint(ctx context.Context, run model.DispatchRun, t model.Task, why string) error {
	if run.WorktreePath == "" {
		return nil
	}
	// The engine never adds blindly: commit exactly the paths the worktree has changed. It still
	// refuses secrets.
	var st struct {
		Staged, Unstaged []struct {
			Path     string `json:"path"`
			OrigPath string `json:"orig_path"`
		}
		Untracked, Conflicted []string
	}
	res, err := o.cmd(ctx, run, model.LinkCmdGitStatus, model.GitStatusPayload{Agent: run.AgentName, Dir: run.WorktreePath}, &st)
	if err != nil {
		return err
	}
	if !res.OK {
		return errors.New(cmdError(res))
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
		add(c.OrigPath) // a rename's old path
	}
	for _, p := range append(st.Untracked, st.Conflicted...) {
		add(p)
	}
	if len(files) == 0 {
		return nil
	}
	res, err = o.cmd(ctx, run, model.LinkCmdGitCommit, model.GitCommitPayload{Agent: run.AgentName, WorktreeDir: run.WorktreePath,
		TaskKey: t.Key, TaskTitle: t.Title, Files: files, Message: fmt.Sprintf("%s: %s (dispatch run %d)", t.Key, why, run.ID)}, nil)
	if err != nil {
		return err
	}
	if !res.OK && res.ErrorCode != "NOTHING_TO_COMMIT" {
		return errors.New(cmdError(res))
	}
	return nil
}

// verifyResult mirrors internal/link/verify.Result.
type verifyResult struct {
	Status   string `json:"status"`
	Passed   bool   `json:"passed"`
	Commands []struct {
		Cmd      string `json:"cmd"`
		Status   string `json:"status"`
		ExitCode int    `json:"exit_code"`
		Excerpt  string `json:"excerpt"`
	} `json:"commands"`
	Scope struct {
		Policy     string   `json:"policy"`
		Status     string   `json:"status"`
		Reason     string   `json:"reason"`
		OutOfScope []string `json:"out_of_scope"`
	} `json:"scope"`
}

func (v verifyResult) passed() bool { return v.Passed || v.Status == "no_checks" }

func (v verifyResult) text() string {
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

func (o *Orchestrator) verify(ctx context.Context, run model.DispatchRun, t model.Task) (verifyResult, error) {
	var v verifyResult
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
	run, err := o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{VerifyAttempts: &attempts, ExpectState: run.State})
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
	return o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunRunning),
		StatusNote:  ptr(fmt.Sprintf("verify failed (%d/%d), sent back to the worker", attempts, settings.MaxVerifyRetries+1)),
		ExpectState: run.State})
}

// mergeResult mirrors internal/link/git.MergeResult.
type mergeResult struct {
	Status    string `json:"status"`
	CommitSHA string `json:"commit_sha"`
	ShortSHA  string `json:"short_sha"`
	Pushed    bool   `json:"pushed"`
	Conflict  *struct {
		Summary string `json:"summary"`
		Files   []struct {
			Path string `json:"path"`
		} `json:"files"`
	} `json:"conflict"`
	Verify *struct {
		Status     string   `json:"status"`
		Summary    string   `json:"summary"`
		FailedCmd  string   `json:"failed_cmd"`
		Excerpt    string   `json:"excerpt"`
		OutOfScope []string `json:"out_of_scope"`
	} `json:"verify"`
	CleanupWarning string `json:"cleanup_warning"`
	PRNumber       int    `json:"pr_number"`
	PRURL          string `json:"pr_url"`
	PRRepo         string `json:"pr_repo"`
}

// Merge statuses from internal/link/git.
const (
	mergePROpened     = "pr_opened"
	mergeMerged       = "merged"
	mergeQueued       = "queued"
	mergeConflict     = "conflict"
	mergeVerifyFailed = "verify_failed"
)

func (o *Orchestrator) merge(ctx context.Context, run model.DispatchRun, t model.Task) (model.DispatchRun, error) {
	run, err := o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunMerging), ErrorCode: ptr(""),
		ExpectState: run.State, ExpectErrorCode: &run.ErrorCode})
	if err != nil {
		return run, err
	}
	res, m, err := o.gitMerge(ctx, run, t)
	return o.afterMerge(ctx, run, t, res, m, err)
}

// gitMerge runs git.merge for run.
func (o *Orchestrator) gitMerge(ctx context.Context, run model.DispatchRun, t model.Task) (res model.LinkCommandResult, m mergeResult, err error) {
	strategy, title, body := o.mergeStrategy(ctx, t)
	chain := o.runChain(ctx, run)
	res, err = o.cmd(ctx, run, model.LinkCmdGitMerge, model.GitMergePayload{Agent: run.AgentName, WorktreeDir: run.WorktreePath,
		Branch: run.TaskBranch, ParentBranch: run.ParentBranch, TaskKey: t.Key,
		RepoDir: o.machineRepo(ctx, run.ProjectKey, run.Machine).RootPath, Head: o.checkedHead(ctx, run),
		RemoveUnmanaged: o.runnerMadeWorktree(ctx, run), Strategy: strategy, PRTitle: title, PRBody: body,
		Ancestors: chain.Ancestors, BaseBranch: chain.BaseBranch}, &m)
	return res, m, err
}

// gitResume runs git.resume for run.
func (o *Orchestrator) gitResume(ctx context.Context, run model.DispatchRun, t model.Task) (res model.LinkCommandResult, m mergeResult, err error) {
	strategy, title, body := o.mergeStrategy(ctx, t)
	chain := o.runChain(ctx, run)
	res, err = o.cmd(ctx, run, model.LinkCmdGitResume, model.GitResumePayload{Agent: run.AgentName, WorktreeDir: run.WorktreePath,
		Branch: run.TaskBranch, ParentBranch: run.ParentBranch, TaskKey: t.Key,
		RepoDir: o.machineRepo(ctx, run.ProjectKey, run.Machine).RootPath, Head: o.checkedHead(ctx, run),
		RemoveUnmanaged: o.runnerMadeWorktree(ctx, run), Strategy: strategy, PRTitle: title, PRBody: body,
		Ancestors: chain.Ancestors, BaseBranch: chain.BaseBranch}, &m)
	return res, m, err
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

func (o *Orchestrator) resumeMerge(ctx context.Context, run model.DispatchRun, rep Report) (model.DispatchRun, error) {
	t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey)
	if err != nil {
		return run, err
	}
	run, err = o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunMerging), TurnFinished: rep.InTurn, ExpectState: model.RunResolvingConflict})
	if err != nil {
		return run, err
	}
	res, m, err := o.gitResume(ctx, run, t)
	return o.afterResume(ctx, run, t, res, m, err)
}

// afterResume is afterMerge for a resumed merge.
func (o *Orchestrator) afterResume(ctx context.Context, run model.DispatchRun, t model.Task, res model.LinkCommandResult, m mergeResult, err error) (model.DispatchRun, error) {
	if err == nil && res.OK && m.Status == mergeConflict {
		// Still conflicted: the turn counts as a failed attempt, so a worker that cannot resolve
		// it is not asked forever. The paused merge cannot be checkpointed for a successor, so
		// the user gets it.
		attempts := run.VerifyAttempts + 1
		if run, err = o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{VerifyAttempts: &attempts, ExpectState: run.State}); err != nil {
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
func conflictText(run model.DispatchRun, m mergeResult) string {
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

func (o *Orchestrator) afterMerge(ctx context.Context, run model.DispatchRun, t model.Task, res model.LinkCommandResult, m mergeResult, err error) (model.DispatchRun, error) {
	if err != nil {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: err.Error()})
	}
	if !res.OK {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: cmdError(res)})
	}
	switch m.Status {
	case mergeMerged:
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
	case mergePROpened:
		return o.awaitPR(ctx, run, t, m)
	case mergeQueued:
		return o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{ErrorCode: ptr(ErrCodeMergeQueued),
			StatusNote: ptr("waiting for the merge turn on " + run.ParentBranch), ExpectState: model.RunMerging})
	case mergeConflict:
		text := conflictText(run, m)
		if run.Band <= 2 {
			return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "merge conflict on a small-model band", Evidence: text})
		}
		// Delivered before the state says the worker is resolving: until then its last turn still
		// reads as finished, which a poll would take for the conflict being resolved.
		if err := o.deliver(ctx, run, text); err != nil {
			return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "could not deliver the conflict packet: " + err.Error(), Evidence: text})
		}
		return o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunResolvingConflict),
			StatusNote: ptr("merge conflict sent to the worker"), ExpectState: model.RunMerging})
	case mergeVerifyFailed:
		ex := ""
		scope := ""
		if m.Verify != nil {
			ex = strings.TrimSpace(fmt.Sprintf("$ %s\n%s\n%s", m.Verify.FailedCmd, m.Verify.Excerpt, m.Verify.Summary))
			scope = strings.Join(m.Verify.OutOfScope, ", ")
		}
		return o.verifyFailed(ctx, run, "after merging "+run.ParentBranch+":\n"+ex, false, scope)
	}
	return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "merge ended " + orDefault(m.Status, "without a status")})
}

// succeed finishes a run and its task.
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
func (o *Orchestrator) awaitPR(ctx context.Context, run model.DispatchRun, t model.Task, m mergeResult) (model.DispatchRun, error) {
	if m.PRRepo == "" || m.PRNumber <= 0 {
		return o.fail(ctx, run, Failure{Trigger: TriggerMerge, Reason: "the merge opened a pull request but did not say which"})
	}
	note := fmt.Sprintf("opened pull request %s for %s; the task completes when it merges", orDefault(m.PRURL, fmt.Sprintf("%s#%d", m.PRRepo, m.PRNumber)), run.ParentBranch)
	if err := o.Store.AwaitPR(ctx, t.ProjectKey, t.Key, run.AgentName, PullRequest{Repo: m.PRRepo, Number: m.PRNumber, URL: m.PRURL},
		runResolution(run, note)); err != nil {
		return o.landed(ctx, run, t, note, fmt.Errorf("await pull request for %s: %w", t.Key, err))
	}
	_ = o.Store.Release(ctx, t.ProjectKey, "", run.AgentName, "")
	return o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunSucceeded), StatusNote: &note, ErrorCode: ptr(""),
		ExpectState: run.State})
}

func (o *Orchestrator) succeed(ctx context.Context, run model.DispatchRun, t model.Task, note string) (model.DispatchRun, error) {
	resolution := runResolution(run, note)
	if err := o.Store.Complete(ctx, t.ProjectKey, t.Key, run.AgentName, resolution); err != nil {
		return o.landed(ctx, run, t, note, fmt.Errorf("complete %s: %w", t.Key, err))
	}
	_ = o.Store.Release(ctx, t.ProjectKey, "", run.AgentName, "")
	return o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunSucceeded), StatusNote: &note, ErrorCode: ptr(""),
		ExpectState: run.State})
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

// giveUpTitle is the title of the decision giveUp raises for a task.
func giveUpTitle(task string) string {
	return fmt.Sprintf("Dispatch of %s failed: how should it continue?", task)
}

// giveUp stops automated work on the task: the run fails, the task goes back to todo, and the
// user decides what happens next.
func (o *Orchestrator) giveUp(ctx context.Context, run model.DispatchRun, f Failure, history string) (model.DispatchRun, error) {
	summary := fmt.Sprintf("%s: %s", f.Trigger, f.Reason)
	run, err := o.Store.UpdateRun(ctx, run.ID, model.DispatchRunPatch{State: ptr(model.RunFailed), ErrorCode: ptr(strings.ToUpper(f.Trigger)),
		StatusNote: &summary, ExpectState: run.State})
	if err != nil {
		return run, err
	}
	if t, err := o.Store.Task(ctx, run.ProjectKey, run.TaskKey); err == nil {
		holder := o.holder(ctx, t, run)
		_ = o.Store.Release(ctx, run.ProjectKey, run.TaskKey, holder, "dispatch stopped: "+f.Trigger)
		if run.AgentName != holder {
			_ = o.Store.Release(ctx, run.ProjectKey, "", run.AgentName, "")
		}
	}
	ctxText := fmt.Sprintf("Automated work on %s stopped. Run %d (%s/%s %s, band %d on %s) ended with %s.\n\nReason: %s",
		run.TaskKey, run.ID, run.Provider, run.Model, run.Effort, run.Band, run.Machine, f.Trigger, f.Reason)
	if f.Evidence != "" {
		ev := f.Evidence
		if len(ev) > 2000 {
			ev = ev[:2000] + "\n…[truncated]"
		}
		ctxText += "\n\nEvidence:\n" + ev
	}
	if history != "" {
		ctxText += "\n\nWhat was tried:\n" + history
	}
	if run.WorktreePath != "" {
		ctxText += fmt.Sprintf("\n\nWork so far is committed on branch %s (%s).", run.TaskBranch, run.WorktreePath)
	}
	if _, err := o.Store.Ask(ctx, run.ProjectKey, Question{
		Title:   giveUpTitle(run.TaskKey),
		Context: ctxText,
		Options: []string{"Refine or split the task, then dispatch it again", "Dispatch it at a stronger band", "Take it over by hand", "Drop it"},
		Blocks:  []string{run.TaskKey},
	}); err != nil {
		return run, err
	}
	return run, nil
}
