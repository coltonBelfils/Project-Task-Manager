package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ptm/internal/model"
	"ptm/internal/redact"
)

// OpenAICompatRunner runs a worker against any OpenAI-compatible /chat/completions API
// (PTM-307): the free cloud providers (Google AI Studio, Groq, OpenRouter, NVIDIA NIM,
// Mistral, Cloudflare Workers AI, SambaNova, Z.ai, Cohere, OVHcloud) and local servers
// (Ollama, llama.cpp, MLX; PTM-266). The model works through a bounded tool-calling loop
// whose tools act only inside the run's worktree (see openai_tools.go), and ends the run by
// calling finish.
//
// API keys stay on this machine: they are looked up by environment variable name at launch
// and sent only to the provider preset's own base URL.
type OpenAICompatRunner struct {
	// Adapter is reported in Capabilities and handles (default AdapterOpenAICompat).
	Adapter string
	// Providers are the presets this runner may call, keyed by LaunchSpec.Provider.
	Providers map[string]OpenAIProvider
	// LookupKey finds an API key by environment variable name (default os.LookupEnv).
	LookupKey func(envVar string) (string, bool)
	// CommandGuard vets run_command argv (for example refusing destructive or deploy
	// commands). When nil the model gets no run_command tool.
	CommandGuard func(argv []string) error
	// Sandbox confines every run_command (no network, nothing outside the worktree, a
	// clean environment). When nil the model gets no run_command tool, unless
	// UnconfinedCommands is set.
	Sandbox *Sandbox
	// UnconfinedCommands offers run_command without a Sandbox (still argv-checked, with a
	// clean environment). For tests and hosts that accept the risk; never set by ptm-link.
	UnconfinedCommands bool
	Client             *http.Client
	MaxTurns           int           // model requests per run (default 40)
	MaxRetries         int           // retries of one request after a transient error (default 3)
	MaxRetryWait       time.Duration // longest Retry-After waited out in the run (default 30s)
	RetryBase          time.Duration // first backoff for errors without Retry-After (default 1s)
	// RequestTimeout bounds one HTTP request (default 5m).
	RequestTimeout time.Duration
	// CommandTimeout bounds one run_command (default 10m).
	CommandTimeout time.Duration
	// MaxToolOutput bounds the text one tool call returns to the model (default 16 KiB).
	MaxToolOutput int
	// ProbeModels makes Capabilities check each keyed provider with GET {base}/models
	// (cached; see Probes) and offer only those whose key works, with their live chat models.
	// Off, Capabilities offers every provider whose key is present and makes no network call.
	ProbeModels bool
	// ProbeInterval is how long a passed probe is trusted (default 1h); ProbeRetry how soon a
	// transient failure is retried (default 5m); ProbeTimeout bounds one probe (default 15s).
	ProbeInterval time.Duration
	ProbeRetry    time.Duration
	ProbeTimeout  time.Duration

	// StateDir, when set, keeps each run's state on disk so a runner opened later on the
	// same directory (after a ptm-link restart or crash) can report and resume it; see
	// openai_state.go. ptm-link uses DefaultRunStateDir.
	StateDir string

	probeMu sync.Mutex
	probes  map[string]probeEntry

	loadOnce sync.Once
	mu       sync.Mutex
	runs     map[string]*openaiRun
	now      func() time.Time
}

// OpenAIProvider is one OpenAI-compatible endpoint.
type OpenAIProvider struct {
	Provider string `json:"provider"`
	// BaseURL is the API root; the runner posts to BaseURL + "/chat/completions".
	BaseURL string `json:"base_url"`
	// KeyEnv names the environment variable holding the API key; "" means no key (local
	// servers, anonymous endpoints). Only a keyless provider accepts a base_url option.
	KeyEnv string `json:"key_env,omitempty"`
	// Headers are sent with every request (for example OpenRouter's HTTP-Referer, X-Title).
	Headers map[string]string `json:"headers,omitempty"`
	Models  []string          `json:"models,omitempty"`
}

