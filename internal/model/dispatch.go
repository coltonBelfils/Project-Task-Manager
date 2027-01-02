package model

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // America/Los_Angeles quota resets work without a system zoneinfo
)

// Dispatch modes (project_settings.mode). manual is the safe default: nothing runs unless the
// user starts it.
const (
	DispatchManual     = "manual"
	DispatchSupervised = "supervised"
	DispatchAuto       = "auto"
)

// Capability ladder (PTM-319). A band orders provider/model/effort candidates by capability:
// band 1 is the cheapest useful agent, band 9 the strongest. Candidates in one band are equal
// choices; the router picks among them by quota headroom. Band 0 is a script run with no
// model. model_profiles places each provider/model/effort in a band, and PTM-320
// recalibrates placements from observed outcomes.
const (
	BandScript = 0
	BandMin    = 1
	BandMax    = 9

	// DefaultConsultBand is where a failed run's diagnosis consult goes (PTM-318).
	DefaultConsultBand = 6
	// DefaultReviewBandOffset is how many bands above the worker its reviewer runs (PTM-428).
	DefaultReviewBandOffset = 2
	// MaxReviewBandOffset bounds review_band_offset.
	MaxReviewBandOffset = 8
	// DefaultRunBand is used when a run names no band.
	DefaultRunBand = 4
)

// Expense ladder (PTM-319). A tier says what a candidate costs to run, independently of its
// band: 0 is a free provider, 1 the cheapest paid use, 5 the most expensive. It decides which
// runs the user approves first; a candidate with no tier is asked about.
const (
	ExpenseFree = 0
	ExpenseMax  = 5
	// DefaultApproveFromExpense: runs at this tier or above need the user's approval (R3).
	DefaultApproveFromExpense = 5
	// DefaultAgentApproveFromExpense: agent-spawned runs at this tier or above need the user's
	// approval (E0-E3 run autonomously; E4, E5 and unknown tiers ask). 0 asks even for E0.
	DefaultAgentApproveFromExpense  = 4
	DefaultAgentMaxActiveRuns       = 3
	DefaultAgentMaxSpawnsPerHour    = 10
	DefaultAgentMaxPendingApprovals = 3
)

// ValidBand reports whether b is a model band (1..9), or also the script band 0.
func ValidBand(b int, allowScript bool) bool {
	return (b >= BandMin && b <= BandMax) || (allowScript && b == BandScript)
}

// Reasoning effort levels. Adapters translate them to each provider's option
// (Claude effort, Antigravity thought_level, Codex reasoningEffort). "" means the
// provider's default.
const (
	EffortLow    = "low"
	EffortMedium = "medium"
	EffortHigh   = "high"
	EffortXHigh  = "xhigh"
	EffortMax    = "max"
)

// ValidEffort reports whether e is a known effort level or "".
func ValidEffort(e string) bool {
	switch e {
	case "", EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax:
		return true
	}
	return false
}

// PerModelQuotaProviders meter each model separately (cooldown_scope per_model): a 429 on one
// Groq model leaves the provider's other models usable. Groq's limits are organization-wide
// (shared by every key and user of the org) but still independent per model, so per_model holds. Every other provider shares one limit
// across its models (per_org). Seeded quota envelopes say the same in cooldown_scope.
var PerModelQuotaProviders = map[string]bool{"groq": true, "ovh": true, "zai": true}

// QuotaPool names the usage limit a provider/model draws on, which is the key for
// provider_health cooldowns. Antigravity meters Gemini models and partner (Claude, GPT)
// models separately, so a Gemini rate limit does not stop Claude-through-Antigravity.
// Per-model providers (PerModelQuotaProviders) get one pool per model: "provider:slug".
func QuotaPool(provider, modelSlug string) string {
	if provider == "antigravity" {
		if strings.HasPrefix(modelSlug, "claude-") || strings.HasPrefix(modelSlug, "gpt-") {
			return "antigravity:partner"
		}
		return "antigravity:gemini"
	}
	if PerModelQuotaProviders[strings.ToLower(provider)] && modelSlug != "" {
		return provider + ":" + modelSlug
	}
	return provider
}

// Quota envelope reset zones and cooldown scopes.
const (
	QuotaResetUTC     = "UTC"
	QuotaResetPacific = "America/Los_Angeles"
	CooldownPerModel  = "per_model"
	CooldownPerOrg    = "per_org"
)

// QuotaEnvelope is a free-tier profile's published limits, stored under "quota" in the
// profile's capabilities_json (PTM-308). Zero means unknown or unlimited. Reset is the zone
// whose midnight resets the daily limits (UTC or America/Los_Angeles).
type QuotaEnvelope struct {
	RPM           int    `json:"rpm,omitempty"`
	RPD           int    `json:"rpd,omitempty"`
	TPM           int    `json:"tpm,omitempty"`
	TPD           int    `json:"tpd,omitempty"`
	Reset         string `json:"reset,omitempty"`
	CooldownScope string `json:"cooldown_scope,omitempty"`
}

