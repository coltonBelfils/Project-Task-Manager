package verify

import (
	"context"
	"errors"
	"strings"
	"time"

	"ptm/internal/link/runner"
)

// ShellExec runs a verify command with sh -c through runner.RunScript: in its own process
// group, killed with its children on timeout, with a redacted output excerpt. It runs code
// the model just wrote, so it gets an allowlisted environment (runner.CleanEnv): none of
// ptm-link's tokens or provider API keys reach it.
func ShellExec(ctx context.Context, dir, command string, env map[string]string, timeout time.Duration) Outcome {
	r := runner.RunScript(ctx, runner.ScriptSpec{Dir: dir, Shell: command, Env: env, CleanEnv: true, Timeout: timeout})
	o := Outcome{ExitCode: r.ExitCode, TimedOut: r.TimedOut, Cancelled: r.Cancelled, DurationMs: r.DurationMS, Excerpt: r.Excerpt, Err: r.Err}
	if o.Cancelled && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// The run's own deadline, not a cancellation by the caller.
		o.Cancelled, o.TimedOut = false, true
	}
	if r.OK() {
		if strings.HasPrefix(o.Excerpt, "ok: ") {
			o.Excerpt = strings.TrimPrefix(o.Excerpt, "ok: ")
		} else {
			o.Excerpt = "" // the command printed nothing
		}
	}
	return o
}
