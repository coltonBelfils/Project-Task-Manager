package model

import "strings"

// Task attempt outcome constants recorded in task_attempts.outcome.
const (
	AttemptInProgress = "in_progress"
	AttemptDone       = "done"
	AttemptReleased   = "released"
	AttemptEscalated  = "escalated"
	AttemptBlocked    = "blocked"
	AttemptCancelled  = "cancelled"
	AttemptTakenOver  = "taken_over"
	AttemptRecorded   = "recorded"
)

// TaskAttempt records one execution attempt on a task.
type TaskAttempt struct {
	ID               int64      `json:"id"`
	TaskID           int64      `json:"task_id"`
	TaskKey          string     `json:"task_key,omitempty"`
	ProjectID        int64      `json:"project_id"`
	AttemptNum       int        `json:"attempt_num"`
	AgentName        string     `json:"agent_name,omitempty"`
	Provider         string     `json:"provider,omitempty"`
	Model            string     `json:"model,omitempty"`
	TaskDifficulty   Difficulty `json:"task_difficulty,omitempty"`
	Outcome          string     `json:"outcome"`
	StartedAt        string     `json:"started_at"`
	EndedAt          string     `json:"ended_at,omitempty"`
	DurationMs       int64      `json:"duration_ms,omitempty"`
	InputTokens      int64      `json:"input_tokens,omitempty"`
	OutputTokens     int64      `json:"output_tokens,omitempty"`
	CachedTokens     int64      `json:"cached_tokens,omitempty"`
	CacheWriteTokens int64      `json:"cache_write_tokens,omitempty"`
	Effort           string     `json:"effort,omitempty"`
	// Band and DispatchRunID are set when a dispatch run did the attempt (PTM-329); nil for
	// attempts an agent ran by hand.
	Band             *int   `json:"band,omitempty"`
	DispatchRunID    *int64 `json:"dispatch_run_id,omitempty"`
	VerifyAttempts   int    `json:"verify_attempts,omitempty"`
	VerifyPassed     *bool  `json:"verify_passed,omitempty"`
	Escalated        bool   `json:"escalated,omitempty"`
	EscalationReason string `json:"escalation_reason,omitempty"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
	// CostUSD is nil when the attempt used no tokens or a model without a price (CostBasis).
	CostUSD   *float64 `json:"cost_usd,omitempty"`
	CostBasis string   `json:"cost_basis,omitempty"`
}

// TelemetryInput holds optional execution telemetry supplied via ptm_done or ptm_update.
type TelemetryInput struct {
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model,omitempty"`
	DurationMs       *int64 `json:"duration_ms,omitempty"`
	InputTokens      *int64 `json:"input_tokens,omitempty"`
	OutputTokens     *int64 `json:"output_tokens,omitempty"`
	CachedTokens     *int64 `json:"cached_tokens,omitempty"`
	CacheWriteTokens *int64 `json:"cache_write_tokens,omitempty"`
	Effort           string `json:"effort,omitempty"`
	VerifyAttempts   *int   `json:"verify_attempts,omitempty"`
	VerifyPassed     *bool  `json:"verify_passed,omitempty"`
	Escalated        *bool  `json:"escalated,omitempty"`
	EscalationReason string `json:"escalation_reason,omitempty"`
}

// Empty reports whether no telemetry fields were provided.
func (t *TelemetryInput) Empty() bool {
	if t == nil {
		return true
	}
	return strings.TrimSpace(t.Provider) == "" &&
		strings.TrimSpace(t.Model) == "" &&
		t.DurationMs == nil &&
		t.InputTokens == nil &&
		t.OutputTokens == nil &&
		t.CachedTokens == nil &&
		t.CacheWriteTokens == nil &&
		strings.TrimSpace(t.Effort) == "" &&
		t.VerifyAttempts == nil &&
		t.VerifyPassed == nil &&
		t.Escalated == nil &&
		strings.TrimSpace(t.EscalationReason) == ""
}