// QuotaOf reads the quota envelope from a profile's capabilities JSON; ok is false without one.
func QuotaOf(capabilities json.RawMessage) (QuotaEnvelope, bool) {
	var c struct {
		Quota *QuotaEnvelope `json:"quota"`
	}
	if len(capabilities) == 0 || json.Unmarshal(capabilities, &c) != nil || c.Quota == nil {
		return QuotaEnvelope{}, false
	}
	return *c.Quota, true
}

// NextReset returns the first midnight after now in the envelope's reset zone (UTC when unset
// or unknown), in UTC.
func (q QuotaEnvelope) NextReset(now time.Time) time.Time {
	loc := time.UTC
	if q.Reset != "" && q.Reset != QuotaResetUTC {
		if l, err := time.LoadLocation(q.Reset); err == nil {
			loc = l
		}
	}
	t := now.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc).UTC()
}

// Execution modes of a dispatch run.
const (
	ExecScript      = "script"
	ExecSingleAgent = "single_agent"
)

// Risk levels of the autonomy gradient (spec §5.7).
const (
	RiskR0 = "R0" // autonomous, silent
	RiskR1 = "R1" // autonomous with live visibility
	RiskR2 = "R2" // soft configurable gate
	RiskR3 = "R3" // hard for:user gate
)

// Dispatch run states (spec §5.5).
const (
	RunQueued            = "queued"
	RunAwaitingApproval  = "awaiting_approval"
	RunLaunching         = "launching"
	RunRunning           = "running"
	RunVerifying         = "verifying"
	RunMerging           = "merging"
	RunResolvingConflict = "resolving_conflict"
	RunEscalating        = "escalating"
	RunFailingOver       = "failing_over"
	RunPausedRateLimit   = "paused_rate_limit"
	RunOrphaned          = "orphaned"
	RunSucceeded         = "succeeded"
	RunFailed            = "failed"
	RunCancelled         = "cancelled"
)

// RunPhase says what a run waits for within its state; "" means it is being worked on (or the
// state itself says what it waits for). An error code, by contrast, only says why a run failed.
type RunPhase string

// Dispatch run phases, each within the one state PhaseState gives.
const (
	// PhaseLinkUpdating: ptm-link refused the launch while it updates itself (PTM-449).
	PhaseLinkUpdating RunPhase = "link_updating"
	// PhaseReviewing: the checks passed, but the task has no verify_cmds, so a reviewer run
	// reviews the change (PTM-428).
	PhaseReviewing RunPhase = "reviewing"
	// PhaseAwaitingReview: the user reviews that change (ReviewTaskKey) before it merges (PTM-420).
	PhaseAwaitingReview RunPhase = "awaiting_review"
	// PhaseMergeQueued: another branch holds the merge turn on the parent branch.
	PhaseMergeQueued RunPhase = "merge_queued"
)

// PhaseState is the state a phase belongs to, or "" for an unknown phase.
func PhaseState(p RunPhase) string {
	switch p {
	case PhaseLinkUpdating:
		return RunQueued
	case PhaseReviewing, PhaseAwaitingReview:
		return RunVerifying
	case PhaseMergeQueued:
		return RunMerging
	}
	return ""
}

// RunMeta is what the orchestrator remembers about a run beyond its state. Status notes are
// for people: nothing reads them to decide what to do.
type RunMeta struct {
	// ResumedOnce: the interrupted worker was resumed in place during its current turn, so the
	// next interruption relaunches it.
	ResumedOnce bool `json:"resumed_once,omitempty"`
	// OfflineSince is when the run's machine was seen to have left, while it is away.
	OfflineSince string `json:"offline_since,omitempty"`
	// AwayTaskKey is the decision that asks the user about a machine that stays away.
	AwayTaskKey string `json:"away_task_key,omitempty"`
	// AwaitCommand is the link command whose result an interrupted step waits for.
	AwaitCommand string `json:"await_command,omitempty"`
	// MergePaused: a merge stopped on conflicts is still open in the run's worktree.
	MergePaused bool `json:"merge_paused,omitempty"`
	// ReviewRound counts the finishes of a worker that went to a reviewer; a reviewer run has
	// the round it reviews.
	ReviewRound int `json:"review_round,omitempty"`
	// ReviewVerdict is a reviewer run's verdict.
	ReviewVerdict string `json:"review_verdict,omitempty"`
	// ReadOnly marks a verification run that must not edit the repository and tears down without
	// merging or triggering an empty-diff reviewer.
	ReadOnly bool `json:"read_only,omitempty"`
}

// RunStateTerminal reports whether a dispatch run state is final.
func RunStateTerminal(s string) bool {
	return s == RunSucceeded || s == RunFailed || s == RunCancelled
}

// ValidRunState reports whether s is a known dispatch run state.
func ValidRunState(s string) bool {
	switch s {
	case RunQueued, RunAwaitingApproval, RunLaunching, RunRunning, RunVerifying, RunMerging,
		RunResolvingConflict, RunEscalating, RunFailingOver, RunPausedRateLimit,
		RunOrphaned, RunSucceeded, RunFailed, RunCancelled:
		return true
	}
	return false
}

// Dispatch run roles: a worker does the task; a consult diagnoses a failure, read-only (PTM-318).
const (
	RoleWorker  = "worker"
	RoleConsult = "consult"
)

