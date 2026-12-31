package model

// DispatchInfoFilter narrows which model profiles DispatchInfo returns.
type DispatchInfoFilter struct {
	Band           int    `json:"band,omitempty"`
	Provider       string `json:"provider,omitempty"`
	RunnableOnly   bool   `json:"runnable_only,omitempty"`
	MaxExpenseTier *int   `json:"max_expense_tier,omitempty"`
}

// DispatchInfo is the agent- and UI-facing snapshot of available models, machines, active
// limits, and running work for a project.
type DispatchInfo struct {
	Project    string                `json:"project"`
	Caller     DispatchCallerInfo    `json:"caller"`
	Limits     DispatchLimits        `json:"limits"`
	Machines   []DispatchMachineInfo `json:"machines"`
	Models     []DispatchModelInfo   `json:"models"`
	ActiveRuns []DispatchRunSummary  `json:"active_runs"`
	Guidance   string                `json:"guidance,omitempty"`
}

// DispatchCallerInfo reports whether the calling agent may spawn dispatched runs right now.
type DispatchCallerInfo struct {
	Agent              string `json:"agent,omitempty"`
	CanSpawn           bool   `json:"can_spawn"`
	CannotSpawnReason  string `json:"cannot_spawn_reason,omitempty"`
	IsDispatchedWorker bool   `json:"is_dispatched_worker,omitempty"`
	ActiveSpawnedRuns  int    `json:"active_spawned_runs"`
}

// DispatchLimits exposes every active limit and its current usage/remaining headroom.
type DispatchLimits struct {
	DispatchPaused              bool           `json:"dispatch_paused"`
	Mode                        string         `json:"mode"`
	AllowTrainingFreeTiers      bool           `json:"allow_training_free_tiers"`
	ScriptsAllowedForAgents     bool           `json:"scripts_allowed_for_agents"`
	RecursionDepthMax           int            `json:"recursion_depth_max"`
	ControlsAllowed             []string       `json:"controls_allowed"`
	MaxParallelRuns             int            `json:"max_parallel_runs"`
	SoftParallelRuns            int            `json:"soft_parallel_runs"`
	ActiveProjectRuns           int            `json:"active_project_runs"`
	RemainingParallelSlots      int            `json:"remaining_parallel_slots"`
	AgentMaxActiveRuns          int            `json:"agent_max_active_runs"`
	AgentActiveRuns             int            `json:"agent_active_runs"`
	AgentRemainingActive        int            `json:"agent_remaining_active"`
	AgentMaxSpawnsPerHour       int            `json:"agent_max_spawns_per_hour"`
	SpawnsLastHour              int            `json:"spawns_last_hour"`
	RemainingSpawnsThisHour     int            `json:"remaining_spawns_this_hour"`
	NextSpawnSlotAt             string         `json:"next_spawn_slot_at,omitempty"`
	AgentMaxPendingApprovals    int            `json:"agent_max_pending_approvals"`
	PendingApprovals            int            `json:"pending_approvals"`
	RemainingPendingApprovals   int            `json:"remaining_pending_approvals"`
	ProjectApproveFromExpense   int            `json:"project_approve_from_expense"`
	AgentApproveFromExpense     int            `json:"agent_approve_from_expense"`
	EffectiveApproveFromExpense int            `json:"effective_approve_from_expense"`
	DailyBudgetUSD              float64        `json:"daily_budget_usd,omitempty"`
	SpentTodayUSD               float64        `json:"spent_today_usd,omitempty"`
	MaxVerifyRetries            int            `json:"max_verify_retries"`
	MaxEscalations              int            `json:"max_escalations"`
	MaxFailovers                int            `json:"max_failovers"`
	DifficultyBands             map[string]int `json:"difficulty_bands,omitempty"`
}

// DispatchMachineInfo summarizes one ptm-link machine for dispatch planning.
type DispatchMachineInfo struct {
	Machine            string   `json:"machine"`
	Online             bool     `json:"online"`
	DispatchEnabled    bool     `json:"dispatch_enabled"`
	HasProjectCheckout bool     `json:"has_project_checkout"`
	ActiveRuns         int      `json:"active_runs"`
	MaxConcurrency     int      `json:"max_concurrency"`
	FreeSlots          int      `json:"free_slots"`
	Adapters           []string `json:"adapters,omitempty"`
	Reason             string   `json:"reason,omitempty"`
}

// Model statuses reported in DispatchModelInfo.Status.
const (
	ModelStatusAutonomous    = "autonomous"
	ModelStatusNeedsApproval = "needs_approval"
	ModelStatusUnavailable   = "unavailable"
)

