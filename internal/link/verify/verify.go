// Package verify checks a task's work without an LLM: it runs the task's verify_cmds in its
// checkout and compares the files the checkout changed with the task's file_refs under its
// file_scope_policy. The result is compact: one line per passing command, and an output
// excerpt only for a failing one.
package verify

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ptm/internal/link/git"
)

// Defaults for Spec.
const (
	DefaultCmdTimeout = 10 * time.Minute
	DefaultTimeout    = 30 * time.Minute
	maxOutOfScope     = 50 // paths listed in a result; the count is always exact
)

// Result statuses. A command is also "skipped" after an earlier one failed.
const (
	StatusPassed    = "passed"
	StatusFailed    = "failed"
	StatusTimedOut  = "timed_out"
	StatusCancelled = "cancelled"
	StatusError     = "error"
	StatusSkipped   = "skipped"
	StatusWarned    = "warned"    // scope: files outside file_refs under policy warn
	StatusNoChecks  = "no_checks" // overall: no verify_cmds and no scope check ran
)

// Spec says what to check.
type Spec struct {
	TaskKey    string
	Dir        string   // the task's checkout
	Commands   []string // verify_cmds, run in order through the shell
	FileRefs   []string
	Policy     string // file_scope_policy: off, warn (or unset), strict
	Base       string // commit to diff against; "" finds the branch's parent (see git.ChangedSince)
	Env        map[string]string
	CmdTimeout time.Duration // each command; default DefaultCmdTimeout
	Timeout    time.Duration // the whole run; default DefaultTimeout
	KeepGoing  bool          // run the remaining commands after one fails
}

// Outcome is what running one shell command produced.
type Outcome struct {
	ExitCode   int
	TimedOut   bool
	Cancelled  bool
	DurationMs int64
	Excerpt    string // a one-line summary on success, a redacted output tail on failure
	Err        string // the command could not run
	// Confinement is how the command was confined: ConfinementSandbox, ConfinementNone, or
	// "" when the Exec does not say.
	Confinement string
}

// Confinement values for Outcome and CmdResult.
const (
	ConfinementSandbox = "sandbox" // bubblewrap or Seatbelt: no network, nothing writable outside the checkout
	ConfinementNone    = "none"    // no working sandbox on this machine: the command ran unconfined
)

// Exec runs one shell command in dir.
type Exec func(ctx context.Context, dir, command string, env map[string]string, timeout time.Duration) Outcome

// Differ lists the files a checkout changed since base.
type Differ interface {
	ChangedSince(ctx context.Context, dir, base string) (*git.ChangedFiles, error)
}

// CmdResult is the result of one verify command.
type CmdResult struct {
	Cmd        string `json:"cmd"`
	Status     string `json:"status"`
	ExitCode   int    `json:"exit_code"`
	DurationMs int64  `json:"duration_ms"`
	Summary    string `json:"summary,omitempty"` // passing command: one line
	Excerpt    string `json:"excerpt,omitempty"` // failing command: output tail
	// Confinement: sandbox, none (ran unconfined), or empty when unknown.
	Confinement string `json:"confinement,omitempty"`
}

// ScopeResult is the diff-scope check.
type ScopeResult struct {
	Policy     string   `json:"policy"`
	Status     string   `json:"status"` // passed, warned, failed, skipped, error
	Reason     string   `json:"reason,omitempty"`
	Base       string   `json:"base,omitempty"`
	Changed    int      `json:"changed"`
	OutOfScope []string `json:"out_of_scope,omitempty"` // at most maxOutOfScope
	OutCount   int      `json:"out_of_scope_count,omitempty"`
}

// Result is the whole verification.
type Result struct {
	TaskKey    string      `json:"task_key,omitempty"`
	Status     string      `json:"status"` // passed, failed, no_checks
	Passed     bool        `json:"passed"`
	DurationMs int64       `json:"duration_ms"`
	Commands   []CmdResult `json:"commands,omitempty"`
	Scope      ScopeResult `json:"scope"`
}

// Ran reports whether any check ran, so the result says something about the work.
func (r Result) Ran() bool { return r.Status != StatusNoChecks }