// Dispatch run moves: how a run relates to its parent run (ParentRunID or FailoverFromRunID).
// Escalation moves (jump, lateral) count against max_escalations; failover against
// max_failovers. PTM-320 compares a run's band and model company with its parent's.
const (
	MoveNone        = ""             // a first attempt
	MoveTriageRetry = "triage_retry" // same band after an environment or flaky failure
	MoveConsult     = "consult"      // the diagnosis consult itself
	MovePlanRetry   = "plan_retry"   // the original band again, with the consult's plan
	MoveJump        = "jump"         // up to the band the consult recommended
	MoveLateral     = "lateral"      // another company's model, same band or one away
	MoveFailover    = "failover"     // rate limit: same band, another quota pool, continuing the committed work
	MoveResume      = "resume"       // relaunched in place after a pause or a lost handle
)

// Dispatch run purposes: what a consult is for. "" is a failure diagnosis; PurposeReview is a
// read-only review of a worker's diff before it merges, when its task has no verify_cmds (PTM-428).
const PurposeReview = "review"

// ValidRunPurpose reports whether p is a dispatch run purpose.
func ValidRunPurpose(p string) bool { return p == "" || p == PurposeReview }

// ValidRunRole reports whether r is a dispatch run role ("" means worker).
func ValidRunRole(r string) bool { return r == "" || r == RoleWorker || r == RoleConsult }

// ValidRunMove reports whether m is a dispatch run move.
func ValidRunMove(m string) bool {
	switch m {
	case MoveNone, MoveTriageRetry, MoveConsult, MovePlanRetry, MoveJump, MoveLateral, MoveFailover, MoveResume:
		return true
	}
	return false
}

// IsEscalationMove reports whether a move counts against max_escalations.
func IsEscalationMove(m string) bool { return m == MoveJump || m == MoveLateral }

// Link command statuses.
const (
	CommandQueued     = "queued"
	CommandDispatched = "dispatched"
	CommandSucceeded  = "succeeded"
	CommandFailed     = "failed"
	CommandTimedOut   = "timed_out"
	CommandCancelled  = "cancelled"
)

// Provider health states.
const (
	ProviderHealthy     = "healthy"
	ProviderRateLimited = "rate_limited"
	ProviderDegraded    = "degraded"
)

// ProviderScopeGlobal is provider_health.scope for a provider-wide cooldown.
const ProviderScopeGlobal = "global"

// DispatchSettings are a project's autonomy boundaries and guardrails.
type DispatchSettings struct {
	ProjectKey       string          `json:"project_key"`
	Mode             string          `json:"mode"`
	PreferredAdapter string          `json:"preferred_adapter"`
	DispatchPaused   bool            `json:"dispatch_paused"`
	MaxParallelRuns  int             `json:"max_parallel_runs"`
	SoftParallelRuns int             `json:"soft_parallel_runs"`
	MaxVerifyRetries int             `json:"max_verify_retries"`
	MaxEscalations   int             `json:"max_escalations"`
	MaxFailovers     int             `json:"max_failovers"`
	AutonomyPolicy   json.RawMessage `json:"autonomy_policy,omitempty"` // {"action_class": "R0".."R3"}
	DailyBudgetUSD   float64         `json:"daily_budget_usd"`
	// ApproveFromExpense: runs at this expense tier or above need approval; 6 = never.
	ApproveFromExpense int `json:"approve_from_expense"`
	// Agent-initiated dispatch limits (user-only settings, visible to agents).
	AgentApproveFromExpense  int `json:"agent_approve_from_expense"`  // 0..6; 0 asks even for E0, 6 defers to project line
	AgentMaxActiveRuns       int `json:"agent_max_active_runs"`       // 0 disables agent spawning
	AgentMaxSpawnsPerHour    int `json:"agent_max_spawns_per_hour"`   // 0 disables agent spawning
	AgentMaxPendingApprovals int `json:"agent_max_pending_approvals"` // max awaiting_approval runs per project
	ConsultBand              int `json:"consult_band"`                // band of the failure-diagnosis consult
	// ReviewBandOffset: a run whose task has no verify_cmds is first reviewed by a model this
	// many bands above its worker (capped at 9; PTM-428), then by the user if it defers.
	ReviewBandOffset int `json:"review_band_offset"`
	// AllowTrainingFreeTiers lets profiles tagged trains_on_data run this project's tasks.
	// On by default (user, PTM-351); turn it off for private code.
	AllowTrainingFreeTiers bool `json:"allow_training_free_tiers"`
	// StartBandTarget is the first-pass rate a band must reach to become a difficulty's
	// learned starting band (PTM-320); 0 < target <= 1.
	StartBandTarget float64 `json:"start_band_target"`
	// StartBands are the learned starting bands that differ from the default, by difficulty
	// (trivial..expert). Read-only: the band recalibration (PTM-320) sets them.
	StartBands map[string]int `json:"start_bands,omitempty"`
	// ExploreRate is the fraction (0..0.5) of first dispatches the router starts one band
	// below the starting band, so lower bands collect evidence and a learned starting band
	// can fall (PTM-407). ExploreDailyCap caps such runs per project per UTC day (0 = none).
	ExploreRate     float64 `json:"explore_rate"`
	ExploreDailyCap int     `json:"explore_daily_cap"`
	UpdatedAt       string  `json:"updated_at,omitempty"`
	Default         bool    `json:"default,omitempty"` // nobody has set them yet
}

