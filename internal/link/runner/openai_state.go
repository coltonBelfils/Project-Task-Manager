package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ptm/internal/model"
)

// Persisted runs (PTM-471). With StateDir set, OpenAICompatRunner writes each run's state to
// StateDir/<handle>.json (0600) after every model turn: the conversation so far (only whole
// turns, every tool call answered), the usage counted, queued messages, and the call settings
// without the API key. A runner opened later on the same StateDir reloads those files, so a
// ptm-link restart or crash no longer loses the run's turns and token counts: Inspect reports a
// run that was going as interrupted (StateMissing with Interrupted and its Usage), and Deliver
// resumes it from its last whole turn. A run that ended for good (failed, cancelled, timed out,
// chat mode) removes its file; a worker that finished "done" keeps it, so a verify failure can
// still resume it after a restart, until it is pruned.

// interruptedError is what Inspect reports for a reloaded run that was going when ptm-link stopped.
const interruptedError = "interrupted: ptm-link stopped during the run; delivering a message resumes it from its last whole turn"

const savedRunVersion = 1

// savedRun is one run's file. It never holds the API key: the key is looked up again from
// the provider preset when the run resumes.
type savedRun struct {
	Version  int              `json:"version"`
	Handle   string           `json:"handle"`
	Status   RunStatus        `json:"status"`
	Usage    model.UsageDelta `json:"usage"`
	Inbox    []string         `json:"inbox,omitempty"`
	Finished time.Time        `json:"finished,omitzero"`
	Worker   *savedWorker     `json:"worker,omitempty"`
}

type savedWorker struct {
	Provider  string         `json:"provider"`
	URL       string         `json:"url"`
	Model     string         `json:"model"`
	Effort    string         `json:"effort,omitempty"`
	Extra     map[string]any `json:"extra,omitempty"`
	Root      string         `json:"root"`
	Changed   []string       `json:"changed,omitempty"`
	Messages  []chatMessage  `json:"messages"`
	MaxTurns  int            `json:"max_turns"`
	TimeoutMS int64          `json:"timeout_ms"`
	Review    bool           `json:"review,omitempty"` // OptFinish review (PTM-519)
}

// DefaultRunStateDir is $XDG_STATE_HOME/ptm/runs, or ~/.local/state/ptm/runs.
func DefaultRunStateDir() string {
	p := DefaultCancelPath()
	if p == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(p), "runs")
}

var savedRunName = regexp.MustCompile(`^openai-[0-9a-z-]+\.json$`)

func (r *OpenAICompatRunner) statePath(id string) string {
	if r.StateDir == "" || id == "" {
		return ""
	}
	return filepath.Join(r.StateDir, id+".json")
}

// commitLocked records w's conversation as of a whole turn, for save. The caller holds run.mu.
func (w *workerConversation) commitLocked(msgs []chatMessage) {
	w.msgs = msgs
	w.changed = w.tools.changedFiles()
}

// save writes run's state, or removes its file once the run has ended and cannot resume.
// It is best effort: a run goes on even if its state cannot be written. Saves are serialized
// per run and each reads the run's latest state, so the last one wins.
func (r *OpenAICompatRunner) save(run *openaiRun) {
	path := r.statePath(run.id)
	if path == "" {
		return
	}
	run.saveMu.Lock()
	defer run.saveMu.Unlock()
	run.mu.Lock()
	if run.closing {
		// Closing the runner keeps the last whole turn on disk, as a crash would.
		run.mu.Unlock()
		return
	}
	ended := !run.finished.IsZero()
	resumable := run.worker != nil && (run.status.State == StateSucceeded || run.status.Interrupted)
	if ended && !resumable {
		run.mu.Unlock()
		_ = os.Remove(path)
		return
	}
	s := savedRun{Version: savedRunVersion, Handle: run.id, Status: run.status, Usage: run.usage,
		Inbox: append([]string(nil), run.inbox...), Finished: run.finished}
	s.Status.Usage = nil
	if w := run.conv; w != nil {
		s.Worker = &savedWorker{Provider: w.cfg.provider, URL: w.cfg.url, Model: w.cfg.model, Effort: w.cfg.effort,
			Extra: w.cfg.extra, Root: w.tools.root, Changed: w.changed, Messages: w.msgs,
			MaxTurns: w.maxTurns, TimeoutMS: w.timeout.Milliseconds(), Review: w.tools.review}
	}
	b, err := json.Marshal(s)
	run.mu.Unlock()
	if err != nil {
		return
	}
	_ = WriteFileAtomic(path, b)
}

