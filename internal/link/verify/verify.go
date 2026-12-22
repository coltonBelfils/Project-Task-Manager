// Package verify checks a task's work without an LLM: it runs the task's verify_cmds in its
// checkout and compares the files the checkout changed with the task's file_refs under its
// file_scope_policy. The result is compact: one line per passing command, and an output
// excerpt only for a failing one.
package verify

import (
	"context"
	"strings"
	"time"

	"ptm/internal/model"
)

// A run's result crosses the wire to the server, so model defines it.
type (
	Result      = model.VerifyResult
	CmdResult   = model.VerifyCmdResult
	ScopeResult = model.VerifyScopeResult
)

// Result statuses. A command is also "skipped" after an earlier one failed.
const (
	StatusPassed    = model.VerifyStatusPassed
	StatusFailed    = model.VerifyStatusFailed
	StatusTimedOut  = model.VerifyStatusTimedOut
	StatusCancelled = model.VerifyStatusCancelled
	StatusError     = model.VerifyStatusError
	StatusSkipped   = model.VerifyStatusSkipped
	StatusWarned    = model.VerifyStatusWarned
	StatusNoChecks  = model.VerifyStatusNoChecks
)

// Defaults for Spec.
const (
	DefaultCmdTimeout = 10 * time.Minute
	DefaultTimeout    = 30 * time.Minute
	maxOutOfScope     = 50 // paths listed in a result; the count is always exact
)

// Spec says what to check.
type Spec struct {
	TaskKey    string
	Dir        string   // the task's checkout
	Commands   []string // verify_cmds, run in order through the shell
	FileRefs   []string
	Policy     string // file_scope_policy: off, warn (or unset), strict
	Base       string // commit to diff against; "" finds the branch's parent (see Differ)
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
	ConfinementSandbox = model.ConfinementSandbox
	ConfinementNone    = model.ConfinementNone
)

// Exec runs one shell command in dir.
type Exec func(ctx context.Context, dir, command string, env map[string]string, timeout time.Duration) Outcome

// Differ lists the files a checkout changed since base, or since the commit its branch started
// from if base is "", and names that commit.
type Differ interface {
	ChangedPaths(ctx context.Context, dir, base string) (since string, paths []string, err error)
}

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
	since, paths, err := differ.ChangedPaths(ctx, spec.Dir, spec.Base)
	if err != nil {
		sr.Status, sr.Reason = StatusError, firstLine(err.Error())
		return sr
	}
	sr.Base, sr.Changed = since, len(paths)
	out := OutOfScope(paths, spec.FileRefs)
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
