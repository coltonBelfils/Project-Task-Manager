package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	defaultCmdTimeout   = 30 * time.Second
	defaultFetchTimeout = 60 * time.Second
	// defaultHookTimeout is below the five minutes ptm waits for a commit or merge, so that
	// this limit, which says what happened, is reached first.
	defaultHookTimeout = 4 * time.Minute
)

// stopGrace is how long a git command that ran out of time gets to clean up (its index.lock,
// say) before it is killed, and how long one that ended is waited for while a process it left
// in the background keeps its output open.
var stopGrace = 5 * time.Second

// Engine runs deterministic local git operations.
type Engine struct {
	GitBin          string
	WorktreeBaseDir string
	CmdTimeout      time.Duration
	FetchTimeout    time.Duration
	// HookTimeout is the limit for commands that run the user's git hooks, which may well run
	// tests or linters: commit, merge, worktree add, and push if there is a pre-push hook.
	HookTimeout time.Duration
	Getenv      func(string) string
	// RunGH runs the GitHub CLI in dir for the pull-request merge strategy (PTM-472); nil runs
	// the gh on PATH. Tests set a fake.
	RunGH func(ctx context.Context, dir string, args ...string) ([]byte, error)
}

// New creates an Engine with default timeouts and git executable settings.
func New() *Engine {
	return &Engine{
		GitBin:       "git",
		CmdTimeout:   defaultCmdTimeout,
		FetchTimeout: defaultFetchTimeout,
		Getenv:       os.Getenv,
	}
}

func (e *Engine) gitBin() string {
	if e != nil && strings.TrimSpace(e.GitBin) != "" {
		return e.GitBin
	}
	return "git"
}

func (e *Engine) cmdTimeout() time.Duration {
	if e != nil && e.CmdTimeout > 0 {
		return e.CmdTimeout
	}
	return defaultCmdTimeout
}

func (e *Engine) fetchTimeout() time.Duration {
	if e != nil && e.FetchTimeout > 0 {
		return e.FetchTimeout
	}
	return defaultFetchTimeout
}

func (e *Engine) hookTimeout() time.Duration {
	if e != nil && e.HookTimeout > 0 {
		return e.HookTimeout
	}
	return defaultHookTimeout
}

// limitFor is how long a git command may take, given the limit its caller asked for (0: the
// usual one), and whether a hook may be what takes long.
func (e *Engine) limitFor(ctx context.Context, dir string, asked time.Duration, args []string) (limit time.Duration, hooks bool) {
	if asked <= 0 {
		asked = e.cmdTimeout()
	}
	if len(args) == 0 {
		return asked, false
	}
	switch args[0] {
	case "commit", "merge":
		return e.hookTimeout(), true
	case "worktree":
		if len(args) > 1 && args[1] == "add" {
			return e.hookTimeout(), true
		}
	case "push": // without a hook, a server that does not answer is not waited for that long
		out, _, err := e.run(ctx, dir, 0, nil, "rev-parse", "--path-format=absolute", "--git-path", "hooks/pre-push")
		if err != nil {
			break
		}
		if st, err := os.Stat(strings.TrimRight(out, "\r\n")); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return max(asked, e.hookTimeout()), true
		}
	}
	return asked, false
}

// timeoutError is the error of a git command that was stopped because time ran out.
type timeoutError struct {
	msg string
	err error
}

func (e *timeoutError) Error() string { return e.msg }
func (e *timeoutError) Unwrap() error { return e.err }

func ranOutOfTime(err error) bool {
	var te *timeoutError
	return errors.As(err, &te)
}

func (e *Engine) getenv(key string) string {
	if e != nil && e.Getenv != nil {
		return e.Getenv(key)
	}
	return os.Getenv(key)
}

var strippedGitEnv = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_INDEX_FILE":                   true,
	"GIT_COMMON_DIR":                   true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_TERMINAL_PROMPT":              true,
	"GIT_PAGER":                        true,
	"GIT_EDITOR":                       true,
	"LC_ALL":                           true,
}