// WriteFileAtomic replaces path, which only the user may read, making its folder if needed.
func WriteFileAtomic(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".run-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // a no-op once renamed
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// loadSaved reloads the runs in StateDir, once, before the runner first uses its run table.
func (r *OpenAICompatRunner) loadSaved() {
	r.loadOnce.Do(func() {
		if r.StateDir == "" {
			return
		}
		entries, err := os.ReadDir(r.StateDir)
		if err != nil {
			return
		}
		now := r.clock()
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.runs == nil {
			r.runs = map[string]*openaiRun{}
		}
		for _, e := range entries {
			if e.IsDir() || !savedRunName.MatchString(e.Name()) {
				continue
			}
			path := filepath.Join(r.StateDir, e.Name())
			run, err := r.restore(path, now)
			if err != nil || run == nil {
				_ = os.Remove(path) // unreadable, foreign or expired: nothing to resume
				continue
			}
			if _, dup := r.runs[run.id]; !dup {
				r.runs[run.id] = run
			}
		}
	})
}

// restore rebuilds one run from its file. A run that was going comes back interrupted. It
// returns nil for a file that has expired or names another handle.
func (r *OpenAICompatRunner) restore(path string, now time.Time) (*openaiRun, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s savedRun
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	if s.Version != savedRunVersion || s.Handle+".json" != filepath.Base(path) {
		return nil, errors.New("not a saved run")
	}
	if !s.Finished.IsZero() && s.Finished.Before(now.Add(-finishedRetention)) {
		return nil, nil
	}
	done := make(chan struct{})
	close(done)
	run := &openaiRun{id: s.Handle, done: done, cancel: func() {}, usage: s.Usage, inbox: s.Inbox,
		status: s.Status, finished: s.Finished}
	if s.Status.State != StateSucceeded {
		// It was going when ptm-link stopped; keep its file until it resumes or is pruned.
		run.status = RunStatus{State: StateMissing, Interrupted: true, Error: interruptedError}
		run.finished = now
	}
	if sw := s.Worker; sw != nil {
		if w, err := r.restoreWorker(sw); err == nil {
			run.conv, run.worker = w, w
			run.calls = syntheticCallCount(w.msgs)
		} else {
			run.status.Error = strings.TrimSpace(run.status.Error + "; cannot resume: " + err.Error())
		}
	}
	return run, nil
}

func (r *OpenAICompatRunner) restoreWorker(sw *savedWorker) (*workerConversation, error) {
	if len(sw.Messages) == 0 || sw.MaxTurns <= 0 || sw.TimeoutMS <= 0 {
		return nil, errors.New("incomplete saved conversation")
	}
	tools, err := newWorktreeTools(sw.Root, r)
	if err != nil {
		return nil, err
	}
	for _, f := range sw.Changed {
		tools.changed[f] = true
	}
	tools.review = sw.Review
	cfg := callConfig{provider: sw.Provider, url: sw.URL, model: sw.Model, effort: sw.Effort, extra: sw.Extra}
	if cfg.extra == nil {
		cfg.extra = map[string]any{}
	}
	return &workerConversation{cfg: cfg, tools: tools, msgs: sw.Messages, changed: sw.Changed,
		maxTurns: sw.MaxTurns, timeout: time.Duration(sw.TimeoutMS) * time.Millisecond}, nil
}

// resumeConfig refreshes cfg from its provider preset before a leg resumes: the key is looked
// up again (a saved run never holds one), and a key goes only to its preset's own URL, so an
// edited state file cannot send it elsewhere.
func (r *OpenAICompatRunner) resumeConfig(cfg callConfig) (callConfig, error) {
	p, ok := r.Providers[cfg.provider]
	if !ok {
		return cfg, fmt.Errorf("openai runner: unknown provider %q", cfg.provider)
	}
	key, ok := r.key(p)
	if !ok {
		return cfg, fmt.Errorf("openai runner: no API key for %s (set %s)", cfg.provider, p.KeyEnv)
	}
	if p.KeyEnv != "" && cfg.url != strings.TrimRight(p.BaseURL, "/")+"/chat/completions" {
		return cfg, fmt.Errorf("openai runner: %s uses an API key, so its run cannot resume at another URL", cfg.provider)
	}
	cfg.key, cfg.headers = key, p.Headers
	return cfg, nil
}

// Close stops every run still going without ending it: each keeps its file at its last whole
// turn, as after a crash, so a runner opened later on the same StateDir reports it interrupted
// and can resume it. Use CancelActive to end runs for good.
func (r *OpenAICompatRunner) Close(ctx context.Context) {
	r.loadSaved()
	r.mu.Lock()
	var active []*openaiRun
	for _, run := range r.runs {
		active = append(active, run)
	}
	r.mu.Unlock()
	var wait []chan struct{}
	for _, run := range active {
		run.saveMu.Lock() // let a save in progress finish first
		run.mu.Lock()
		run.closing = true
		if !closed(run.done) {
			run.cancel()
			wait = append(wait, run.done)
		}
		run.mu.Unlock()
		run.saveMu.Unlock()
	}
	for _, done := range wait {
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
	}
}

// syntheticCallCount is the highest n among the call_<n> tool_call ids in msgs: the value a
// restored run's id counter must start from, so nextCallID never hands out an id its history
// already holds (PTM-516). A saved run does not keep the counter; its messages do, and so do
// files written before the counter existed.
func syntheticCallCount(msgs []chatMessage) int {
	max := 0
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			digits, ok := strings.CutPrefix(tc.ID, "call_")
			if !ok || digits == "" || digits[0] == '0' {
				continue
			}
			n, err := strconv.Atoi(digits)
			if err == nil && n > max {
				max = n
			}
		}
	}
	return max
}