// LaunchSpec.Options this runner reads.
const (
	// OptMode "chat" sends Prompt once with no tools and reports the reply as the excerpt
	// (probes, non-coding prompts). Default: the worker tool loop.
	OptMode            = "mode"
	OptBaseURL         = "base_url"
	OptMaxTokens       = "max_tokens"
	OptTemperature     = "temperature"
	OptReasoningEffort = "reasoning_effort"
	OptMaxTurns        = "max_turns"
	// OptFinish "review" gives the finish tool verdict, reasons and changes arguments for a
	// reviewer run (PTM-519): the verdict then reaches the excerpt as a JSON object instead of
	// depending on the model writing JSON inside its report string.
	OptFinish = "finish"
)

// FinishReview is the OptFinish value for a reviewer run.
const FinishReview = "review"

// DefaultWorkerTimeout applies to runs whose LaunchSpec names no timeout.
const DefaultWorkerTimeout = 30 * time.Minute

const workerSystemPrompt = `You are a coding worker on one task, in a git worktree. Use the tools to read and change files; paths are relative to the worktree root. Change only what the task needs, and check your work. When you are done, call finish once with outcome "done" and a short report of what you changed and how you checked it. If you cannot complete the task, call finish with outcome "escalate" and say why. Do not stop without calling finish.`

const finishAck = "Finish received. ptm is verifying your work; if a check fails, you will hear about it here."

const finishNudge = "You have not called finish. Continue the task, or call finish with outcome done or escalate."

// openaiRun is one run. A worker run that ended with finish "done" keeps its conversation
// (worker) so a later Deliver, such as a verify failure, resumes it as a new leg under the
// same handle. cancel and done belong to the current leg and change only under mu.
type openaiRun struct {
	id        string
	saveMu    sync.Mutex // serializes saves of this run (openai_state.go)
	mu        sync.Mutex
	cancel    context.CancelFunc
	done      chan struct{} // closed once the leg has ended and its state is saved
	going     bool          // the leg still reads inbox; false from the moment it ends
	status    RunStatus
	usage     model.UsageDelta
	inbox     []string
	cancelled bool
	finished  time.Time
	reported  bool                // Inspect has returned the finished leg's status
	worker    *workerConversation // set while the run can resume with Deliver
	conv      *workerConversation // a worker run's conversation, going or not (nil in chat mode)
	closing   bool                // Close stopped the run: keep its file as it was
	calls     int                 // tool_call ids the runner made up so far (mu); see nextCallID
}

// workerConversation is what a finished worker run needs to go on: its settings, its
// worktree tools and the messages so far. msgs and changed change only under the run's mu,
// at whole turns.
type workerConversation struct {
	cfg      callConfig
	tools    *worktreeTools
	msgs     []chatMessage
	changed  []string // tools' changed files as of msgs
	maxTurns int
	timeout  time.Duration
}

// current returns the current leg's done channel and cancel func.
func (run *openaiRun) current() (chan struct{}, context.CancelFunc) {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.done, run.cancel
}

func closed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (run *openaiRun) usageSnapshot() *model.UsageDelta {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.usage.Requests == 0 {
		return nil
	}
	u := run.usage
	return &u
}

// NewOpenAICompatRunner returns a runner for the given presets.
func NewOpenAICompatRunner(providers map[string]OpenAIProvider) *OpenAICompatRunner {
	return &OpenAICompatRunner{Providers: providers}
}

var _ Runner = (*OpenAICompatRunner)(nil)

func (r *OpenAICompatRunner) adapter() string {
	if r.Adapter != "" {
		return r.Adapter
	}
	return AdapterOpenAICompat
}

func (r *OpenAICompatRunner) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *OpenAICompatRunner) key(p OpenAIProvider) (string, bool) {
	if p.KeyEnv == "" {
		return "", true
	}
	lookup := r.LookupKey
	if lookup == nil {
		lookup = os.LookupEnv
	}
	k, ok := lookup(p.KeyEnv)
	k = strings.TrimSpace(k)
	return k, ok && k != ""
}

