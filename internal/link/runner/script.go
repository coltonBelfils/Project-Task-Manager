package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"ptm/internal/redact"
)

const (
	// DefaultTailBytes bounds the raw combined output a script run keeps in memory.
	DefaultTailBytes = 32 << 10
	// DefaultExcerptBytes bounds the sanitized failure excerpt sent off the machine.
	DefaultExcerptBytes = 4 << 10
	// KillGrace is how long a process group gets after SIGTERM before SIGKILL.
	KillGrace = 3 * time.Second
	// DefaultScriptTimeout applies to dispatched script runs that name no timeout.
	DefaultScriptTimeout = 30 * time.Minute
	// finishedRetention is how long ScriptRunner remembers a finished run for Inspect.
	finishedRetention = time.Hour
)

// ScriptSpec is one zero-token process run.
type ScriptSpec struct {
	Dir string
	// Argv is executed directly, never through a shell.
	Argv []string
	// Shell, when set, is run as `sh -c Shell` instead of Argv. Use it only for commands
	// that are shell strings by definition, such as a task's verify_cmds.
	Shell string
	// Env is added on top of the current environment.
	Env map[string]string
	// ScrubEnv drops inherited variables whose names look like credentials (*KEY, *TOKEN,
	// *SECRET, *PASSWORD) before Env is added, for commands chosen by a model.
	ScrubEnv bool
	// CleanEnv starts from an allowlisted environment instead of the current one (see
	// CleanEnv in env.go): HOME is a fresh temporary directory removed after the run, and
	// build caches stay pointed at the real ones. Env is still added on top. Use it for
	// code a model wrote, such as a task's verify_cmds.
	CleanEnv bool
	// Sandbox, when set, runs the command confined by it (see Sandbox): no network and
	// nothing writable but Dir, HOME and /tmp. It implies CleanEnv.
	Sandbox *Sandbox
	// Timeout of 0 means no limit beyond ctx.
	Timeout      time.Duration
	TailBytes    int // default DefaultTailBytes
	ExcerptBytes int // default DefaultExcerptBytes
}

// ScriptResult is the outcome of RunScript.
type ScriptResult struct {
	ExitCode   int // -1 when the process did not start or was killed by a signal
	TimedOut   bool
	Cancelled  bool // ctx was cancelled before the process exited
	DurationMS int64
	Output     string // redacted tail of combined stdout+stderr, at most TailBytes
	Excerpt    string // failure: redacted tail, at most ExcerptBytes; success: one-line summary
	Err        string // sanitized start/exec error; "" when the process ran
}

// OK reports a clean, zero exit.
func (r ScriptResult) OK() bool {
	return r.ExitCode == 0 && !r.TimedOut && !r.Cancelled && r.Err == ""
}

// RunScript runs one process in its own process group and waits for it. On timeout or ctx
// cancellation the whole group gets SIGTERM, then SIGKILL after KillGrace, so child trees
// (go test, make, sh pipelines) never outlive the run. Stray background children left in
// the group after a normal exit are killed as well. It spends no LLM tokens.
func RunScript(ctx context.Context, s ScriptSpec) ScriptResult {
	start := time.Now()
	res := ScriptResult{ExitCode: -1}
	finish := func() ScriptResult {
		res.DurationMS = time.Since(start).Milliseconds()
		return res
	}
	if s.TailBytes <= 0 {
		s.TailBytes = DefaultTailBytes
	}
	if s.ExcerptBytes <= 0 {
		s.ExcerptBytes = DefaultExcerptBytes
	}

	var argv []string
	switch {
	case s.Shell != "":
		argv = []string{"sh", "-c", s.Shell}
	case len(s.Argv) > 0 && s.Argv[0] != "":
		argv = s.Argv
	default:
		res.Err = "no command to run"
		res.Excerpt = res.Err
		return finish()
	}
	env := os.Environ()
	home := ""
	if s.CleanEnv || s.Sandbox != nil {
		var err error
		// macOS caps a unix socket path at 104 bytes; under /var/folders a socket a test
		// makes in TMPDIR (inside this HOME) would not fit.
		base := ""
		if s.Sandbox != nil && s.Sandbox.Seatbelt != "" {
			base = "/private/tmp"
		}
		if home, err = os.MkdirTemp(base, "ptm-verify-home-"); err != nil {
			res.Err = TailExcerpt("temporary HOME: "+err.Error(), 240)
			res.Excerpt = res.Err
			return finish()
		}
		defer os.RemoveAll(home)
		env = CleanEnv(env, home)
	} else if s.ScrubEnv {
		env = scrubEnv(env)
	}
	for k, v := range s.Env {
		env = append(env, k+"="+v)
	}
	if s.Sandbox != nil {
		dir := s.Dir
		if dir == "" {
			dir, _ = os.Getwd()
		}
		var err error
		if argv, env, err = s.Sandbox.wrap(argv, dir, home, env); err != nil {
			res.Err = TailExcerpt("sandbox: "+err.Error(), 240)
			res.Excerpt = res.Err
			return finish()
		}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = s.Dir
	cmd.Env = env
	cmd.Stdin = nil
	out := &tailBuffer{max: s.TailBytes}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A grandchild that escapes the group could hold the output pipe open forever.
	cmd.WaitDelay = KillGrace + 2*time.Second

	if err := ctx.Err(); err != nil {
		res.Cancelled = true
		res.Err = "cancelled before start"
		res.Excerpt = res.Err
		return finish()
	}
	if err := cmd.Start(); err != nil {
		res.Err = TailExcerpt(err.Error(), 240)
		res.Excerpt = res.Err
		return finish()
	}
	pgid := cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var timeout <-chan time.Time
	if s.Timeout > 0 {
		t := time.NewTimer(s.Timeout)
		defer t.Stop()
		timeout = t.C
	}
	var waitErr error
	select {
	case waitErr = <-done:
		killGroup(pgid, syscall.SIGKILL) // stray background children
	case <-timeout:
		res.TimedOut = true
		waitErr = stopGroup(pgid, done)
	case <-ctx.Done():
		res.Cancelled = true
		waitErr = stopGroup(pgid, done)
	}

	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) && !errors.Is(waitErr, exec.ErrWaitDelay) {
		res.Err = TailExcerpt(waitErr.Error(), 240)
	}
	res.Output = redact.Text(out.String())
	switch {
	case res.OK():
		res.Excerpt = summaryLine(res, out.String())
	default:
		tail := TailExcerpt(out.String(), s.ExcerptBytes)
		if note := failureNote(res, s.Timeout); note != "" {
			tail = strings.TrimLeft(tail+"\n"+note, "\n")
		}
		res.Excerpt = tail
	}
	return finish()
}

