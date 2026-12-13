package git

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
)

// The pull-request merge strategy (PTM-472): for a repository whose parent branch is
// protected, git_merge pushes the verified task branch and opens a pull request against the
// parent branch instead of pushing to it.

// PullRequest is the pull request a pr-strategy merge opened or found.
type PullRequest struct {
	Number   int
	URL      string
	Repo     string // owner/repo, from the URL
	Existing bool
}

func normalizeStrategy(v string) (prMode bool, err error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", StrategyDirect:
		return false, nil
	case StrategyPR:
		return true, nil
	}
	return false, newError(ErrValidation, fmt.Sprintf("unknown merge strategy %q", v), "use direct or pr")
}

// pushAndOpenPR non-force pushes the task branch to the remote and returns its open pull
// request against the parent branch, creating one when there is none.
func (e *Engine) pushAndOpenPR(ctx context.Context, mc *mergeContext, title, body string) (PullRequest, error) {
	refspec := "refs/heads/" + mc.branch + ":refs/heads/" + mc.branch
	if _, stderr, err := e.run(ctx, mc.worktreePath, e.fetchTimeout(), nil, "push", "--set-upstream", "--", mc.remote, refspec); err != nil {
		if isPushNonFastForward(stderr) {
			return PullRequest{}, &Error{
				Code:    ErrPushRejected,
				Message: fmt.Sprintf("non-force push of %s to %s rejected: the remote branch has commits this one lacks", mc.branch, mc.remote),
				Hint:    fmt.Sprintf("merge %s/%s into the task branch (or have whoever pushed it reconcile), commit, and call git_merge again", mc.remote, mc.branch),
				Stderr:  stderr,
				Err:     err,
			}
		}
		return PullRequest{}, &Error{Code: ErrRemoteFailed, Message: fmt.Sprintf("git push of %s to %s failed", mc.branch, mc.remote), Stderr: stderr, Err: err}
	}

	// A parent task's integration branch may exist only here so far (PTM-534): the pull
	// request needs it on the remote as its base.
	if !e.refExists(ctx, mc.info.MainRoot, "refs/remotes/"+mc.remote+"/"+mc.parentBranch) &&
		e.refExists(ctx, mc.info.MainRoot, "refs/heads/"+mc.parentBranch) {
		if err := e.pushSyncedBranch(ctx, mc.info.MainRoot, mc.parentBranch, mc.remote, true); err != nil {
			return PullRequest{}, err
		}
	}

	out, err := e.gh(ctx, mc.worktreePath, "pr", "list", "--head", mc.branch, "--base", mc.parentBranch,
		"--state", "open", "--json", "number,url", "--limit", "1")
	if err != nil {
		return PullRequest{}, err
	}
	var open []struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	}
	if err := json.Unmarshal(out, &open); err != nil {
		return PullRequest{}, newError(ErrPRFailed, fmt.Sprintf("cannot read gh pr list output: %v", err), "")
	}
	if len(open) > 0 {
		pr, err := parsePRURL(open[0].URL)
		if err != nil {
			return PullRequest{}, err
		}
		pr.Existing = true
		return pr, nil
	}

	title = strings.TrimSpace(title)
	if title == "" {
		if mc.taskKey != "" {
			title = mc.taskKey + ": " + mc.branch
		} else {
			title = mc.branch
		}
	}
	out, err = e.gh(ctx, mc.worktreePath, "pr", "create", "--base", mc.parentBranch, "--head", mc.branch,
		"--title", title, "--body", body)
	if err != nil {
		return PullRequest{}, err
	}
	// gh pr create prints the new PR's URL as its last line.
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return parsePRURL(strings.TrimSpace(lines[len(lines)-1]))
}

// parsePRURL reads https://host/owner/repo/pull/N.
func parsePRURL(raw string) (PullRequest, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err == nil && u.Host != "" {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) == 4 && parts[2] == "pull" {
			if n, convErr := strconv.Atoi(parts[3]); convErr == nil && n > 0 {
				return PullRequest{Number: n, URL: u.String(), Repo: parts[0] + "/" + parts[1]}, nil
			}
		}
	}
	return PullRequest{}, newError(ErrPRFailed, fmt.Sprintf("gh did not return a pull request URL (got %q)", raw), "")
}

func (e *Engine) gh(ctx context.Context, dir string, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, e.fetchTimeout())
	defer cancel()
	run := e.RunGH
	if run == nil {
		run = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
			var stderr bytes.Buffer
			cmd := exec.CommandContext(ctx, "gh", args...)
			cmd.Dir = dir
			cmd.Stderr = &stderr
			cmd.Env = append(cmd.Environ(), "GH_PROMPT_DISABLED=1", "NO_COLOR=1")
			out, err := cmd.Output()
			if err != nil && stderr.Len() > 0 {
				return out, &Error{Code: ErrPRFailed, Message: "gh " + strings.Join(args[:2], " ") + " failed", Stderr: strings.TrimSpace(stderr.String()), Err: err}
			}
			return out, err
		}
	}
	out, err := run(runCtx, dir, args...)
	if err == nil {
		return out, nil
	}
	if errors.Is(err, exec.ErrNotFound) {
		return nil, newError(ErrGHUnavailable, "gh is not installed on this machine",
			"install the GitHub CLI and run `gh auth login`, or set the project's merge_strategy back to direct")
	}
	var ge *Error
	if errors.As(err, &ge) {
		return nil, err
	}
	return nil, &Error{Code: ErrPRFailed, Message: "gh " + strings.Join(args[:2], " ") + " failed", Err: err}
}