// DefaultDispatchSettings returns the approved initial guardrails (PTM-300, call 5).
func DefaultDispatchSettings(projectKey string) DispatchSettings {
	return DispatchSettings{
		ProjectKey:       projectKey,
		Mode:             DispatchManual,
		PreferredAdapter: "t3",
		MaxParallelRuns:  5,
		SoftParallelRuns: 3,
		MaxVerifyRetries: 2,
		MaxEscalations:   1,
		MaxFailovers:     5,
		AutonomyPolicy:   json.RawMessage(`{}`),

		ApproveFromExpense:       DefaultApproveFromExpense,
		AgentApproveFromExpense:  DefaultAgentApproveFromExpense,
		AgentMaxActiveRuns:       DefaultAgentMaxActiveRuns,
		AgentMaxSpawnsPerHour:    DefaultAgentMaxSpawnsPerHour,
		AgentMaxPendingApprovals: DefaultAgentMaxPendingApprovals,
		ConsultBand:              DefaultConsultBand,
		ReviewBandOffset:         DefaultReviewBandOffset,

		AllowTrainingFreeTiers: true,
		StartBandTarget:        DefaultStartBandTarget,
		ExploreRate:            DefaultExploreRate,
		ExploreDailyCap:        DefaultExploreDailyCap,
		Default:                true,
	}
}

// DispatchSettingsPatch changes some settings; nil fields are kept.
type DispatchSettingsPatch struct {
	Mode             *string          `json:"mode,omitempty"`
	PreferredAdapter *string          `json:"preferred_adapter,omitempty"`
	DispatchPaused   *bool            `json:"dispatch_paused,omitempty"`
	MaxParallelRuns  *int             `json:"max_parallel_runs,omitempty"`
	SoftParallelRuns *int             `json:"soft_parallel_runs,omitempty"`
	MaxVerifyRetries *int             `json:"max_verify_retries,omitempty"`
	MaxEscalations   *int             `json:"max_escalations,omitempty"`
	MaxFailovers     *int             `json:"max_failovers,omitempty"`
	AutonomyPolicy   *json.RawMessage `json:"autonomy_policy,omitempty"`
	DailyBudgetUSD   *float64         `json:"daily_budget_usd,omitempty"`

	ApproveFromExpense       *int `json:"approve_from_expense,omitempty"`
	AgentApproveFromExpense  *int `json:"agent_approve_from_expense,omitempty"`
	AgentMaxActiveRuns       *int `json:"agent_max_active_runs,omitempty"`
	AgentMaxSpawnsPerHour    *int `json:"agent_max_spawns_per_hour,omitempty"`
	AgentMaxPendingApprovals *int `json:"agent_max_pending_approvals,omitempty"`
	ConsultBand              *int `json:"consult_band,omitempty"`
	ReviewBandOffset         *int `json:"review_band_offset,omitempty"`

	AllowTrainingFreeTiers *bool `json:"allow_training_free_tiers,omitempty"`

	StartBandTarget *float64 `json:"start_band_target,omitempty"`

	ExploreRate     *float64 `json:"explore_rate,omitempty"`
	ExploreDailyCap *int     `json:"explore_daily_cap,omitempty"`
}

// Starting-band exploration defaults (PTM-407): one first dispatch in ten, at most three a day.
const (
	DefaultExploreRate     = 0.1
	DefaultExploreDailyCap = 3
	MaxExploreRate         = 0.5
)

// DefaultStartBandTarget is the first-pass rate a starting band must reach (PTM-320). It is
// low because a failed first run gets a consult and a same-band retry before anything climbs.
const DefaultStartBandTarget = 0.5

// ModelProfile places one provider/model/effort candidate on the capability ladder.
// Provider is the logical provider (claude, antigravity, codex); runner adapters map it to
// their own ids (T3 calls claude "claudeAgent").
type ModelProfile struct {
	ID            int64           `json:"id"`
	ProjectKey    string          `json:"project_key,omitempty"` // "" = global default
	Band          int             `json:"band"`
	ExpenseTier   *int            `json:"expense_tier,omitempty"` // nil = unknown, which asks
	Provider      string          `json:"provider"`
	ModelSlug     string          `json:"model_slug"`
	Effort        string          `json:"effort,omitempty"`
	Options       json.RawMessage `json:"options,omitempty"`
	Locality      string          `json:"locality"`
	Priority      int             `json:"priority"`
	CostWeight    float64         `json:"cost_weight"`
	Capabilities  json.RawMessage `json:"capabilities,omitempty"`
	MachineFilter string          `json:"machine_filter,omitempty"`
	// Privacy and licensing terms of the provider's tier (PTM-306).
	TrainsOnData      bool   `json:"trains_on_data,omitempty"`      // the provider may train on prompts and outputs
	NonCommercialOnly bool   `json:"non_commercial_only,omitempty"` // terms allow evaluation/non-commercial use only
	ZeroDataRetention bool   `json:"zero_data_retention,omitempty"` // the provider keeps no prompts or outputs
	Enabled           bool   `json:"enabled"`
	Source            string `json:"source"`
	CreatedAt         string `json:"created_at,omitempty"`
	UpdatedAt         string `json:"updated_at,omitempty"`
}

