package model

import (
	"fmt"
	"strings"
)

// Result statuses. A command is also "skipped" after an earlier one failed.
const (
	VerifyStatusPassed    = "passed"
	VerifyStatusFailed    = "failed"
	VerifyStatusTimedOut  = "timed_out"
	VerifyStatusCancelled = "cancelled"
	VerifyStatusError     = "error"
	VerifyStatusSkipped   = "skipped"
	VerifyStatusWarned    = "warned"    // scope: files outside file_refs under policy warn
	VerifyStatusNoChecks  = "no_checks" // overall: no verify_cmds and no scope check ran
)

// VerifyCmdResult is the result of one verify command.
type VerifyCmdResult struct {
	Cmd        string `json:"cmd"`
	Status     string `json:"status"`
	ExitCode   int    `json:"exit_code"`
	DurationMs int64  `json:"duration_ms"`
	Summary    string `json:"summary,omitempty"` // passing command: one line
	Excerpt    string `json:"excerpt,omitempty"` // failing command: output tail
	// Confinement: sandbox, none (ran unconfined), or empty when unknown.
	Confinement string `json:"confinement,omitempty"`
}

// VerifyScopeResult is the diff-scope check.
type VerifyScopeResult struct {
	Policy     string   `json:"policy"`
	Status     string   `json:"status"` // passed, warned, failed, skipped, error
	Reason     string   `json:"reason,omitempty"`
	Base       string   `json:"base,omitempty"`
	Changed    int      `json:"changed"`
	OutOfScope []string `json:"out_of_scope,omitempty"` // at most maxOutOfScope
	OutCount   int      `json:"out_of_scope_count,omitempty"`
}

// VerifyResult is the whole verification.
type VerifyResult struct {
	TaskKey    string            `json:"task_key,omitempty"`
	Status     string            `json:"status"` // passed, failed, no_checks
	Passed     bool              `json:"passed"`
	DurationMs int64             `json:"duration_ms"`
	Commands   []VerifyCmdResult `json:"commands,omitempty"`
	Scope      VerifyScopeResult `json:"scope"`
}

// Ran reports whether any check ran, so the result says something about the work.
func (r VerifyResult) Ran() bool { return r.Status != VerifyStatusNoChecks }

// Text renders r compactly for a person or an agent.
func (r VerifyResult) Text() string {
	var b strings.Builder
	head := "verify"
	if r.TaskKey != "" {
		head = r.TaskKey + " verify"
	}
	passed := 0
	for _, c := range r.Commands {
		if c.Status == VerifyStatusPassed {
			passed++
		}
	}
	switch r.Status {
	case VerifyStatusNoChecks:
		fmt.Fprintf(&b, "%s: nothing to check (no verify_cmds; scope %s)\n", head, r.Scope.Reason)
		return b.String()
	case VerifyStatusPassed:
		fmt.Fprintf(&b, "%s: PASSED", head)
	default:
		fmt.Fprintf(&b, "%s: FAILED", head)
	}
	fmt.Fprintf(&b, " (%d/%d commands passed, %s)\n", passed, len(r.Commands), dur(r.DurationMs))
	for _, c := range r.Commands {
		switch c.Status {
		case VerifyStatusPassed:
			fmt.Fprintf(&b, "ok    %s (%s)", c.Cmd, dur(c.DurationMs))
			if c.Summary != "" {
				fmt.Fprintf(&b, ": %s", c.Summary)
			}
			b.WriteByte('\n')
		case VerifyStatusSkipped:
			fmt.Fprintf(&b, "skip  %s\n", c.Cmd)
		default:
			fmt.Fprintf(&b, "FAIL  %s: %s", c.Cmd, c.Status)
			if c.Status == VerifyStatusFailed {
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
		case c.Confinement == ConfinementSandbox && c.Status != VerifyStatusPassed && c.Status != VerifyStatusSkipped:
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
	case VerifyStatusSkipped:
		fmt.Fprintf(&b, "scope: skipped (%s)\n", s.Reason)
	case VerifyStatusError:
		fmt.Fprintf(&b, "scope: ERROR %s\n", s.Reason)
	case VerifyStatusPassed:
		fmt.Fprintf(&b, "scope (%s): all %d changed files are in file_refs\n", s.Policy, s.Changed)
	default:
		label := "warning"
		if s.Status == VerifyStatusFailed {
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

// Confinement values for VerifyCmdResult.
const (
	ConfinementSandbox = "sandbox" // bubblewrap or Seatbelt: no network, nothing writable outside the checkout
	ConfinementNone    = "none"    // no working sandbox on this machine: the command ran unconfined
)
