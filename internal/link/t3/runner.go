package t3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"ptm/internal/link/runner"
)

// Runner launches dispatched work as T3 Code threads through the documented t3 CLI
// (verified against t3@0.1.15), so every agent run stays live and inspectable in T3. All
// T3 knowledge lives here, behind runner.Runner (PTM-262, PTM-300).
//
// t3@0.1.15 has no CLI cancel or interrupt, so Cancel is a soft hook stop: the session is
// marked in the cancel registry (which `ptm-link hook` checks to deny further edits) and the
// thread is told to stop. Use the thread link for a hard abort.
type Runner struct {
	Bin     string // path of the t3 command
	BaseDir string // T3 Code data directory (T3CODE_HOME), "" for t3's default
	// Cancels records soft-stopped sessions; nil uses runner.NewCancelRegistry("").
	Cancels *runner.CancelRegistry
	// LaunchTimeout bounds `t3 thread start` (which may create a worktree). Default 2m.
	LaunchTimeout time.Duration
	// CallTimeout bounds show and send. Default 30s.
	CallTimeout time.Duration
	// SettingsPath is T3's settings.json, read for the provider instances it can launch;
	// "" derives it from BaseDir, $T3CODE_HOME or ~/.t3.
	SettingsPath string
	// LookPath finds a provider driver's CLI (claude, agy, codex); nil uses exec.LookPath.
	LookPath func(string) (string, error)
}

var _ runner.Runner = (*Runner)(nil)

// SessionKey is the agent session key ptm uses for a T3 thread.
func SessionKey(threadID string) string { return "t3:" + threadID }

func (r *Runner) cancels() *runner.CancelRegistry {
	if r.Cancels == nil {
		r.Cancels = runner.NewCancelRegistry("")
	}
	return r.Cancels
}

func (r *Runner) exec(ctx context.Context, timeout time.Duration, stdin string, args ...string) ([]byte, error) {
	if r.Bin == "" {
		return nil, errors.New("the t3 command was not found")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if r.BaseDir != "" {
		args = append(args, "--base-dir", r.BaseDir)
	}
	cmd := exec.CommandContext(ctx, r.Bin, args...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = os.Environ()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		name := strings.Join(args[:min(2, len(args))], " ")
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("t3 %s: %w: %s", name, err, runner.TailExcerpt(msg, 1000))
		}
		return nil, fmt.Errorf("t3 %s: %w", name, err)
	}
	return out, nil
}

func (r *Runner) launchTimeout() time.Duration {
	if r.LaunchTimeout > 0 {
		return r.LaunchTimeout
	}
	return 2 * time.Minute
}

func (r *Runner) callTimeout() time.Duration {
	if r.CallTimeout > 0 {
		return r.CallTimeout
	}
	return 30 * time.Second
}

// Capabilities probes `t3 status --json` and lists the providers T3 can launch here
// (providers). It never launches anything.
func (r *Runner) Capabilities(ctx context.Context) runner.Capabilities {
	c := runner.Capabilities{
		Adapter:          runner.AdapterT3,
		SupportsLaunch:   true,
		SupportsCancel:   true,
		CancelMode:       runner.CancelSoftHookStop,
		SupportsWorktree: true,
		LiveUI:           true,
	}
	out, err := r.exec(ctx, 10*time.Second, "", "status", "--json")
	if err != nil {
		return c
	}
	var st struct {
		Service struct {
			Installed        bool   `json:"installed"`
			InstalledVersion string `json:"installedVersion"`
		} `json:"service"`
	}
	if json.Unmarshal(out, &st) == nil {
		c.Available, c.Version = st.Service.Installed, st.Service.InstalledVersion
	}
	if c.Available {
		c.Providers = r.providers()
	}
	return c
}

// threadView is the part of `t3 thread show --json` the runner reads.
type threadView struct {
	Thread struct {
		ThreadID            string  `json:"threadId"`
		Link                string  `json:"link"`
		Status              string  `json:"status"`
		LatestRunID         *string `json:"latestRunId"`
		ActiveRunID         *string `json:"activeRunId"`
		Branch              *string `json:"branch"`
		WorktreePath        *string `json:"worktreePath"`
		PendingRequestCount int     `json:"pendingRequestCount"`
		Archived            bool    `json:"archived"`
	} `json:"thread"`
	Error *string `json:"error"`
}

func (r *Runner) show(ctx context.Context, threadID string) (threadView, error) {
	var v threadView
	out, err := r.exec(ctx, r.callTimeout(), "", "thread", "show", "--messages", "1", "--json", threadID)
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return v, fmt.Errorf("t3 thread show: unreadable JSON: %w", err)
	}
	return v, nil
}