func intOr(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

func durOr(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

// Capabilities lists the providers whose keys are present. With ProbeModels it lists only
// those whose cached probe passed (or is rate limited), with status and live models; without
// it, it makes no network calls.
func (r *OpenAICompatRunner) Capabilities(ctx context.Context) Capabilities {
	c := Capabilities{
		Adapter:        r.adapter(),
		SupportsLaunch: true,
		SupportsCancel: true,
		CancelMode:     CancelHardKill,
	}
	if r.ProbeModels {
		for _, p := range r.Probes(ctx, false) {
			if !p.Offered() {
				continue
			}
			checkedAt := p.CheckedAt
			c.Providers = append(c.Providers, ProviderOffering{Provider: p.Provider, Models: p.Models,
				Status: p.Status, ModelsTotal: p.ModelsTotal, CheckedAt: &checkedAt})
		}
		c.Available = len(c.Providers) > 0
		return c
	}
	names := make([]string, 0, len(r.Providers))
	for name := range r.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := r.Providers[name]
		if _, ok := r.key(p); !ok {
			continue
		}
		c.Providers = append(c.Providers, ProviderOffering{Provider: name, Models: p.Models})
	}
	c.Available = len(c.Providers) > 0
	return c
}

// callConfig is everything one run needs to talk to its provider.
type callConfig struct {
	provider string
	url      string
	key      string
	headers  map[string]string
	model    string
	effort   string
	extra    map[string]any
}

// Launch starts the run and returns at once; the run outlives ctx. Stop it with Cancel.
func (r *OpenAICompatRunner) Launch(_ context.Context, spec LaunchSpec) (Handle, error) {
	p, ok := r.Providers[spec.Provider]
	if !ok {
		return Handle{}, fmt.Errorf("openai runner: unknown provider %q", spec.Provider)
	}
	if strings.TrimSpace(spec.Model) == "" {
		return Handle{}, errors.New("openai runner: launch spec has no model")
	}
	if strings.TrimSpace(spec.Prompt) == "" {
		return Handle{}, errors.New("openai runner: launch spec has no prompt")
	}
	key, ok := r.key(p)
	if !ok {
		return Handle{}, fmt.Errorf("openai runner: no API key for %s (set %s)", spec.Provider, p.KeyEnv)
	}
	base := p.BaseURL
	if o := strings.TrimSpace(spec.Options[OptBaseURL]); o != "" {
		// A key goes only to its preset's URL, so a bad dispatch cannot send it elsewhere.
		if p.KeyEnv != "" {
			return Handle{}, fmt.Errorf("openai runner: %s uses an API key, so its base URL cannot be overridden", spec.Provider)
		}
		base = o
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return Handle{}, fmt.Errorf("openai runner: provider %s has no http(s) base URL", spec.Provider)
	}
	cfg := callConfig{
		provider: spec.Provider,
		url:      strings.TrimRight(base, "/") + "/chat/completions",
		key:      key,
		headers:  p.Headers,
		model:    spec.Model,
		effort:   firstNonBlank(spec.Options[OptReasoningEffort], spec.Effort),
		extra:    map[string]any{},
	}
	if v, err := strconv.Atoi(spec.Options[OptMaxTokens]); err == nil && v > 0 {
		cfg.extra["max_tokens"] = v
	}
	if v, err := strconv.ParseFloat(spec.Options[OptTemperature], 64); err == nil {
		cfg.extra["temperature"] = v
	}
	// Providers that do not know reasoning_effort reject it, so send it only when asked.
	if v := strings.TrimSpace(spec.Options[OptReasoningEffort]); v != "" {
		cfg.extra["reasoning_effort"] = v
	}

	chat := spec.Options[OptMode] == "chat"
	var tools *worktreeTools
	if !chat {
		var err error
		if tools, err = newWorktreeTools(spec.Dir(), r); err != nil {
			return Handle{}, err
		}
		tools.review = spec.Options[OptFinish] == FinishReview
	}
	maxTurns := intOr(r.MaxTurns, 40)
	if v, err := strconv.Atoi(spec.Options[OptMaxTurns]); err == nil && v > 0 && v < maxTurns {
		maxTurns = v
	}
	timeout := DefaultWorkerTimeout
	if spec.TimeoutSec > 0 {
		timeout = time.Duration(spec.TimeoutSec) * time.Second
	}

	r.loadSaved()
	id := newOpenAIRunID(spec.RunID)
	run := &openaiRun{id: id}
	run.usage = model.UsageDelta{Provider: spec.Provider, Model: spec.Model, Effort: cfg.effort}
	var w *workerConversation
	if !chat {
		w = &workerConversation{cfg: cfg, tools: tools, maxTurns: maxTurns, timeout: timeout, msgs: []chatMessage{
			{Role: "system", Content: text(workerSystemPrompt)},
			{Role: "user", Content: text(spec.Prompt)},
		}}
		run.conv = w
	}
	r.mu.Lock()
	if r.runs == nil {
		r.runs = map[string]*openaiRun{}
	}
	r.pruneLocked()
	// Published with its leg going: every run in r.runs has a done channel and a cancel func.
	run.mu.Lock()
	if chat {
		r.startLegLocked(run, cfg, timeout, nil, func(ctx context.Context) RunStatus { return r.chatOnce(ctx, run, cfg, spec.Prompt) })
	} else {
		r.startLegLocked(run, cfg, timeout, w, func(ctx context.Context) RunStatus { return r.workerLoop(ctx, run, w) })
	}
	run.mu.Unlock()
	r.runs[id] = run
	r.mu.Unlock()
	r.save(run)
	return Handle{Adapter: r.adapter(), ExternalID: id, WorktreePath: spec.WorktreePath, Branch: spec.TaskBranch, CancelMode: CancelHardKill}, nil
}

// startLegLocked runs body in the background as the run's current leg, with its own timeout.
// When the leg ends with StateSucceeded and w is set, the run keeps w so Deliver can resume
// it; if messages arrived too late for the leg to read them, it goes on with them at once,
// with a new timeout. The caller holds run.mu.
func (r *OpenAICompatRunner) startLegLocked(run *openaiRun, cfg callConfig, timeout time.Duration, w *workerConversation, body func(ctx context.Context) RunStatus) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	done := make(chan struct{})
	run.cancel, run.done, run.going = cancel, done, true
	run.status = RunStatus{State: StateRunning}
	run.cancelled, run.reported, run.finished, run.worker = false, false, time.Time{}, nil
	go func() {
		start := r.clock()
		for {
			st := body(ctx)
			cancel()
			run.mu.Lock()
			switch {
			case run.cancelled:
				st = RunStatus{State: StateCancelled, Error: "cancelled", Excerpt: st.Excerpt}
			case errors.Is(ctx.Err(), context.DeadlineExceeded) && st.State != StateSucceeded:
				st = RunStatus{State: StateTimedOut, Error: fmt.Sprintf("timed out after %s", timeout), Excerpt: st.Excerpt}
			}
			resumable := st.State == StateSucceeded && w != nil
			if resumable && len(run.inbox) > 0 && !run.closing {
				ctx, cancel = context.WithTimeout(context.Background(), timeout)
				run.cancel = cancel
				run.mu.Unlock()
				continue
			}
			st.Error = cfg.scrub(st.Error)
			st.Excerpt = TailExcerpt(cfg.scrub(st.Excerpt), DefaultExcerptBytes)
			st.DurationMS = r.clock().Sub(start).Milliseconds()
			run.status = st
			run.finished = r.clock()
			if resumable {
				run.worker = w
			}
			run.going = false
			run.mu.Unlock()
			break
		}
		r.save(run) // keeps a resumable worker's file, removes any other's
		close(done)
	}()
}