// run runs git in dir. When the command is stopped because time ran out, stderr says so first.
func (e *Engine) run(ctx context.Context, dir string, timeout time.Duration, extraEnv []string, args ...string) (stdout, stderr string, err error) {
	timeout, hooks := e.limitFor(ctx, dir, timeout, args)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	overrides := make(map[string]bool, len(extraEnv))
	for _, kv := range extraEnv {
		if k, _, ok := strings.Cut(kv, "="); ok {
			overrides[k] = true
		}
	}

	env := make([]string, 0, len(os.Environ())+len(extraEnv)+4)
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strippedGitEnv[k] || overrides[k] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PAGER=cat",
		"GIT_EDITOR=false",
		"LC_ALL=C",
	)
	env = append(env, extraEnv...)

	cmd := exec.CommandContext(runCtx, e.gitBin(), args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = env

	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	// Hooks and credential helpers are in git's process group, so stopping it stops them too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace
	err = cmd.Run()
	if runCtx.Err() != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // whoever ignored SIGTERM
	}
	if errors.Is(err, exec.ErrWaitDelay) && runCtx.Err() == nil {
		err = nil // git itself succeeded
	}
	stderr = strings.TrimSpace(errBuf.String())
	if err != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		name := "git " + strings.Join(args[:min(len(args), 1)], "")
		msg := fmt.Sprintf("%s did not finish within %s and was stopped", name, timeout)
		if ctx.Err() != nil {
			msg = name + " was stopped because the time for the whole operation ran out"
		}
		if hooks {
			msg += "; a git hook that takes long may be the cause"
		}
		err = &timeoutError{msg: msg, err: err}
		stderr = strings.TrimSpace(msg + "\n" + stderr)
	}
	return outBuf.String(), stderr, err
}

// literalPaths marks repository-relative paths so git takes them as names, not patterns: a
// Next.js folder such as app/[id] is also a glob, and a name that starts with ":" is read as
// pathspec magic. GIT_LITERAL_PATHSPECS would do the same for every command, but git passes it
// on to the user's hooks, and check-ignore refuses to run with it.
func literalPaths(paths ...string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = ":(literal)" + p
	}
	return out
}

// canonicalPath normalizes p to an absolute symlink-resolved path even when leaf
// directories do not exist yet.
func canonicalPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real
		}
	}
}