// ProviderHealth is a provider's cooldown state, globally or on one machine.
type ProviderHealth struct {
	Provider            string `json:"provider"`
	Scope               string `json:"scope"`
	State               string `json:"state"`
	StatusNote          string `json:"status_note,omitempty"`
	CooldownUntil       string `json:"cooldown_until,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures,omitempty"`
	UpdatedAt           string `json:"updated_at"`
}

// MachineHarness is the secret-free MCP configuration status of one agent harness on a
// ptm-link machine.
type MachineHarness struct {
	Harness   string `json:"harness"`
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Config    string `json:"config,omitempty"`
	Status    string `json:"status"`
	URL       string `json:"url,omitempty"`
	Command   string `json:"command,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// MachineCapabilities is what one ptm-link machine reported it can run.
type MachineCapabilities struct {
	Machine         string          `json:"machine"`
	OS              string          `json:"os,omitempty"`
	Arch            string          `json:"arch,omitempty"`
	Adapters        json.RawMessage `json:"adapters,omitempty"`  // []RunnerCapabilities
	Providers       json.RawMessage `json:"providers,omitempty"` // []runner.ProviderOffering
	Repos           json.RawMessage `json:"repos,omitempty"`     // [{root_path, default_branch}]
	Harnesses       json.RawMessage `json:"harnesses,omitempty"` // []MachineHarness
	MaxConcurrency  int             `json:"max_concurrency"`
	DispatchEnabled bool            `json:"dispatch_enabled"`
	UpdatedAt       string          `json:"updated_at,omitempty"`
	// DisconnectedAt is when its ptm-link left; "" = it is connected.
	DisconnectedAt string `json:"disconnected_at,omitempty"`
}

// DispatchRun is one dispatched attempt at a task.
type DispatchRun struct {
	ID                int64           `json:"id"`
	ProjectKey        string          `json:"project_key"`
	TaskKey           string          `json:"task_key"`
	TaskID            int64           `json:"task_id"`
	ParentRunID       *int64          `json:"parent_run_id,omitempty"`
	FailoverFromRunID *int64          `json:"failover_from_run_id,omitempty"`
	AttemptNum        int             `json:"attempt_num"`
	ExecutionMode     string          `json:"execution_mode"`
	Machine           string          `json:"machine,omitempty"`
	Adapter           string          `json:"adapter,omitempty"`
	Provider          string          `json:"provider,omitempty"`
	Model             string          `json:"model,omitempty"`
	Band              int             `json:"band"`
	Effort            string          `json:"effort,omitempty"`
	Options           json.RawMessage `json:"options,omitempty"`
	ParentBranch      string          `json:"parent_branch,omitempty"`
	TaskBranch        string          `json:"task_branch,omitempty"`
	WorktreePath      string          `json:"worktree_path,omitempty"`
	ThreadID          string          `json:"thread_id,omitempty"`
	ThreadURL         string          `json:"thread_url,omitempty"`
	AgentName         string          `json:"agent_name,omitempty"`
	RequestedByAgent  string          `json:"requested_by_agent,omitempty"`
	Role              string          `json:"role"`
	Move              string          `json:"move,omitempty"`
	Purpose           string          `json:"purpose,omitempty"` // a consult's purpose: "" (diagnosis) or review
	State             string          `json:"state"`
	Phase             RunPhase        `json:"phase,omitempty"`
	RiskLevel         string          `json:"risk_level"`
	// The for:user decisions raised for the run: may it launch, may its change merge, and how
	// should its task go on after it failed.
	ApprovalTaskKey string `json:"approval_task_key,omitempty"`
	ReviewTaskKey   string `json:"review_task_key,omitempty"`
	GiveUpTaskKey   string `json:"give_up_task_key,omitempty"`
	VerifyAttempts  int    `json:"verify_attempts,omitempty"`
	StatusNote      string `json:"status_note,omitempty"`
	Summary         string `json:"summary,omitempty"`
	ErrorCode       string `json:"error_code,omitempty"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
	StartedAt       string `json:"started_at,omitempty"`
	FinishedAt      string `json:"finished_at,omitempty"`
	// ExploreFromBand is the band the run would have started at had the router not explored
	// a lower one (PTM-407); 0 = not an exploring run.
	ExploreFromBand int     `json:"explore_from_band,omitempty"`
	Meta            RunMeta `json:"meta,omitzero"`
}