var secretEnvName = regexp.MustCompile(`(?i)(KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIALS?)$`)

// scrubEnv removes KEY=value entries whose names look like credentials.
func scrubEnv(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if secretEnvName.MatchString(name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func failureNote(r ScriptResult, timeout time.Duration) string {
	switch {
	case r.TimedOut:
		return fmt.Sprintf("[ptm: timed out after %s; process group killed]", timeout)
	case r.Cancelled:
		return "[ptm: cancelled; process group killed]"
	case r.Err != "":
		return "[ptm: " + r.Err + "]"
	}
	return ""
}

// summaryLine is the one line kept for a passing run: its last non-empty output line.
func summaryLine(r ScriptResult, out string) string {
	lines := strings.Split(strings.TrimSpace(redact.Text(out)), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if r := []rune(last); len(r) > 200 {
		last = string(r[:200]) + "…"
	}
	if last == "" {
		return fmt.Sprintf("ok (%d ms)", r.DurationMS)
	}
	return "ok: " + last
}

func killGroup(pgid int, sig syscall.Signal) {
	if pgid > 0 {
		_ = syscall.Kill(-pgid, sig)
	}
}

// stopGroup sends SIGTERM to the group, SIGKILL after KillGrace, and returns Wait's error.
func stopGroup(pgid int, done <-chan error) error {
	killGroup(pgid, syscall.SIGTERM)
	t := time.NewTimer(KillGrace)
	defer t.Stop()
	select {
	case err := <-done:
		killGroup(pgid, syscall.SIGKILL)
		return err
	case <-t.C:
		killGroup(pgid, syscall.SIGKILL)
		return <-done
	}
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu      sync.Mutex
	max     int
	buf     []byte
	dropped bool
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		b.dropped = true
		return n, nil
	}
	if over := len(b.buf) + len(p) - b.max; over > 0 {
		b.buf = append(b.buf[:0], b.buf[over:]...)
		b.dropped = true
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := string(b.buf)
	if b.dropped {
		// Drop the partial first line (and any split rune) left by trimming.
		if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
			s = s[i+1:]
		}
	}
	return s
}

// ScriptRunner is the zero-token Runner: it runs LaunchSpec.Command as a process on this
// machine, asynchronously, and keeps its result in memory for Inspect.
type ScriptRunner struct {
	mu   sync.Mutex
	runs map[string]*scriptRun
	now  func() time.Time
}

type scriptRun struct {
	cancel   context.CancelFunc
	done     chan struct{}
	result   ScriptResult
	finished time.Time
	reported bool // Inspect has returned the result
}

// NewScriptRunner returns a ready ScriptRunner.
func NewScriptRunner() *ScriptRunner {
	return &ScriptRunner{runs: map[string]*scriptRun{}, now: time.Now}
}

var _ Runner = (*ScriptRunner)(nil)

// Capabilities implements Runner.
func (r *ScriptRunner) Capabilities(context.Context) Capabilities {
	return Capabilities{
		Adapter:        AdapterScript,
		Available:      true,
		SupportsLaunch: true,
		SupportsCancel: true,
		CancelMode:     CancelHardKill,
	}
}

// Launch starts spec.Command in spec.Dir() and returns at once. spec.Options["shell"] ==
// "true" with a single-element Command runs it through `sh -c`; otherwise Command is
// executed directly. The run outlives ctx; stop it with Cancel.
func (r *ScriptRunner) Launch(_ context.Context, spec LaunchSpec) (Handle, error) {
	ss := ScriptSpec{Dir: spec.Dir(), Env: spec.Env, Timeout: DefaultScriptTimeout}
	if spec.TimeoutSec > 0 {
		ss.Timeout = time.Duration(spec.TimeoutSec) * time.Second
	}
	switch {
	case len(spec.Command) == 0 || spec.Command[0] == "":
		return Handle{}, errors.New("script runner: launch spec has no command")
	case spec.Options["shell"] == "true":
		if len(spec.Command) != 1 {
			return Handle{}, errors.New("script runner: shell mode takes exactly one command string")
		}
		ss.Shell = spec.Command[0]
	default:
		ss.Argv = spec.Command
	}
	if ss.Dir == "" {
		return Handle{}, errors.New("script runner: launch spec has no repo or worktree path")
	}
	if fi, err := os.Stat(ss.Dir); err != nil || !fi.IsDir() {
		return Handle{}, fmt.Errorf("script runner: directory %s is not available", ss.Dir)
	}

	id := newRunID(spec.RunID)
	ctx, cancel := context.WithCancel(context.Background())
	run := &scriptRun{cancel: cancel, done: make(chan struct{})}
	r.mu.Lock()
	r.pruneLocked()
	r.runs[id] = run
	r.mu.Unlock()

	go func() {
		res := RunScript(ctx, ss)
		cancel()
		r.mu.Lock()
		run.result, run.finished = res, r.now()
		r.mu.Unlock()
		close(run.done)
	}()
	return Handle{Adapter: AdapterScript, ExternalID: id, WorktreePath: spec.WorktreePath, Branch: spec.TaskBranch, CancelMode: CancelHardKill}, nil
}

// Inspect implements Runner. A handle this process does not know (for example after a
// ptm-link restart) reports StateMissing.
func (r *ScriptRunner) Inspect(_ context.Context, h Handle) (RunStatus, error) {
	r.mu.Lock()
	run, ok := r.runs[h.ExternalID]
	r.mu.Unlock()
	if !ok || h.Adapter != AdapterScript {
		return RunStatus{State: StateMissing}, nil
	}
	select {
	case <-run.done:
	default:
		return RunStatus{State: StateRunning, ActiveRunID: h.ExternalID}, nil
	}
	r.mu.Lock()
	res := run.result
	run.reported = true
	r.mu.Unlock()
	return statusOf(res), nil
}

// Wait blocks until the run finishes or ctx ends, then returns its status.
func (r *ScriptRunner) Wait(ctx context.Context, h Handle) (RunStatus, error) {
	r.mu.Lock()
	run, ok := r.runs[h.ExternalID]
	r.mu.Unlock()
	if !ok {
		return RunStatus{State: StateMissing}, ErrUnknownHandle
	}
	select {
	case <-run.done:
		return r.Inspect(ctx, h)
	case <-ctx.Done():
		return RunStatus{State: StateRunning, ActiveRunID: h.ExternalID}, ctx.Err()
	}
}

// Deliver implements Runner; a script cannot take follow-up instructions.
func (r *ScriptRunner) Deliver(context.Context, Handle, string) error { return ErrUnsupported }

// Cancel kills the run's process group and waits (up to ctx) for it to stop. Cancelling a
// finished run is a no-op.
func (r *ScriptRunner) Cancel(ctx context.Context, h Handle, _ string) error {
	r.mu.Lock()
	run, ok := r.runs[h.ExternalID]
	r.mu.Unlock()
	if !ok {
		return ErrUnknownHandle
	}
	run.cancel()
	select {
	case <-run.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *ScriptRunner) pruneLocked() {
	cutoff := r.now().Add(-finishedRetention)
	for id, run := range r.runs {
		if !run.finished.IsZero() && run.finished.Before(cutoff) {
			delete(r.runs, id)
		}
	}
}

func statusOf(res ScriptResult) RunStatus {
	st := RunStatus{DurationMS: res.DurationMS, Excerpt: res.Excerpt, Error: res.Err}
	if res.ExitCode >= 0 {
		code := res.ExitCode
		st.ExitCode = &code
	}
	switch {
	case res.Cancelled:
		st.State = StateCancelled
	case res.TimedOut:
		st.State = StateTimedOut
	case res.OK():
		st.State = StateSucceeded
	default:
		st.State = StateFailed
	}
	return st
}

func newRunID(runID int64) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	if runID > 0 {
		return fmt.Sprintf("script-%d-%s", runID, hex.EncodeToString(b[:]))
	}
	return "script-" + hex.EncodeToString(b[:])
}
