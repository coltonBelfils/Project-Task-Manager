package model

import (
	"time"
)

// What ptm-link's runner adapters (internal/link/runner) report to the server.

// Adapter names reported in RunnerCapabilities.Adapter and RunnerHandle.Adapter.
const (
	AdapterScript = "script"
	AdapterT3     = "t3"
	// AdapterOpenAICompat is any OpenAI-compatible /chat/completions API.
	AdapterOpenAICompat = "openai_compat"
)

// Run states reported in RunnerStatus.State.
const (
	RunnerStateLaunching   = "launching"
	RunnerStateRunning     = "running"
	RunnerStateIdle        = "idle"
	RunnerStateSucceeded   = "succeeded"
	RunnerStateFailed      = "failed"
	RunnerStateTimedOut    = "timed_out"
	RunnerStateRateLimited = "rate_limited"
	RunnerStateCancelled   = "cancelled"
	RunnerStateMissing     = "missing"
)

// RunnerCapabilities describes what an adapter on this machine can do. ptm-link reports it to
// the Pi so the router can place work without hard-coding machine setups.
type RunnerCapabilities struct {
	Adapter          string `json:"adapter"`
	Available        bool   `json:"available"`
	Version          string `json:"version,omitempty"`
	SupportsLaunch   bool   `json:"supports_launch"`
	SupportsCancel   bool   `json:"supports_cancel"`
	CancelMode       string `json:"cancel_mode"`
	SupportsWorktree bool   `json:"supports_worktree"`
	LiveUI           bool   `json:"live_ui"`
	// WorkerMCP means the adapter connects its session to ptm's worker MCP profile with the
	// run-bound token it gets in runner.LaunchSpec.WorkerMCP, so the orchestrator mints one (PTM-494).
	WorkerMCP bool               `json:"worker_mcp,omitempty"`
	Providers []ProviderOffering `json:"providers,omitempty"`
}

// ProviderOffering is one provider (and its models) an adapter can launch.
type ProviderOffering struct {
	Provider string   `json:"provider"`
	Models   []string `json:"models,omitempty"`
	// Status, ModelsTotal and CheckedAt come from a live key probe (PTM-371), when the adapter
	// runs one: Status is ok or rate_limited, ModelsTotal counts chat models before Models'
	// cap, CheckedAt is when the probe ran.
	Status      string     `json:"status,omitempty"`
	ModelsTotal int        `json:"models_total,omitempty"`
	CheckedAt   *time.Time `json:"checked_at,omitempty"`
}

// RunnerHandle identifies a launched run to the adapter that launched it.
type RunnerHandle struct {
	Adapter      string `json:"adapter"`
	ExternalID   string `json:"external_id"` // T3 threadId, process run ID, ...
	ThreadURL    string `json:"thread_url,omitempty"`
	WorktreePath string `json:"worktree_path,omitempty"`
	Branch       string `json:"branch,omitempty"`
	SessionKey   string `json:"session_key,omitempty"` // e.g. "t3:<threadId>"
	CancelMode   string `json:"cancel_mode"`
}

// RunnerStatus is a point-in-time view of a run.
type RunnerStatus struct {
	State       string `json:"state"`
	ActiveRunID string `json:"active_run_id,omitempty"`
	Archived    bool   `json:"archived,omitempty"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	Error       string `json:"error,omitempty"`   // sanitized
	Excerpt     string `json:"excerpt,omitempty"` // sanitized output tail (failure) or one-line summary (success)
	DurationMS  int64  `json:"duration_ms,omitempty"`
	// ResumeAt is when a rate-limited provider expects to accept work again (UTC RFC3339),
	// if it said.
	ResumeAt string `json:"resume_at,omitempty"`
	// Usage is the run's token usage, for adapters that can count it exactly.
	Usage *UsageDelta `json:"usage,omitempty"`
	// Interrupted marks a StateMissing run that ptm-link stopped mid-run (a restart or
	// crash) and reloaded from disk: Usage holds what it counted, and Deliver resumes it
	// from its last whole turn instead of starting over (openai_compat, PTM-471).
	Interrupted bool `json:"interrupted,omitempty"`
}

// Terminal reports whether the run has finished and will not change state again.
func (s RunnerStatus) Terminal() bool {
	switch s.State {
	case RunnerStateSucceeded, RunnerStateFailed, RunnerStateTimedOut, RunnerStateCancelled, RunnerStateMissing:
		return true
	}
	return false
}

// WorkerEscalatedError is the error of an API worker that ended its turn by escalating. What
// it said is the status's excerpt.
const WorkerEscalatedError = "the worker escalated"