// NewDispatchRun is the input for creating a run.
type NewDispatchRun struct {
	ProjectKey        string          `json:"project_key"`
	TaskKey           string          `json:"task_key"`
	ParentRunID       *int64          `json:"parent_run_id,omitempty"`
	FailoverFromRunID *int64          `json:"failover_from_run_id,omitempty"`
	ExecutionMode     string          `json:"execution_mode,omitempty"`
	Machine           string          `json:"machine,omitempty"`
	Adapter           string          `json:"adapter,omitempty"`
	Provider          string          `json:"provider,omitempty"`
	Model             string          `json:"model,omitempty"`
	Band              *int            `json:"band,omitempty"` // nil = DefaultRunBand (BandScript for scripts)
	Effort            string          `json:"effort,omitempty"`
	Options           json.RawMessage `json:"options,omitempty"`
	ParentBranch      string          `json:"parent_branch,omitempty"`
	TaskBranch        string          `json:"task_branch,omitempty"`
	AgentName         string          `json:"agent_name,omitempty"`
	RequestedByAgent  string          `json:"requested_by_agent,omitempty"`
	Role              string          `json:"role,omitempty"` // worker (default) or consult
	Move              string          `json:"move,omitempty"`
	Purpose           string          `json:"purpose,omitempty"` // with role consult: "" or review
	RiskLevel         string          `json:"risk_level,omitempty"`
	State             string          `json:"state,omitempty"` // queued (default) or awaiting_approval
	ExploreFromBand   int             `json:"explore_from_band,omitempty"`
	Meta              RunMeta         `json:"meta,omitzero"`
}

// DispatchRunPatch changes a run; nil fields are kept, but a new state without a phase ends the
// phase the run was in. Moving to a terminal state stamps finished_at; moving to running for
// the first time stamps started_at.
type DispatchRunPatch struct {
	State           *string   `json:"state,omitempty"`
	Phase           *RunPhase `json:"phase,omitempty"`
	Machine         *string   `json:"machine,omitempty"`
	Provider        *string   `json:"provider,omitempty"`
	Model           *string   `json:"model,omitempty"`
	WorktreePath    *string   `json:"worktree_path,omitempty"`
	TaskBranch      *string   `json:"task_branch,omitempty"`
	ThreadID        *string   `json:"thread_id,omitempty"`
	ThreadURL       *string   `json:"thread_url,omitempty"`
	AgentName       *string   `json:"agent_name,omitempty"`
	ApprovalTaskKey *string   `json:"approval_task_key,omitempty"`
	ReviewTaskKey   *string   `json:"review_task_key,omitempty"`
	GiveUpTaskKey   *string   `json:"give_up_task_key,omitempty"`
	VerifyAttempts  *int      `json:"verify_attempts,omitempty"`
	StatusNote      *string   `json:"status_note,omitempty"`
	Summary         *string   `json:"summary,omitempty"`
	ErrorCode       *string   `json:"error_code,omitempty"`
	// TurnFinished records that the worker reported with ptm_finish, so the end of its current
	// turn is still to come and is not another report (Store.TakeFinishedTurn).
	TurnFinished bool `json:"-"`
	// ExpectState, when set, makes the update fail with CONFLICT unless the run is in that state.
	ExpectState string `json:"expect_state,omitempty"`
	// ExpectPhase, when set, does the same for the run's phase ("" included).
	ExpectPhase *RunPhase `json:"expect_phase,omitempty"`
	// Meta replaces the run's metadata.
	Meta *RunMeta `json:"meta,omitempty"`
}

