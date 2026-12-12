// Package runner is ptm-link's swappable execution-adapter contract for active dispatch
// (PTM-257). A Runner launches a unit of work (a zero-token script, a T3 Code thread, a
// headless CLI agent, a local model, or a future ptm-native runner) and lets the dispatch
// orchestrator inspect, steer and cancel it without knowing which adapter is behind it.
//
// link.Connector wakes agent sessions that already exist; a Runner starts new ones. An
// adapter that launches threads may satisfy both. Nothing in this package knows about T3
// Code: T3-specific behavior lives in internal/link/t3.
package runner

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"ptm/internal/model"
)

// Adapter names reported in Capabilities.Adapter and Handle.Adapter.
const (
	AdapterScript    = "script"
	AdapterT3        = "t3"
	AdapterClaudeCLI = "claude_cli"
	AdapterAgyCLI    = "agy_cli"
	AdapterCodexCLI  = "codex_cli"
	AdapterLocalLLM  = "local_llm"
	AdapterPTMNative = "ptm_native"
	// AdapterOpenAICompat is OpenAICompatRunner: any OpenAI-compatible /chat/completions API.
	AdapterOpenAICompat = "openai_compat"
)

// Cancel modes. A hard kill stops the work itself; a soft hook stop marks the run cancelled
// and relies on ptm-link hooks to deny further edits.
const (
	CancelHardKill     = "hard_kill"
	CancelSoftHookStop = "soft_hook_stop"
)

// Run states reported in RunStatus.State.
const (
	StateLaunching   = "launching"
	StateRunning     = "running"
	StateIdle        = "idle"
	StateSucceeded   = "succeeded"
	StateFailed      = "failed"
	StateTimedOut    = "timed_out"
	StateRateLimited = "rate_limited"
	StateCancelled   = "cancelled"
	StateMissing     = "missing"
)

// ErrUnsupported is returned by an adapter for an operation it cannot perform (for example
// Deliver on a script run).
var ErrUnsupported = errors.New("runner: operation not supported by this adapter")

// ErrUnknownHandle is returned when a Handle does not name a run this adapter knows.
var ErrUnknownHandle = errors.New("runner: unknown run handle")