// InstanceID maps ptm's logical provider to t3's provider instance id. T3 calls the Claude
// Code provider claudeAgent; antigravity and codex keep their names. Unknown providers pass
// through, so a user-added instance id still works.
func InstanceID(provider string) string {
	if provider == "claude" {
		return "claudeAgent"
	}
	return provider
}

// EffortOption is the t3 --option id that carries reasoning effort for a provider:
// effort (Claude), thought_level (Antigravity), reasoningEffort (Codex).
func EffortOption(provider string) string {
	switch provider {
	case "antigravity":
		return "thought_level"
	case "codex":
		return "reasoningEffort"
	}
	return "effort"
}

// Launch starts a thread with the prompt on stdin (never on the command line, so packets
// cannot hit ARG_MAX or show in ps), then reads it back to bind the handle.
//
// With spec.WorktreePath set the thread runs in that existing worktree (failover, retry);
// otherwise, with spec.ParentBranch set, t3 creates a worktree from the parent branch on
// spec.TaskBranch. spec.Provider is ptm's logical provider, mapped to t3's provider instance
// id (InstanceID), and spec.Effort becomes that provider's effort option (EffortOption).
// spec.Env and spec.Command do not apply: T3 runs the agent in its own service.
func (r *Runner) Launch(ctx context.Context, spec runner.LaunchSpec) (runner.Handle, error) {
	project := spec.RepoPath
	if spec.WorktreePath != "" {
		project = spec.WorktreePath
	}
	switch {
	case project == "":
		return runner.Handle{}, errors.New("t3 runner: launch spec has no repo or worktree path")
	case strings.TrimSpace(spec.Prompt) == "":
		return runner.Handle{}, errors.New("t3 runner: launch spec has no prompt")
	case (spec.Provider == "") != (spec.Model == ""):
		return runner.Handle{}, errors.New("t3 runner: provider and model go together")
	case (len(spec.Options) > 0 || spec.Effort != "") && spec.Provider == "":
		return runner.Handle{}, errors.New("t3 runner: model options need a provider and model")
	case spec.TaskBranch != "" && spec.ParentBranch == "" && spec.WorktreePath == "":
		return runner.Handle{}, errors.New("t3 runner: a task branch needs its parent branch")
	}
	args := []string{"thread", "start", project, "-", "--title", launchTitle(spec), "--json"}
	if spec.Provider != "" {
		args = append(args, "--provider", InstanceID(spec.Provider), "--model", spec.Model)
		opts := make(map[string]string, len(spec.Options)+1)
		for k, v := range spec.Options {
			opts[k] = v
		}
		if spec.Effort != "" {
			opts[EffortOption(spec.Provider)] = spec.Effort
		}
		keys := make([]string, 0, len(opts))
		for k := range opts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "--option", k+"="+opts[k])
		}
	}
	if spec.WorktreePath == "" && spec.ParentBranch != "" {
		args = append(args, "--worktree", spec.ParentBranch)
		if spec.TaskBranch != "" {
			args = append(args, "--branch", spec.TaskBranch)
		}
	}
	out, err := r.exec(ctx, r.launchTimeout(), spec.Prompt, args...)
	if err != nil && spec.RepoPath != "" && isNoProject(err) {
		// A checkout T3 has never seen fails every launch (PTM-412). Register the main
		// checkout once, which also lets T3 match ptm's worktrees of it through git, and retry.
		if _, addErr := r.exec(ctx, r.callTimeout(), "", "project", "add", spec.RepoPath); addErr != nil {
			return runner.Handle{}, fmt.Errorf("%w (registering %s as a T3 project also failed: %v)", err, spec.RepoPath, addErr)
		}
		out, err = r.exec(ctx, r.launchTimeout(), spec.Prompt, args...)
	}
	if err != nil {
		return runner.Handle{}, err
	}
	var started struct {
		ThreadID string  `json:"threadId"`
		RunID    *string `json:"runId"`
	}
	if err := json.Unmarshal(out, &started); err != nil || started.ThreadID == "" {
		return runner.Handle{}, fmt.Errorf("t3 thread start: no thread id in its output")
	}
	h := runner.Handle{
		Adapter:      runner.AdapterT3,
		ExternalID:   started.ThreadID,
		SessionKey:   SessionKey(started.ThreadID),
		CancelMode:   runner.CancelSoftHookStop,
		WorktreePath: spec.WorktreePath,
		Branch:       spec.TaskBranch,
	}
	// A retried launch in a thread id we soft-stopped before must not stay denied.
	_ = r.cancels().Clear(h.SessionKey)
	// The thread exists even if this read fails; return what we know rather than lose it.
	if v, err := r.show(ctx, started.ThreadID); err == nil {
		h.ThreadURL = v.Thread.Link
		if v.Thread.WorktreePath != nil {
			h.WorktreePath = *v.Thread.WorktreePath
		}
		if v.Thread.Branch != nil {
			h.Branch = *v.Thread.Branch
		}
	}
	return h, nil
}