// scrub removes this run's key, and anything else that looks like a credential.
func (c callConfig) scrub(s string) string {
	if c.key != "" {
		s = strings.ReplaceAll(s, c.key, "[redacted]")
	}
	return redact.Text(s)
}

// Inspect implements Runner. A rate-limited run has stopped: StateRateLimited (with
// ResumeAt when known) tells the orchestrator to fail over or retry later. A handle this
// process does not know reports StateMissing; one reloaded from StateDir that was going when
// ptm-link stopped reports StateMissing with Interrupted and the usage counted so far.
func (r *OpenAICompatRunner) Inspect(_ context.Context, h Handle) (RunStatus, error) {
	run := r.lookup(h)
	if run == nil {
		return RunStatus{State: StateMissing}, nil
	}
	if done, _ := run.current(); !closed(done) {
		return RunStatus{State: StateRunning, ActiveRunID: h.ExternalID, Usage: run.usageSnapshot()}, nil
	}
	run.mu.Lock()
	st := run.status
	run.reported = true
	run.mu.Unlock()
	st.Usage = run.usageSnapshot()
	return st, nil
}

// Wait blocks until the run finishes or ctx ends, then returns its status. A run that a
// message resumed meanwhile has not finished.
func (r *OpenAICompatRunner) Wait(ctx context.Context, h Handle) (RunStatus, error) {
	run := r.lookup(h)
	if run == nil {
		return RunStatus{State: StateMissing}, ErrUnknownHandle
	}
	for {
		done, _ := run.current()
		select {
		case <-done:
			if cur, _ := run.current(); cur == done {
				return r.Inspect(ctx, h)
			}
		case <-ctx.Done():
			return RunStatus{State: StateRunning, ActiveRunID: h.ExternalID}, ctx.Err()
		}
	}
}

