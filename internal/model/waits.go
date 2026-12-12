package model

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	ghWaitIDRe   = regexp.MustCompile(`^[0-9]+$`)
	ghWaitRepoRe = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*/[A-Za-z0-9_.-]+$`)
)

// ParseGHTarget splits and strictly validates a GitHub PR/run wait target
// ("<num>", "#<num>", or "<owner>/<repo>#<num>") so neither argument can inject flags into `gh`.
func ParseGHTarget(target string) (repo, id string, ok bool) {
	t := strings.TrimSpace(target)
	if t == "" {
		return "", "", false
	}
	if idx := strings.IndexByte(t, '#'); idx >= 0 {
		repo = t[:idx]
		id = t[idx+1:]
	} else {
		id = t
	}
	if !ghWaitIDRe.MatchString(id) {
		return "", "", false
	}
	if repo != "" {
		if !ghWaitRepoRe.MatchString(repo) {
			return "", "", false
		}
		owner, name, _ := strings.Cut(repo, "/")
		if owner == "." || owner == ".." || name == "." || name == ".." {
			return "", "", false
		}
	}
	return repo, id, true
}

// GHWaitArgs returns the read-only `gh` arguments that check a gh_pr or gh_run wait. The
// server (with gh) and ptm-link (answering wait.gh for a hosted server) both build them here,
// so ptm-link never runs a gh command the server chose.
func GHWaitArgs(kind WaitKind, target string) ([]string, error) {
	repo, id, ok := ParseGHTarget(target)
	if !ok {
		return nil, fmt.Errorf("invalid %s target %q", kind, target)
	}
	var args []string
	var fields string
	switch kind {
	case WaitGHPR:
		args, fields = []string{"pr", "view", id}, "state,mergedAt"
	case WaitGHRun:
		args, fields = []string{"run", "view", id}, "status,conclusion"
	default:
		return nil, fmt.Errorf("wait kind %q is not checked with gh", kind)
	}
	if repo != "" {
		args = append(args, "--repo", repo)
	}
	return append(args, "--json", fields), nil
}

// LinkCmdWaitGH asks ptm-link to check a gh_pr/gh_run wait with its own `gh`, for a hosted
// server that has none. ptm-link answers WaitGHResult.
const LinkCmdWaitGH = "wait.gh"

// ErrCodeGHUnavailable is how ptm-link says it cannot run `gh` (not installed), so the server
// asks another machine.
const ErrCodeGHUnavailable = "GH_UNAVAILABLE"

// WaitGHPayload configures wait.gh on ptm-link.
type WaitGHPayload struct {
	Kind   WaitKind `json:"kind"`
	Target string   `json:"target"`
}

// WaitGHResult is gh's JSON output for the wait's GHWaitArgs.
type WaitGHResult struct {
	Output string `json:"output"`
}