// isNoProject reports whether t3 refused a launch because no T3 Code project contains its path.
func isNoProject(err error) bool {
	return strings.Contains(err.Error(), "No T3 Code project matches")
}

func launchTitle(spec runner.LaunchSpec) string {
	title := strings.TrimSpace(spec.Title)
	switch {
	case spec.TaskKey != "" && title != "":
		title = spec.TaskKey + ": " + title
	case spec.TaskKey != "":
		title = spec.TaskKey
	case title == "":
		title = "ptm dispatch"
	}
	title = strings.Join(strings.Fields(title), " ")
	if r := []rune(title); len(r) > 80 {
		title = string(r[:79]) + "…"
	}
	return title
}

var rateLimitText = regexp.MustCompile(`(?i)\b429\b|rate[ _-]?limit|quota|usage limit|too many requests|overloaded|resource[ _]exhausted`)

// Inspect maps `t3 thread show` onto a run state.
func (r *Runner) Inspect(ctx context.Context, h runner.Handle) (runner.RunStatus, error) {
	if h.ExternalID == "" {
		return runner.RunStatus{State: runner.StateMissing}, runner.ErrUnknownHandle
	}
	v, err := r.show(ctx, h.ExternalID)
	if err != nil {
		if msg := strings.ToLower(err.Error()); strings.Contains(msg, "no longer available") || strings.Contains(msg, "not found") {
			return runner.RunStatus{State: runner.StateMissing, Error: runner.TailExcerpt(err.Error(), 240)}, nil
		}
		return runner.RunStatus{}, err
	}
	return statusOf(v, r.cancelled(h)), nil
}

func (r *Runner) cancelled(h runner.Handle) bool {
	key := h.SessionKey
	if key == "" {
		key = SessionKey(h.ExternalID)
	}
	ok, _ := r.cancels().Cancelled(key)
	return ok
}

func statusOf(v threadView, cancelled bool) runner.RunStatus {
	th := v.Thread
	st := runner.RunStatus{Archived: th.Archived}
	if th.ActiveRunID != nil {
		st.ActiveRunID = *th.ActiveRunID
	}
	errText := ""
	if v.Error != nil {
		errText = strings.TrimSpace(*v.Error)
	}
	status := strings.ToLower(th.Status)
	switch {
	case th.Archived:
		st.State = runner.StateMissing
	case cancelled:
		st.State = runner.StateCancelled // still running in T3 if ActiveRunID is set
	case st.ActiveRunID != "":
		st.State = runner.StateRunning
	case status == "failed" || status == "rolled_back":
		st.State = runner.StateFailed
		if rateLimitText.MatchString(errText) {
			st.State = runner.StateRateLimited
		}
	case strings.Contains(status, "interrupt") || strings.Contains(status, "cancel"):
		st.State = runner.StateCancelled
	case status == "idle" || status == "completed" || status == "":
		st.State = runner.StateIdle
	default: // queued, starting, running ... without an active run id yet
		st.State = runner.StateRunning
	}
	if th.PendingRequestCount > 0 && st.State == runner.StateRunning {
		st.State = runner.StateIdle
		errText = fmt.Sprintf("waiting for %d answer(s) in the thread", th.PendingRequestCount)
	}
	if errText != "" {
		st.Error = runner.TailExcerpt(errText, 1000)
	}
	return st
}

// Deliver sends follow-up instructions (verify failures, conflict packets) on stdin. A busy
// thread gets them as its next turn; nothing is interrupted.
func (r *Runner) Deliver(ctx context.Context, h runner.Handle, text string) error {
	if h.ExternalID == "" {
		return runner.ErrUnknownHandle
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("t3 runner: nothing to deliver")
	}
	if r.cancelled(h) {
		return errors.New("t3 runner: the run was cancelled")
	}
	_, err := r.exec(ctx, r.callTimeout(), text, "thread", "send", h.ExternalID, "-")
	return err
}

// Cancel soft-stops the run: the session's further edits are denied by ptm-link hooks, and
// the thread is told to stop. The registry is written first, so a failed send still leaves
// the edits denied.
func (r *Runner) Cancel(ctx context.Context, h runner.Handle) error {
	if h.ExternalID == "" {
		return runner.ErrUnknownHandle
	}
	key := h.SessionKey
	if key == "" {
		key = SessionKey(h.ExternalID)
	}
	if err := r.cancels().Mark(key, "dispatch run cancelled"); err != nil {
		return fmt.Errorf("t3 runner: record cancel: %w", err)
	}
	if _, err := r.exec(ctx, r.callTimeout(), runner.CancelStopText, "thread", "send", h.ExternalID, "-"); err != nil {
		return fmt.Errorf("t3 runner: edits are denied, but the stop message failed: %w", err)
	}
	return nil
}