// Deliver queues text as a user message; the model reads it before its next turn. A worker
// run that already called finish "done" (as every run has by the time ptm verifies it)
// resumes: the model gets its conversation back with text as a new user message, in the same
// worktree and under the same handle, so Inspect reports it running again. Other finished
// runs (failed, cancelled, timed out, chat mode) refuse. A run reloaded from StateDir as
// interrupted resumes the same way, from its last whole turn.
func (r *OpenAICompatRunner) Deliver(_ context.Context, h Handle, msg string) error {
	run := r.lookup(h)
	if run == nil {
		return ErrUnknownHandle
	}
	if strings.TrimSpace(msg) == "" {
		return errors.New("openai runner: empty message")
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.going {
		run.inbox = append(run.inbox, msg)
		return nil
	}
	w := run.worker
	if w == nil || (run.status.State != StateSucceeded && !run.status.Interrupted) {
		return errors.New("openai runner: the run has finished")
	}
	cfg, err := r.resumeConfig(w.cfg)
	if err != nil {
		return err
	}
	w.cfg = cfg
	run.inbox = append(run.inbox, msg)
	r.startLegLocked(run, w.cfg, w.timeout, w, func(ctx context.Context) RunStatus { return r.workerLoop(ctx, run, w) })
	go r.save(run)
	return nil
}

// Cancel aborts the in-flight request and any running command, and waits (up to ctx) for
// the run to stop. Cancelling a finished run is a no-op.
func (r *OpenAICompatRunner) Cancel(ctx context.Context, h Handle, _ string) error {
	run := r.lookup(h)
	if run == nil {
		return ErrUnknownHandle
	}
	run.mu.Lock()
	done, cancel := run.done, run.cancel
	if closed(done) {
		if run.status.Interrupted {
			// A reloaded run nobody will resume: end it and drop its file.
			run.status = RunStatus{State: StateCancelled, Error: "cancelled"}
			run.worker = nil
			run.mu.Unlock()
			r.save(run)
			return nil
		}
		run.mu.Unlock()
		return nil
	}
	run.cancelled = run.going // a leg that has ended keeps its result
	run.mu.Unlock()
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *OpenAICompatRunner) lookup(h Handle) *openaiRun {
	if h.Adapter != r.adapter() {
		return nil
	}
	r.loadSaved()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runs[h.ExternalID]
}

func (r *OpenAICompatRunner) pruneLocked() {
	cutoff := r.clock().Add(-finishedRetention)
	for id, run := range r.runs {
		run.mu.Lock()
		old := !run.finished.IsZero() && run.finished.Before(cutoff)
		run.mu.Unlock()
		if old {
			delete(r.runs, id)
			if p := r.statePath(id); p != "" {
				_ = os.Remove(p)
			}
		}
	}
}

func newOpenAIRunID(runID int64) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	if runID > 0 {
		return fmt.Sprintf("openai-%d-%s", runID, hex.EncodeToString(b[:]))
	}
	return "openai-" + hex.EncodeToString(b[:])
}

// nextCallID hands out a synthetic tool_call id, unique across the whole run (PTM-456): the
// run counts the ids it has made up, so no two assistant messages in its history carry the
// same id even over many turns, legs and resumes. A per-turn index would repeat call_0 in
// every turn, and providers that require unique ids then reject the second request with 400.
func (r *OpenAICompatRunner) nextCallID(run *openaiRun) string {
	run.mu.Lock()
	run.calls++
	n := run.calls
	run.mu.Unlock()
	return fmt.Sprintf("call_%d", n)
}