// WorktreeInfo describes one checkout in `git worktree list --porcelain`.
type WorktreeInfo struct {
	Path     string `json:"path"`
	Head     string `json:"head,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Detached bool   `json:"detached,omitempty"`
	Bare     bool   `json:"bare,omitempty"`
	Locked   bool   `json:"locked,omitempty"`
	Prunable bool   `json:"prunable,omitempty"`
}

// RepoInfo summarizes the inspected repository and its worktrees.
type RepoInfo struct {
	MainRoot         string         `json:"main_root"`
	CheckoutRoot     string         `json:"checkout_root"`
	GitDir           string         `json:"git_dir"`
	GitCommonDir     string         `json:"git_common_dir"`
	IsLinkedWorktree bool           `json:"is_linked_worktree"`
	Branch           string         `json:"branch,omitempty"`
	Detached         bool           `json:"detached,omitempty"`
	Unborn           bool           `json:"unborn,omitempty"`
	HeadCommit       string         `json:"head_commit,omitempty"`
	Worktrees        []WorktreeInfo `json:"worktrees,omitempty"`
}

// InspectRepo inspects dir as a git checkout or linked worktree.
func (e *Engine) InspectRepo(ctx context.Context, dir string) (*RepoInfo, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, newError(ErrValidation, "repository directory is required", "")
	}
	canonDir := canonicalPath(dir)

	out, stderr, err := e.run(ctx, canonDir, 0, nil, "rev-parse", "--show-toplevel", "--git-dir", "--git-common-dir")
	if err != nil {
		return nil, &Error{
			Code:    ErrNotGitRepo,
			Message: fmt.Sprintf("%q is not inside a git working tree", dir),
			Stderr:  stderr,
			Err:     err,
		}
	}
	lines := strings.Split(strings.TrimRight(out, "\r\n"), "\n")
	if len(lines) < 3 {
		return nil, &Error{
			Code:    ErrNotGitRepo,
			Message: fmt.Sprintf("unexpected rev-parse output for %q", dir),
			Stderr:  stderr,
		}
	}
	resolve := func(p string) string {
		p = strings.TrimSpace(p)
		if p == "" {
			return ""
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(canonDir, p)
		}
		return canonicalPath(p)
	}

	checkoutRoot := resolve(lines[0])
	gitDir := resolve(lines[1])
	gitCommonDir := resolve(lines[2])

	worktrees, err := e.listWorktrees(ctx, checkoutRoot)
	if err != nil {
		return nil, err
	}

	mainRoot := ""
	for _, wt := range worktrees {
		if !wt.Bare {
			mainRoot = wt.Path
			break
		}
	}
	if mainRoot == "" {
		if filepath.Base(gitCommonDir) == ".git" {
			mainRoot = filepath.Dir(gitCommonDir)
		} else {
			mainRoot = checkoutRoot
		}
	}

	info := &RepoInfo{
		MainRoot:         mainRoot,
		CheckoutRoot:     checkoutRoot,
		GitDir:           gitDir,
		GitCommonDir:     gitCommonDir,
		IsLinkedWorktree: gitDir != gitCommonDir,
		Worktrees:        worktrees,
	}

	if symOut, _, err := e.run(ctx, checkoutRoot, 0, nil, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		info.Branch = strings.TrimSpace(symOut)
	} else {
		info.Detached = true
	}

	if headOut, _, err := e.run(ctx, checkoutRoot, 0, nil, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		info.HeadCommit = strings.TrimSpace(headOut)
	} else {
		info.Unborn = true
	}

	return info, nil
}

// listWorktrees lists the checkouts of the repository that dir belongs to.
func (e *Engine) listWorktrees(ctx context.Context, dir string) ([]WorktreeInfo, error) {
	out, stderr, err := e.run(ctx, dir, 0, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, &Error{Code: ErrGitCommand, Message: "failed to list git worktrees", Stderr: stderr, Err: err}
	}
	return parseWorktreeList(out), nil
}

func parseWorktreeList(out string) []WorktreeInfo {
	var list []WorktreeInfo
	var cur *WorktreeInfo
	flush := func() {
		if cur != nil {
			list = append(list, *cur)
			cur = nil
		}
	}
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if line == "" {
			flush()
			continue
		}
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			flush()
			cur = &WorktreeInfo{Path: canonicalPath(path)}
			continue
		}
		if cur == nil {
			continue
		}
		switch {
		case strings.HasPrefix(line, "HEAD "):
			cur.Head = strings.TrimSpace(strings.TrimPrefix(line, "HEAD "))
		case strings.HasPrefix(line, "branch "):
			b := strings.TrimSpace(strings.TrimPrefix(line, "branch "))
			cur.Branch = strings.TrimPrefix(b, "refs/heads/")
		case line == "detached":
			cur.Detached = true
		case line == "bare":
			cur.Bare = true
		case line == "locked" || strings.HasPrefix(line, "locked "):
			cur.Locked = true
		case line == "prunable" || strings.HasPrefix(line, "prunable "):
			cur.Prunable = true
		}
	}
	flush()
	return list
}

// FetchOptions configures Engine.Fetch.
type FetchOptions struct {
	Remote             string
	Ref                string
	NoPrune            bool
	AllowMissingRemote bool
}

// FetchResult reports the outcome of Engine.Fetch.
type FetchResult struct {
	Remote  string `json:"remote"`
	Skipped bool   `json:"skipped,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// Fetch updates remote-tracking refs from the configured remote.
func (e *Engine) Fetch(ctx context.Context, repoDir string, opts FetchOptions) (*FetchResult, error) {
	ctx, unlock, err := e.lockRepo(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	info, err := e.InspectRepo(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = "origin"
	}
	if strings.HasPrefix(remote, "-") {
		return nil, newError(ErrInvalidRef, fmt.Sprintf("invalid remote name %q", remote), "")
	}
	ref := strings.TrimSpace(opts.Ref)
	if strings.HasPrefix(ref, "-") {
		return nil, newError(ErrInvalidRef, fmt.Sprintf("invalid ref name %q", ref), "")
	}

	if _, stderr, err := e.run(ctx, info.MainRoot, 0, nil, "remote", "get-url", "--", remote); err != nil {
		if opts.AllowMissingRemote {
			return &FetchResult{
				Remote:  remote,
				Skipped: true,
				Reason:  "remote not configured",
			}, nil
		}
		return nil, &Error{
			Code:    ErrRemoteFailed,
			Message: fmt.Sprintf("remote %q is not configured", remote),
			Stderr:  stderr,
			Err:     err,
		}
	}

	args := []string{"fetch"}
	if !opts.NoPrune {
		args = append(args, "--prune")
	}
	args = append(args, "--", remote)
	if ref != "" {
		args = append(args, ref)
	}
	if _, stderr, err := e.run(ctx, info.MainRoot, e.fetchTimeout(), nil, args...); err != nil {
		return nil, &Error{
			Code:    ErrRemoteFailed,
			Message: fmt.Sprintf("git fetch %s failed", remote),
			Stderr:  stderr,
			Err:     err,
		}
	}
	return &FetchResult{Remote: remote}, nil
}