// LinkCommand is one queued command for a ptm-link machine, as stored and as sent down the
// team stream.
type LinkCommand struct {
	ID           string          `json:"id"`
	Machine      string          `json:"machine,omitempty"`
	Kind         string          `json:"kind"`
	ProjectKey   string          `json:"project_key,omitempty"`
	TaskKey      string          `json:"task_key,omitempty"`
	RunID        int64           `json:"run_id,omitempty"`
	TimeoutSec   int             `json:"timeout_sec,omitempty"`
	Payload      json.RawMessage `json:"payload"`
	Status       string          `json:"status,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	Error        string          `json:"error,omitempty"`
	DurationMS   int64           `json:"duration_ms,omitempty"`
	CreatedAt    string          `json:"created_at,omitempty"`
	DispatchedAt string          `json:"dispatched_at,omitempty"`
	FinishedAt   string          `json:"finished_at,omitempty"`
}

// Dispatch LinkCommand kinds handled over the Pi-to-ptm-link command channel.
const (
	LinkCmdScriptRun     = "script.run"
	LinkCmdRunnerLaunch  = "runner.launch"
	LinkCmdRunnerInspect = "runner.inspect"
	LinkCmdRunnerDeliver = "runner.deliver"
	LinkCmdRunnerCancel  = "runner.cancel"
	LinkCmdRunnerProbe   = "runner.probe"
)

// RunStepCommands are the commands a verifying or merging dispatch run waits on. They outlive a
// server that stops: ptm-link still reports their results, and the run continues from them.
var RunStepCommands = []string{LinkCmdVerifyRun, LinkCmdGitMerge, LinkCmdGitResume, LinkCmdRunnerDeliver}

// RunLaunchCommands are the commands a launching dispatch run waits on. They outlive a server
// that stops too, so a worker started meanwhile is still found (PTM-975).
var RunLaunchCommands = []string{LinkCmdGitEnsureBranches, LinkCmdGitBranch, LinkCmdRunnerLaunch}

// OutlivesServer reports whether a run's command of this kind stays open when the server stops.
func OutlivesServer(kind string) bool {
	return slices.Contains(RunStepCommands, kind) || slices.Contains(RunLaunchCommands, kind)
}

// FinishesAlone reports whether ptm-link goes on with a command of this kind when its caller goes
// away: it changes the repository, and an MCP client gives up long before the checks of a merge
// end. Its result is then recorded on the task. A command that timed out is stopped all the same.
func FinishesAlone(kind string) bool {
	switch kind {
	case LinkCmdGitBranch, LinkCmdGitCommit, LinkCmdGitMerge, LinkCmdGitResume, LinkCmdGitLand:
		return true
	}
	return false
}

// Outcome is a finished command's stored result, as ptm-link reported it.
func (c LinkCommand) Outcome() LinkCommandResult {
	res := LinkCommandResult{CommandID: c.ID, OK: c.Status == CommandSucceeded, Status: c.Status, Result: c.Result, Error: c.Error, DurationMs: c.DurationMS}
	if !res.OK {
		var meta struct {
			ErrorCode string `json:"error_code"`
			Hint      string `json:"hint"`
		}
		if json.Unmarshal(c.Result, &meta) == nil {
			res.ErrorCode, res.Hint = meta.ErrorCode, meta.Hint
		}
	}
	return res
}

// MachineRepo summarizes one local repository checkout reported by ptm-link.
type MachineRepo struct {
	RootPath      string `json:"root_path"`
	DefaultBranch string `json:"default_branch,omitempty"`
	ProjectKey    string `json:"project_key,omitempty"`
}

// LinkProject is a project's registered root path returned to ptm-link for repo discovery.
type LinkProject struct {
	Key      string `json:"key"`
	RootPath string `json:"root_path"`
}

// LinkCapabilitiesReply answers POST /v1/link/capabilities: what was stored, and the user's
// projects with a root path, so ptm-link can report which of them it has checked out.
type LinkCapabilitiesReply struct {
	Machine  MachineCapabilities `json:"machine"`
	Projects []LinkProject       `json:"projects,omitempty"`
}

// ErrCodeLinkUpdating answers script.run and runner.launch while ptm-link waits for its
// running work before restarting into an update. It is retryable: send the command again.
const ErrCodeLinkUpdating = "LINK_UPDATING"

// ErrCodeResultRejected ends a command that ran, but whose result the server refused to store.
const ErrCodeResultRejected = "RESULT_REJECTED"

// MaxLinkResultBytes caps a command's result as stored. ptm-link shortens file lists itself, so
// only a very large working tree's git.status comes near it.
const MaxLinkResultBytes = 4 << 20

// IsDispatchCommand reports whether kind is a dispatch command (script.run, runner.*), which a
// machine that opted out of dispatch refuses.
func IsDispatchCommand(kind string) bool {
	return kind == LinkCmdScriptRun || strings.HasPrefix(kind, "runner.")
}

// StartsDispatchedWork reports whether kind is refused by a computer that opted out of
// dispatch: every dispatch command but those that look at or stop a run, which may have been
// started before the user opted out (PTM-968).
func StartsDispatchedWork(kind string) bool {
	return IsDispatchCommand(kind) && kind != LinkCmdRunnerInspect && kind != LinkCmdRunnerCancel
}

// ScriptRunPayload configures script.run on ptm-link.
type ScriptRunPayload struct {
	Dir        string            `json:"dir,omitempty"`
	RepoPath   string            `json:"repo_path,omitempty"`
	Agent      string            `json:"agent,omitempty"`
	Command    []string          `json:"command,omitempty"`
	Shell      string            `json:"shell,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
	ApprovedR3 bool              `json:"approved_r3,omitempty"`
}

// WorkerMCP is how a dispatched session reaches ptm's worker MCP profile (PTM-335): a worker
// token bound to the run, which stops working when the run ends. The orchestrator gives the
// path; ptm-link resolves it against the server it is connected to and sets URL. Never log
// or persist Token: the server scrubs it from the stored runner.launch command once it
// finishes.
type WorkerMCP struct {
	Path  string `json:"path,omitempty"` // /mcp?worker=<task>&agent=<agent>
	URL   string `json:"url,omitempty"`
	Token string `json:"token"`
}