func firstNonBlank(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// ---- the loop ----

type chatMessage struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	// ExtraContent is provider data on the call that must be echoed back
	// unchanged, such as Gemini's extra_content.google.thought_signature:
	// without it Gemini rejects the next request with HTTP 400 (PTM-406).
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

func text(s string) *string { return &s }

func (r *OpenAICompatRunner) chatOnce(ctx context.Context, run *openaiRun, cfg callConfig, prompt string) RunStatus {
	msgs := []chatMessage{{Role: "user", Content: text(prompt)}}
	reply, err := r.complete(ctx, run, cfg, msgs, nil)
	if err != nil {
		return errorStatus(err, r.clock())
	}
	if reply.content == "" {
		return RunStatus{State: StateFailed, Error: "empty reply (finish_reason " + reply.finishReason + ")"}
	}
	return RunStatus{State: StateSucceeded, Excerpt: reply.content}
}

// workerLoop runs the tool loop on w's conversation until the model calls finish, for at
// most w.maxTurns turns. It leaves w.msgs complete (every tool call answered), so a finished
// run can be resumed with a new user message.
func (r *OpenAICompatRunner) workerLoop(ctx context.Context, run *openaiRun, w *workerConversation) RunStatus {
	cfg, tools, maxTurns := w.cfg, w.tools, w.maxTurns
	run.mu.Lock()
	msgs := w.msgs
	run.mu.Unlock()
	defer func() {
		run.mu.Lock()
		w.commitLocked(msgs)
		run.mu.Unlock()
	}()
	defs := tools.definitions()
	nudges := 0
	for turn := 0; turn < maxTurns; turn++ {
		if ctx.Err() != nil {
			return RunStatus{State: StateFailed, Error: ctx.Err().Error()}
		}
		run.mu.Lock()
		for _, m := range run.inbox {
			msgs = append(msgs, chatMessage{Role: "user", Content: text(m)})
		}
		run.inbox = nil
		w.commitLocked(msgs) // a whole turn: every tool call answered
		run.mu.Unlock()
		r.save(run)

		reply, err := r.complete(ctx, run, cfg, msgs, defs)
		if err != nil {
			return errorStatus(err, r.clock())
		}
		r.save(run) // the usage of this request
		am := chatMessage{Role: "assistant", ToolCalls: reply.toolCalls}
		if reply.content != "" || len(reply.toolCalls) == 0 {
			am.Content = text(reply.content)
		}
		msgs = append(msgs, am)
		if len(reply.toolCalls) == 0 {
			if nudges >= 2 {
				return RunStatus{State: StateFailed, Error: "the model stopped without calling finish", Excerpt: reply.content}
			}
			nudges++
			msgs = append(msgs, chatMessage{Role: "user", Content: text(finishNudge)})
			continue
		}
		for i, tc := range reply.toolCalls {
			out, fin := tools.call(ctx, tc.Function.Name, tc.Function.Arguments)
			if fin != nil {
				// Answer finish and any calls after it, so the conversation stays valid if a
				// verify failure resumes it.
				msgs = append(msgs, chatMessage{Role: "tool", ToolCallID: tc.ID, Content: text(finishAck)})
				for _, rest := range reply.toolCalls[i+1:] {
					msgs = append(msgs, chatMessage{Role: "tool", ToolCallID: rest.ID, Content: text("Not run: you called finish first.")})
				}
				return fin.status(tools.changedFiles())
			}
			msgs = append(msgs, chatMessage{Role: "tool", ToolCallID: tc.ID, Content: text(cfg.scrub(out))})
		}
	}
	return RunStatus{State: StateFailed, Error: fmt.Sprintf("the model did not finish within %d turns", maxTurns)}
}

// ---- one request ----

type completion struct {
	content      string
	toolCalls    []toolCall
	finishReason string
}

type chatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content   json.RawMessage `json:"content"`
			ToolCalls []toolCall      `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int64    `json:"prompt_tokens"`
		CompletionTokens    int64    `json:"completion_tokens"`
		PromptCacheHit      int64    `json:"prompt_cache_hit_tokens"`
		Cost                *float64 `json:"cost"`
		PromptTokensDetails *struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error json.RawMessage `json:"error"`
}

const maxResponseBytes = 8 << 20

// complete posts one chat request, retrying transient errors and short rate limits.
func (r *OpenAICompatRunner) complete(ctx context.Context, run *openaiRun, cfg callConfig, msgs []chatMessage, tools []any) (completion, error) {
	body := map[string]any{"model": cfg.model, "messages": msgs, "stream": false}
	for k, v := range cfg.extra {
		body[k] = v
	}
	if len(tools) > 0 {
		body["tools"] = tools
		body["tool_choice"] = "auto"
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return completion{}, err
	}
	backoff := durOr(r.RetryBase, time.Second)
	maxRetries := intOr(r.MaxRetries, 3)
	for attempt := 0; ; attempt++ {
		c, apiErr := r.post(ctx, run, cfg, payload)
		if apiErr == nil {
			return c, nil
		}
		if ctx.Err() != nil {
			return completion{}, ctx.Err()
		}
		wait, ok := apiErr.retryWait(backoff, durOr(r.MaxRetryWait, 30*time.Second))
		if !ok || attempt >= maxRetries {
			return completion{}, apiErr
		}
		backoff *= 2
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return completion{}, ctx.Err()
		case <-t.C:
		}
	}
}

func (r *OpenAICompatRunner) post(ctx context.Context, run *openaiRun, cfg callConfig, payload []byte) (completion, *APIError) {
	rctx, cancel := context.WithTimeout(ctx, durOr(r.RequestTimeout, 5*time.Minute))
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, cfg.url, bytes.NewReader(payload))
	if err != nil {
		return completion{}, &APIError{Category: "request_error", Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range cfg.headers {
		req.Header.Set(k, v)
	}
	if cfg.key != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.key)
	}
	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return completion{}, &APIError{Category: "cancelled", Message: ctx.Err().Error()}
		}
		// Network errors and per-request timeouts are worth a retry.
		return completion{}, &APIError{Category: "network_error", Message: cfg.scrub(err.Error()), Transient: true}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return completion{}, &APIError{Status: resp.StatusCode, Category: "network_error", Message: cfg.scrub(err.Error()), Transient: true}
	}
	var cr chatResponse
	jsonErr := json.Unmarshal(raw, &cr)
	if resp.StatusCode/100 != 2 || (len(cr.Choices) == 0 && hasError(cr.Error)) {
		return completion{}, classifyAPIError(resp.StatusCode, resp.Header, raw, r.clock(), cfg.scrub)
	}
	if jsonErr != nil || len(cr.Choices) == 0 {
		return completion{}, &APIError{Status: resp.StatusCode, Category: "bad_response", Message: cfg.scrub(TailExcerpt(string(raw), 240)), Transient: true}
	}
	r.addUsage(run, cr)
	ch := cr.Choices[0]
	c := completion{content: contentText(ch.Message.Content), toolCalls: ch.Message.ToolCalls, finishReason: ch.FinishReason}
	for i := range c.toolCalls {
		if c.toolCalls[i].ID == "" {
			c.toolCalls[i].ID = r.nextCallID(run)
		}
		c.toolCalls[i].Type = "function"
	}
	return c, nil
}

func (r *OpenAICompatRunner) addUsage(run *openaiRun, cr chatResponse) {
	run.mu.Lock()
	defer run.mu.Unlock()
	run.usage.Requests++
	// The provider echoes its own name for what served the request: a dated snapshot
	// (gpt-4o-2024-11-20), a prefixed id (models/gemini-...) or an alias. Pricing and
	// reports key off the configured slug, so usage.Model stays what was launched
	// (PTM-457); the echoed name is never recorded in its place.
	u := cr.Usage
	if u == nil {
		return
	}
	cached := u.PromptCacheHit
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > cached {
		cached = u.PromptTokensDetails.CachedTokens
	}
	in := u.PromptTokens - cached
	if in < 0 {
		in = 0
	}
	run.usage.InputTokens += in
	run.usage.CachedTokens += cached
	run.usage.OutputTokens += u.CompletionTokens
	if u.Cost != nil {
		total := *u.Cost
		if run.usage.CostUSD != nil {
			total += *run.usage.CostUSD
		}
		run.usage.CostUSD = &total
	}
}

// contentText reads message content given as a string, null, or an array of text parts.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return ""
}

func hasError(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "{}"
}
