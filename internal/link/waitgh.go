package link

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"ptm/internal/model"
)

// waitGHTimeout bounds one gh call for wait.gh.
const waitGHTimeout = 15 * time.Second

// WaitGH answers wait.gh: it checks one gh_pr/gh_run wait with this machine's `gh`, for a
// hosted server that has none (PTM-455). The gh command is rebuilt here from the validated
// kind and target, never taken from the server, and is read-only (pr view / run view --json).
func (d *Daemon) WaitGH(ctx context.Context, p model.WaitGHPayload) (model.WaitGHResult, error) {
	args, err := model.GHWaitArgs(p.Kind, p.Target)
	if err != nil {
		return model.WaitGHResult{}, newCmdError(model.ErrCodeValidation, err.Error(), "")
	}
	runCtx, cancel := context.WithTimeout(ctx, waitGHTimeout)
	defer cancel()
	run := d.RunGH
	if run == nil {
		if _, err := exec.LookPath("gh"); err != nil {
			return model.WaitGHResult{}, newCmdError(model.ErrCodeGHUnavailable, "gh is not installed on "+d.Machine,
				"Install the GitHub CLI (gh) and run `gh auth login` on a machine with ptm-link to have gh_pr/gh_run waits checked.")
		}
		run = func(ctx context.Context, args ...string) ([]byte, error) {
			var stderr bytes.Buffer
			cmd := exec.CommandContext(ctx, "gh", args...)
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				if msg := strings.TrimSpace(stderr.String()); msg != "" {
					return nil, fmt.Errorf("gh %s: %w: %s", strings.Join(args[:2], " "), err, firstLine(msg))
				}
				return nil, fmt.Errorf("gh %s: %w", strings.Join(args[:2], " "), err)
			}
			return out, nil
		}
	}
	out, err := run(runCtx, args...)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return model.WaitGHResult{}, newCmdError(model.ErrCodeGHUnavailable, "gh is not installed on "+d.Machine, "")
		}
		return model.WaitGHResult{}, err
	}
	return model.WaitGHResult{Output: string(out)}, nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	if len(line) > 300 {
		line = line[:300]
	}
	return line
}