// TaskTelemetrySummary aggregates execution attempts for TaskDetail and ContextDossier.
type TaskTelemetrySummary struct {
	AttemptCount        int    `json:"attempt_count"`
	RetryCount          int    `json:"retry_count,omitempty"`
	ReleaseCount        int    `json:"release_count,omitempty"`
	EscalationCount     int    `json:"escalation_count,omitempty"`
	TotalDurationMs     int64  `json:"total_duration_ms,omitempty"`
	TotalInputTokens    int64  `json:"total_input_tokens,omitempty"`
	TotalOutputTokens   int64  `json:"total_output_tokens,omitempty"`
	TotalCachedTokens   int64  `json:"total_cached_tokens,omitempty"`
	TotalCacheWrite     int64  `json:"total_cache_write_tokens,omitempty"`
	TotalVerifyAttempts int    `json:"total_verify_attempts,omitempty"`
	VerifyPassed        *bool  `json:"verify_passed,omitempty"`
	LatestProvider      string `json:"latest_provider,omitempty"`
	LatestModel         string `json:"latest_model,omitempty"`
	LatestOutcome       string `json:"latest_outcome,omitempty"`
}

// TelemetryDelta carries incremental hook-reported usage/model telemetry in TeamEvent.
type TelemetryDelta struct {
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model,omitempty"`
	DurationMs       int64  `json:"duration_ms,omitempty"`
	InputTokens      int64  `json:"input_tokens,omitempty"`
	OutputTokens     int64  `json:"output_tokens,omitempty"`
	CachedTokens     int64  `json:"cached_tokens,omitempty"`
	Effort           string `json:"effort,omitempty"`
	CacheWriteTokens int64  `json:"cache_write_tokens,omitempty"`
}

// UsageDelta is token usage of one model at one effort level. CachedTokens are cache reads;
// InputTokens excludes them and CacheWriteTokens.
type UsageDelta struct {
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model,omitempty"`
	Effort           string `json:"effort,omitempty"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CachedTokens     int64  `json:"cached_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	Requests         int64  `json:"requests"`
	// CostUSD on a report from an agent is what the provider charged, if it said. On a total
	// it is the cost, and CostBasis says whether that was charged or estimated.
	CostUSD   *float64 `json:"cost_usd,omitempty"`
	CostBasis string   `json:"cost_basis,omitempty"`
}

// EfficiencyReport aggregates task attempt telemetry (ptm_audit include:["efficiency"]).
// Rows group attempts by task difficulty and the provider/model/effort/band that ran them.
type EfficiencyReport struct {
	EfficiencyStats
	Rows []EfficiencyRow `json:"rows"`
	// Usage totals tokens per provider, model and effort, claimed task or not.
	Usage []UsageDelta `json:"usage,omitempty"`
}

// EfficiencyRow is one difficulty x provider/model/effort/band group. Band is nil for
// attempts not run by dispatch.
type EfficiencyRow struct {
	Difficulty Difficulty `json:"difficulty,omitempty"` // "" = unset
	Provider   string     `json:"provider,omitempty"`
	Model      string     `json:"model,omitempty"`
	Effort     string     `json:"effort,omitempty"`
	Band       *int       `json:"band,omitempty"`
	EfficiencyStats
}

// EfficiencyStats are the measures for a group of attempts.
type EfficiencyStats struct {
	Attempts  int `json:"attempts"`
	Tasks     int `json:"tasks"`             // distinct tasks
	Done      int `json:"done"`              // attempts that finished the task
	Retries   int `json:"retries,omitempty"` // attempts beyond the first per task
	Releases  int `json:"releases,omitempty"`
	Escalated int `json:"escalated,omitempty"`
	// Verified attempts ran verification at least once; first-pass ones passed on the first run.
	Verified      int      `json:"verified,omitempty"`
	FirstPass     int      `json:"first_pass,omitempty"`
	FirstPassRate *float64 `json:"first_pass_rate,omitempty"` // FirstPass / Verified, 0..1
	DoneRate      *float64 `json:"done_rate,omitempty"`       // Done / closed attempts, 0..1
	DurationMs    int64    `json:"duration_ms,omitempty"`
	InputTokens   int64    `json:"input_tokens,omitempty"`
	OutputTokens  int64    `json:"output_tokens,omitempty"`
	CachedTokens  int64    `json:"cached_tokens,omitempty"`
	TokensPerDone int64    `json:"tokens_per_done,omitempty"` // (input+output) / Done
}