// RunnerLaunchPayload configures runner.launch on ptm-link.
type RunnerLaunchPayload struct {
	Adapter      string `json:"adapter,omitempty"`
	Agent        string `json:"agent,omitempty"`
	RunID        int64  `json:"run_id,omitempty"`
	ProjectKey   string `json:"project_key,omitempty"`
	TaskKey      string `json:"task_key,omitempty"`
	Title        string `json:"title,omitempty"`
	RepoPath     string `json:"repo_path,omitempty"`
	WorktreePath string `json:"worktree_path,omitempty"`
	ParentBranch string `json:"parent_branch,omitempty"`
	TaskBranch   string `json:"task_branch,omitempty"`
	// StartPoint is the ref the runner's new worktree starts from when the adapter creates it
	// (T3); "" means ParentBranch.
	StartPoint string            `json:"start_point,omitempty"`
	Provider   string            `json:"provider,omitempty"`
	Model      string            `json:"model,omitempty"`
	Effort     string            `json:"effort,omitempty"`
	Options    map[string]string `json:"options,omitempty"`
	Prompt     string            `json:"prompt,omitempty"`
	Command    []string          `json:"command,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
	ApprovedR3 bool              `json:"approved_r3,omitempty"`
	// WorkerMCP is set only for an adapter that reports worker_mcp: the run-bound worker token
	// its session connects to ptm with (PTM-494).
	WorkerMCP *WorkerMCP `json:"worker_mcp,omitempty"`
}

// RunnerInspectPayload configures runner.inspect on ptm-link.
type RunnerInspectPayload struct {
	Handle RunnerHandle `json:"handle"`
}

// RunnerDeliverPayload configures runner.deliver on ptm-link.
type RunnerDeliverPayload struct {
	Handle RunnerHandle `json:"handle"`
	Text   string       `json:"text"`
}

// RunnerDeliverResult is the command result payload of runner.deliver.
type RunnerDeliverResult struct {
	Delivered bool `json:"delivered"`
}

// Why ptm stops a dispatch run (RunnerCancelPayload.Reason). runner.Stop* are these; runner.StopText words each one.
const (
	StopUser          = "user"
	StopRateLimit     = "rate_limit"
	StopProviderError = "provider_error"
	StopRedirect      = "redirect"
	StopEscalation    = "escalation"
	StopSetupFailed   = "setup_failed"
)

// RunnerCancelPayload configures runner.cancel on ptm-link.
type RunnerCancelPayload struct {
	Handle RunnerHandle `json:"handle"`
	// Reason says why ptm stops the run (runner.Stop*: user, rate_limit, provider_error,
	// redirect, escalation, setup_failed), so the worker is told the truth; empty means user.
	Reason string `json:"reason,omitempty"`
}

// RunnerCancelResult is the command result payload of runner.cancel.
type RunnerCancelResult struct {
	Cancelled  bool   `json:"cancelled"`
	CancelMode string `json:"cancel_mode,omitempty"`
}

// Dispatch request actions (PTM-396): what the user asked dispatch to do from the web UI or CLI.
// ptm serve records them in dispatch_requests; the MCP server, which runs ptm-link commands,
// carries them out.
const (
	RequestDispatch = "dispatch" // start a task
	RequestCancel   = "cancel"   // cancel an active run
	RequestRetry    = "retry"    // start a finished run's task again
	RequestRedirect = "redirect" // cancel an active run and start it again on another band or model
)

// ValidRequestAction reports whether a is a dispatch request action.
func ValidRequestAction(a string) bool {
	switch a {
	case RequestDispatch, RequestCancel, RequestRetry, RequestRedirect:
		return true
	}
	return false
}

// Dispatch request states.
const (
	RequestPending = "pending"
	RequestWorking = "working"
	RequestDone    = "done"
	RequestFailed  = "failed"
)

// DispatchRequestPayload says how to dispatch, retry or redirect. Every field is optional.
type DispatchRequestPayload struct {
	ParentBranch string   `json:"parent_branch,omitempty"` // dispatch: where the work merges
	Script       []string `json:"script,omitempty"`        // dispatch: run this argv as a script (band 0)
	Band         int      `json:"band,omitempty"`          // 1..9: route in exactly this band
	Provider     string   `json:"provider,omitempty"`      // with Model: use this candidate
	Model        string   `json:"model,omitempty"`
	Effort       string   `json:"effort,omitempty"`
	ReadOnly     bool     `json:"read_only,omitempty"` // dispatch: verify without editing or merging
	Reason       string   `json:"reason,omitempty"`    // cancel, redirect: shown on the run
}

// DispatchRequest is one thing the user asked dispatch to do.
type DispatchRequest struct {
	ID          int64                  `json:"id"`
	ProjectKey  string                 `json:"project_key"`
	TaskKey     string                 `json:"task_key,omitempty"`
	RunID       *int64                 `json:"run_id,omitempty"`
	Action      string                 `json:"action"`
	Payload     DispatchRequestPayload `json:"payload"`
	State       string                 `json:"state"`
	ResultRunID *int64                 `json:"result_run_id,omitempty"`
	Error       string                 `json:"error,omitempty"`
	RequestedBy string                 `json:"requested_by,omitempty"`
	CreatedAt   string                 `json:"created_at"`
	UpdatedAt   string                 `json:"updated_at"`
}

// NewDispatchRequest is the input for EnqueueDispatchRequest: dispatch names a task; cancel,
// retry and redirect name a run (its project and task come from the run).
type NewDispatchRequest struct {
	ProjectKey  string                 `json:"project_key,omitempty"`
	TaskKey     string                 `json:"task_key,omitempty"`
	RunID       int64                  `json:"run_id,omitempty"`
	Action      string                 `json:"action"`
	Payload     DispatchRequestPayload `json:"payload"`
	RequestedBy string                 `json:"requested_by,omitempty"`
}

// WorkerReport is what a worker run ended with: its ptm_finish (done or escalate) or its turn ending.
type WorkerReport struct {
	Outcome  string // "done" (default) or "escalate"
	Summary  string // the worker's report
	Reason   string // why it escalated
	Evidence string // failing command output etc., for escalation
	InTurn   bool   // reported with ptm_finish: the worker's turn has yet to end
}

// Worker report outcomes.
const (
	OutcomeDone     = "done"
	OutcomeEscalate = "escalate"
)
