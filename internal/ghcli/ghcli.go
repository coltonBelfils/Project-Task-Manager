// Package ghcli runs the GitHub CLI for ptm and ptm-link.
package ghcli

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
)

// Error is a gh command that failed. It unwraps to the error of os/exec, which is
// exec.ErrNotFound if gh is not installed.
type Error struct {
	Command string // such as "gh pr view"
	Stderr  string // trimmed
	Err     error
}

func (e *Error) Error() string {
	msg := e.Command + ": " + e.Err.Error()
	if e.Stderr != "" {
		msg += ": " + e.Stderr
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

// Run runs gh with args in dir ("" is the current directory) and returns its output. gh never
// asks a question: nobody is there to answer it, and it would hang until ctx ends.
func Run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Dir = dir
	cmd.Stderr = &stderr
	cmd.Env = append(cmd.Environ(), "GH_PROMPT_DISABLED=1", "NO_COLOR=1")
	out, err := cmd.Output()
	if err != nil {
		return out, &Error{Command: "gh " + strings.Join(args[:min(len(args), 2)], " "), Stderr: strings.TrimSpace(stderr.String()), Err: err}
	}
	return out, nil
}