// Capabilities describes what an adapter on this machine can do. ptm-link reports it to
// the Pi so the router can place work without hard-coding machine setups.
type Capabilities struct {
	Adapter          string `json:"adapter"`
	Available        bool   `json:"available"`
	Version          string `json:"version,omitempty"`
	SupportsLaunch   bool   `json:"supports_launch"`
	SupportsCancel   bool   `json:"supports_cancel"`
	CancelMode       string `json:"cancel_mode"`
	SupportsWorktree bool   `json:"supports_worktree"`
	LiveUI           bool   `json:"live_ui"`
	// WorkerMCP means the adapter connects its session to ptm's worker MCP profile with the
	// run-bound token it gets in LaunchSpec.WorkerMCP, so the orchestrator mints one (PTM-494).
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

// LaunchSpec is everything an adapter needs to start one dispatched attempt.
type LaunchSpec struct {
	RunID        int64  `json:"run_id"`
	ProjectKey   string `json:"project_key"`
	TaskKey      string `json:"task_key"`
	Title        string `json:"title"`
	RepoPath     string `json:"repo_path"`     // main repo checkout on this machine
	WorktreePath string `json:"worktree_path"` // set if the task worktree already exists
	ParentBranch string `json:"parent_branch"`
	TaskBranch   string `json:"task_branch"`
	// StartPoint is the ref a runner that creates its own worktree (T3) bases it on; "" means
	// ParentBranch. A successor run starts from its predecessor's task branch (PTM-413).
	StartPoint string            `json:"start_point,omitempty"`
	Provider   string            `json:"provider"`
	Model      string            `json:"model"`
	Effort     string            `json:"effort,omitempty"` // model.Effort*; the adapter maps it to the provider's option
	Options    map[string]string `json:"options,omitempty"`
	Prompt     string            `json:"prompt"`            // compact worker packet (PTM-255)
	Command    []string          `json:"command,omitempty"` // argv for ScriptRunner; never run through a shell
	Env        map[string]string `json:"env,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
	// WorkerMCP is the worker MCP URL and run-bound token, for an adapter that reports
	// Capabilities.WorkerMCP; nil otherwise. It is never serialized, so a spec saved to disk
	// or logged cannot leak the token.
	WorkerMCP *model.WorkerMCP `json:"-"`
}

// Dir returns the directory the work runs in: the worktree when there is one, else the repo.
func (s LaunchSpec) Dir() string {
	if s.WorktreePath != "" {
		return s.WorktreePath
	}
	return s.RepoPath
}

// Handle identifies a launched run to the adapter that launched it.
type Handle struct {
	Adapter      string `json:"adapter"`
	ExternalID   string `json:"external_id"` // T3 threadId, process run ID, ...
	ThreadURL    string `json:"thread_url,omitempty"`
	WorktreePath string `json:"worktree_path,omitempty"`
	Branch       string `json:"branch,omitempty"`
	SessionKey   string `json:"session_key,omitempty"` // e.g. "t3:<threadId>"
	CancelMode   string `json:"cancel_mode"`
}

// RunStatus is a point-in-time view of a run.
type RunStatus struct {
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
	Usage *model.UsageDelta `json:"usage,omitempty"`
	// Interrupted marks a StateMissing run that ptm-link stopped mid-run (a restart or
	// crash) and reloaded from disk: Usage holds what it counted, and Deliver resumes it
	// from its last whole turn instead of starting over (openai_compat, PTM-471).
	Interrupted bool `json:"interrupted,omitempty"`
}

// Terminal reports whether the run has finished and will not change state again.
func (s RunStatus) Terminal() bool {
	switch s.State {
	case StateSucceeded, StateFailed, StateTimedOut, StateCancelled, StateMissing:
		return true
	}
	return false
}

// Runner is the swappable adapter contract the dispatch orchestrator talks to.
type Runner interface {
	Capabilities(ctx context.Context) Capabilities
	Launch(ctx context.Context, spec LaunchSpec) (Handle, error)
	Inspect(ctx context.Context, h Handle) (RunStatus, error)
	Deliver(ctx context.Context, h Handle, text string) error
	// Cancel stops the run; reason is one of the Stop* constants (empty means StopUser).
	Cancel(ctx context.Context, h Handle, reason string) error
}

// secretPatterns match credentials that must never leave the machine in excerpts, errors
// or status notes. Kept in step with store.cleanStatusNote and link.hookSecretPatterns.
var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`ptm_(?:w_)?[0-9a-fA-F]{16,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{10,}`),
	regexp.MustCompile(`AIza[0-9A-Za-z_-]{16,}`),
	regexp.MustCompile(`gsk_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`nvapi-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`),
	regexp.MustCompile(`xox[abeprs]-[0-9A-Za-z-]{10,}`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:TOKEN|SECRET|PASSWORD|API_KEY|APIKEY))\s*[=:]\s*\S+`),
}

// Redact replaces credentials in s with "[redacted]". Multi-line text keeps its lines.
func Redact(s string) string {
	for i, pat := range secretPatterns {
		if i == len(secretPatterns)-1 {
			s = pat.ReplaceAllString(s, "$1=[redacted]")
			continue
		}
		s = pat.ReplaceAllString(s, "[redacted]")
	}
	return s
}

// TailExcerpt redacts s and returns at most max bytes from its end, cut on a line boundary
// (and a UTF-8 rune boundary) when possible, prefixed with a truncation marker.
func TailExcerpt(s string, max int) string {
	s = strings.TrimRight(Redact(s), "\n")
	if max <= 0 || len(s) <= max {
		return s
	}
	const marker = "…[truncated]\n"
	prefix := marker
	keep := max - len(marker)
	if keep <= 0 {
		prefix, keep = "", max
	}
	cut := len(s) - keep
	if nl := strings.IndexByte(s[cut:], '\n'); nl >= 0 && nl < keep/2 {
		cut += nl + 1
	}
	for cut < len(s) && !utf8Start(s[cut]) {
		cut++
	}
	return prefix + s[cut:]
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