// Run checks spec. Exec runs the commands and Differ lists the changed files.
func Run(ctx context.Context, spec Spec, exec Exec, differ Differ) Result {
	start := time.Now()
	if spec.Timeout <= 0 {
		spec.Timeout = DefaultTimeout
	}
	if spec.CmdTimeout <= 0 {
		spec.CmdTimeout = DefaultCmdTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()

	res := Result{TaskKey: spec.TaskKey}
	// Scope first: it is fast, and a command may change the tree.
	res.Scope = checkScope(ctx, spec, differ)

	failed := false
	for _, c := range spec.Commands {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		if failed && !spec.KeepGoing {
			res.Commands = append(res.Commands, CmdResult{Cmd: c, Status: StatusSkipped, ExitCode: -1})
			continue
		}
		timeout := spec.CmdTimeout
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < timeout {
			timeout = time.Until(dl)
		}
		var o Outcome
		if ctx.Err() != nil || timeout <= 0 {
			o = Outcome{ExitCode: -1, TimedOut: ctx.Err() != context.Canceled, Cancelled: ctx.Err() == context.Canceled}
		} else {
			o = exec(ctx, spec.Dir, c, spec.Env, timeout)
		}
		cr := CmdResult{Cmd: c, ExitCode: o.ExitCode, DurationMs: o.DurationMs, Confinement: o.Confinement}
		switch {
		case o.Cancelled:
			cr.Status = StatusCancelled
		case o.TimedOut:
			cr.Status = StatusTimedOut
		case o.Err != "":
			cr.Status = StatusError
		case o.ExitCode != 0:
			cr.Status = StatusFailed
		default:
			cr.Status = StatusPassed
		}
		if cr.Status == StatusPassed {
			cr.Summary = firstLine(o.Excerpt)
		} else {
			failed = true
			cr.Excerpt = strings.TrimRight(o.Excerpt, "\n")
			if cr.Excerpt == "" {
				cr.Excerpt = o.Err
			}
		}
		res.Commands = append(res.Commands, cr)
	}

	switch {
	case failed || res.Scope.Status == StatusFailed || res.Scope.Status == StatusError:
		res.Status = StatusFailed
	case len(res.Commands) == 0 && res.Scope.Status == StatusSkipped:
		res.Status = StatusNoChecks
	default:
		res.Status, res.Passed = StatusPassed, true
	}
	res.DurationMs = time.Since(start).Milliseconds()
	return res
}

func checkScope(ctx context.Context, spec Spec, differ Differ) ScopeResult {
	sr := ScopeResult{Policy: EffectivePolicy(spec.Policy)}
	switch {
	case sr.Policy == PolicyOff:
		sr.Status, sr.Reason = StatusSkipped, "file_scope_policy is off"
		return sr
	case !hasPathRefs(spec.FileRefs):
		sr.Status, sr.Reason = StatusSkipped, "the task has no file_refs"
		return sr
	case differ == nil:
		sr.Status, sr.Reason = StatusSkipped, "no git checkout"
		return sr
	}
	ch, err := differ.ChangedSince(ctx, spec.Dir, spec.Base)
	if err != nil {
		sr.Status, sr.Reason = StatusError, firstLine(err.Error())
		return sr
	}
	sr.Base, sr.Changed = ch.Base, len(ch.Paths)
	out := OutOfScope(ch.Paths, spec.FileRefs)
	sr.OutCount = len(out)
	if len(out) > maxOutOfScope {
		out = out[:maxOutOfScope]
	}
	sr.OutOfScope = out
	switch {
	case sr.OutCount == 0:
		sr.Status = StatusPassed
	case sr.Policy == PolicyStrict:
		sr.Status = StatusFailed
	default:
		sr.Status = StatusWarned
	}
	return sr
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// Text renders r compactly for a person or an agent.
func (r Result) Text() string {
	var b strings.Builder
	head := "verify"
	if r.TaskKey != "" {
		head = r.TaskKey + " verify"
	}
	passed := 0
	for _, c := range r.Commands {
		if c.Status == StatusPassed {
			passed++
		}
	}
	switch r.Status {
	case StatusNoChecks:
		fmt.Fprintf(&b, "%s: nothing to check (no verify_cmds; scope %s)\n", head, r.Scope.Reason)
		return b.String()
	case StatusPassed:
		fmt.Fprintf(&b, "%s: PASSED", head)
	default:
		fmt.Fprintf(&b, "%s: FAILED", head)
	}
	fmt.Fprintf(&b, " (%d/%d commands passed, %s)\n", passed, len(r.Commands), dur(r.DurationMs))
	for _, c := range r.Commands {
		switch c.Status {
		case StatusPassed:
			fmt.Fprintf(&b, "ok    %s (%s)", c.Cmd, dur(c.DurationMs))
			if c.Summary != "" {
				fmt.Fprintf(&b, ": %s", c.Summary)
			}
			b.WriteByte('\n')
		case StatusSkipped:
			fmt.Fprintf(&b, "skip  %s\n", c.Cmd)
		default:
			fmt.Fprintf(&b, "FAIL  %s: %s", c.Cmd, c.Status)
			if c.Status == StatusFailed {
				fmt.Fprintf(&b, " (exit %d)", c.ExitCode)
			}
			fmt.Fprintf(&b, " after %s\n", dur(c.DurationMs))
			for _, l := range strings.Split(c.Excerpt, "\n") {
				if l != "" {
					b.WriteString("    " + l + "\n")
				}
			}
		}
	}
	sandboxFailed, unconfined := false, false
	for _, c := range r.Commands {
		switch {
		case c.Confinement == ConfinementNone:
			unconfined = true
		case c.Confinement == ConfinementSandbox && c.Status != StatusPassed && c.Status != StatusSkipped:
			sandboxFailed = true
		}
	}
	if sandboxFailed {
		b.WriteString("note: verify commands run sandboxed: no network (GOPROXY=off, so missing modules fail), only the checkout, HOME and the temporary directory writable\n")
	}
	if unconfined {
		b.WriteString("warning: no working sandbox on this computer: verify commands ran unconfined (network and files outside the checkout reachable)\n")
	}
	s := r.Scope
	switch s.Status {
	case StatusSkipped:
		fmt.Fprintf(&b, "scope: skipped (%s)\n", s.Reason)
	case StatusError:
		fmt.Fprintf(&b, "scope: ERROR %s\n", s.Reason)
	case StatusPassed:
		fmt.Fprintf(&b, "scope (%s): all %d changed files are in file_refs\n", s.Policy, s.Changed)
	default:
		label := "warning"
		if s.Status == StatusFailed {
			label = "FAIL"
		}
		fmt.Fprintf(&b, "scope (%s) %s: %d of %d changed files are outside file_refs:\n", s.Policy, label, s.OutCount, s.Changed)
		for _, p := range s.OutOfScope {
			b.WriteString("    " + p + "\n")
		}
		if s.OutCount > len(s.OutOfScope) {
			fmt.Fprintf(&b, "    … and %d more\n", s.OutCount-len(s.OutOfScope))
		}
	}
	return b.String()
}

func dur(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000)
}