// DispatchModelInfo summarizes one effective model profile and whether it can run now.
type DispatchModelInfo struct {
	Provider          string         `json:"provider"`
	Model             string         `json:"model"`
	Effort            string         `json:"effort,omitempty"`
	Band              int            `json:"band"`
	ExpenseTier       *int           `json:"expense_tier,omitempty"`
	CostWeight        float64        `json:"cost_weight"`
	Locality          string         `json:"locality"`
	Enabled           bool           `json:"enabled"`
	TrainsOnData      bool           `json:"trains_on_data,omitempty"`
	NonCommercialOnly bool           `json:"non_commercial_only,omitempty"`
	ZeroDataRetention bool           `json:"zero_data_retention,omitempty"`
	QuotaPool         string         `json:"quota_pool"`
	Quota             *QuotaEnvelope `json:"quota,omitempty"`
	Headroom          *float64       `json:"headroom,omitempty"`
	PoolState         string         `json:"pool_state"`
	CooldownUntil     string         `json:"cooldown_until,omitempty"`
	Machines          []string       `json:"machines,omitempty"`
	Status            string         `json:"status"`
	UnavailableReason string         `json:"unavailable_reason,omitempty"`
}

// DispatchRunSummary is a compact view of an active or recent dispatch run.
type DispatchRunSummary struct {
	ID               int64    `json:"id"`
	TaskKey          string   `json:"task_key"`
	State            string   `json:"state"`
	Phase            RunPhase `json:"phase,omitempty"`
	Provider         string   `json:"provider,omitempty"`
	Model            string   `json:"model,omitempty"`
	Effort           string   `json:"effort,omitempty"`
	Band             int      `json:"band"`
	Machine          string   `json:"machine,omitempty"`
	AgentName        string   `json:"agent_name,omitempty"`
	RequestedByAgent string   `json:"requested_by_agent,omitempty"`
	OwnedByYou       bool     `json:"owned_by_you,omitempty"`
	ReadOnly         bool     `json:"read_only,omitempty"`
	ApprovalTaskKey  string   `json:"approval_task_key,omitempty"`
	ReviewTaskKey    string   `json:"review_task_key,omitempty"`
	StatusNote       string   `json:"status_note,omitempty"`
	Summary          string   `json:"summary,omitempty"`
	CreatedAt        string   `json:"created_at"`
	UpdatedAt        string   `json:"updated_at"`
}

// DispatchTarget pins routing to a band, a model, or both.
type DispatchTarget struct {
	Band     int    `json:"band,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
}

// DispatchCandidateView is one ranked candidate in a DispatchPlanView.
type DispatchCandidateView struct {
	Machine       string `json:"machine"`
	Adapter       string `json:"adapter"`
	Provider      string `json:"provider,omitempty"`
	Model         string `json:"model,omitempty"`
	Effort        string `json:"effort,omitempty"`
	Band          int    `json:"band"`
	ExpenseTier   *int   `json:"expense_tier,omitempty"`
	NeedsApproval bool   `json:"needs_approval,omitempty"`
}

// DispatchPlanView mirrors dispatch.Plan using only model types so mcp never imports dispatch.
type DispatchPlanView struct {
	TaskKey       string                  `json:"task_key"`
	ExecutionMode string                  `json:"execution_mode"`
	Band          int                     `json:"band"`
	Candidates    []DispatchCandidateView `json:"candidates,omitempty"`
	NeedsApproval bool                    `json:"needs_approval,omitempty"`
	Reasons       []string                `json:"reasons,omitempty"`
	Deferred      bool                    `json:"deferred,omitempty"`
	DeferCode     string                  `json:"defer_code,omitempty"`
	DeferReason   string                  `json:"defer_reason,omitempty"`
	ResumeAt      string                  `json:"resume_at,omitempty"`
	Overlaps      []Overlap               `json:"overlaps,omitempty"`
	ExploredFrom  int                     `json:"explored_from,omitempty"`
	ReadOnly      bool                    `json:"read_only,omitempty"`
}

// DispatchTaskError describes why one task in a batch start could not be dispatched.
type DispatchTaskError struct {
	Task  string `json:"task"`
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// DispatchStartResult is the outcome of starting one or more tasks for an agent.
type DispatchStartResult struct {
	Runs   []DispatchRun       `json:"runs"`
	Errors []DispatchTaskError `json:"errors,omitempty"`
	Limits DispatchLimits      `json:"limits"`
}
