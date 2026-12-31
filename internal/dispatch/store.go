package dispatch

import (
	"context"

	"ptm/internal/model"
)

// Store is what the orchestrator reads and writes. orchstore.Store implements it.
type Store interface {
	RunLedger
	TaskWorkflow
	RoutingSnapshot
	DecisionQueue
	CostQuota
}

// RunLedger reads and writes the runs and what is recorded against them.
type RunLedger interface {
	// Runs lists runs newest first; project "" means all the user's projects.
	Runs(ctx context.Context, project, task string, activeOnly bool) ([]model.DispatchRun, error)
	Run(ctx context.Context, id int64) (model.DispatchRun, error)
	CreateRun(ctx context.Context, in model.NewDispatchRun) (model.DispatchRun, error)
	// StartRun creates a run and claims it (ClaimRun), or does neither.
	StartRun(ctx context.Context, in model.NewDispatchRun) (model.DispatchRun, error)
	// ClaimRun joins the run's agent (no session yet) and starts the run's task as it. A
	// consult's agent claims nothing: it only joins, so its launched session's hooks reach the run.
	ClaimRun(ctx context.Context, id int64) (model.DispatchRun, error)
	UpdateRun(ctx context.Context, id int64, p model.DispatchRunPatch) (model.DispatchRun, error)
	// LastCommand is the link command of one of kinds sent last for a run, or nil if none was.
	LastCommand(ctx context.Context, runID int64, kinds ...string) (*model.LinkCommand, error)
	// MarkEscalated records that run failed for its model's capability, so its attempt closes
	// as escalated, not released, and counts against its band.
	MarkEscalated(ctx context.Context, runID int64, reason string) error
	// TakeFinishedTurn reports, once, that the run's worker called ptm_finish in the turn that
	// just ended.
	TakeFinishedTurn(ctx context.Context, runID int64) (bool, error)
	// RecordRunUsage records the token usage runner.inspect reported for a hookless run: its
	// running total, of which only the growth since the last call is counted.
	RecordRunUsage(ctx context.Context, runID int64, usage model.UsageDelta) error
	// AgentSpawnsSince counts top-level agent-initiated worker runs in project created at or
	// after sinceISO, returning the count and the oldest matching created_at.
	AgentSpawnsSince(ctx context.Context, project, sinceISO string) (count int, oldestAt string, err error)
}

// TaskWorkflow moves tasks through their work, as the agent of a run.
type TaskWorkflow interface {
	Task(ctx context.Context, project, key string) (model.Task, error)
	ProjectRoot(ctx context.Context, project string) (string, error)
	// Ready lists a project's unblocked, unclaimed, up-to-date agent leaves, most urgent first.
	Ready(ctx context.Context, project string) ([]model.Task, error)
	// Release hands task back to todo if agent holds it, and removes agent from the team.
	Release(ctx context.Context, project, task, agent, reason string) error
	// Complete closes task; one that is done already stays as it is.
	Complete(ctx context.Context, project, task, agent, resolution string) error
	// AwaitPR stores resolution and blocks task until pr merges; ptm then completes it. A task
	// that waits on pr already stays as it is.
	AwaitPR(ctx context.Context, project, task, agent string, pr PullRequest, resolution string) error
	Comment(ctx context.Context, project, task, body string) error
	// MergeStrategy is the project's merge strategy: model.MergeDirect or model.MergePR.
	MergeStrategy(ctx context.Context, project string) (string, error)
	// Ancestors lists the branches of the tasks above task, nearest parent first.
	Ancestors(ctx context.Context, project, task string) ([]model.BranchAncestor, error)
	// NotifyAgent sends a ptm system message directly to one live team agent.
	NotifyAgent(ctx context.Context, project, toAgent, taskKey, body string, wake bool) (bool, error)
}

// RoutingSnapshot is what routing decides on.
type RoutingSnapshot interface {
	Settings(ctx context.Context, project string) (model.DispatchSettings, error)
	// AutoProjects lists the keys of the projects whose dispatch mode is auto and not paused.
	AutoProjects(ctx context.Context) ([]string, error)
	Profiles(ctx context.Context, project string) ([]model.ModelProfile, error)
	Health(ctx context.Context) ([]model.ProviderHealth, error)
	Machines(ctx context.Context) ([]model.MachineCapabilities, error)
	Agents(ctx context.Context, project string) ([]model.Agent, error)
	// IsDispatchedAgent reports whether agent belongs to any dispatch run (active or historical).
	IsDispatchedAgent(ctx context.Context, agent string) (bool, error)
}

// DecisionQueue raises for:user decisions and closes those that no longer matter.
type DecisionQueue interface {
	// Ask creates a for:user decision that Blocks wait on and returns its key.
	Ask(ctx context.Context, project string, q Question) (string, error)
	// Withdraw cancels an open decision the orchestrator raised about task, because the user
	// cancelled what it was about. Only the user's own controls call it.
	Withdraw(ctx context.Context, project, task, key, reason string) error
	// Answer resolves an open decision the orchestrator raised with the user's answer, because
	// the user acted on it through their own controls (a retry answers "how should it continue?").
	Answer(ctx context.Context, project, key, answer string) error
}

// CostQuota knows what was spent and which quota pools need rest.
type CostQuota interface {
	// CoolPool puts a quota pool (model.QuotaPool) in cooldown until resumeAt ("" = default).
	CoolPool(ctx context.Context, pool, note, resumeAt string) error
	// SpendOn is the list-price cost of the user's model usage on day (YYYY-MM-DD, UTC), and the
	// usage it leaves out because it has no price.
	SpendOn(ctx context.Context, day string) (model.DaySpend, error)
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
