package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

// Author represents a validated git commit author/committer identity.
type Author struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// CommitOptions configures Engine.Commit.
type CommitOptions struct {
	WorktreeDir     string
	Files           []string
	AgentFiles      []string
	Message         string
	TaskKey         string
	TaskTitle       string
	Author          Author
	SkipSecretCheck bool
}

// CommitResult reports the created checkpoint commit and any remaining dirty files.
type CommitResult struct {
	WorktreePath string   `json:"worktree_path"`
	Branch       string   `json:"branch,omitempty"`
	CommitSHA    string   `json:"commit_sha"`
	ShortSHA     string   `json:"short_sha"`
	Message      string   `json:"message"`
	Author       Author   `json:"author"`
	Files        []string `json:"files"`
	Remaining    []string `json:"remaining,omitempty"`
	// FilesTotal and RemainingTotal are set when the list beside them was shortened.
	FilesTotal     int `json:"files_total,omitempty"`
	RemainingTotal int `json:"remaining_total,omitempty"`
}

// DefaultCommitMessage builds the default "<KEY>: <title>" checkpoint commit message,
// or "" if either key or title is empty.
func DefaultCommitMessage(taskKey, taskTitle string) string {
	k := strings.TrimSpace(taskKey)
	t := strings.TrimSpace(taskTitle)
	if k == "" || t == "" {
		return ""
	}
	return k + ": " + t
}

// ValidateAuthor verifies that name and email are valid, non-placeholder git identities.
func ValidateAuthor(a Author) error {
	name := strings.TrimSpace(a.Name)
	email := strings.TrimSpace(a.Email)
	if name == "" || email == "" {
		return newError(ErrMissingAuthor, "git author name and email are required", "configure git user.name and user.email or pass Author explicitly")
	}
	if hasUnsafeIdentChars(name) || hasUnsafeIdentChars(email) {
		return newError(ErrMissingAuthor, "git author name or email contains invalid characters", "")
	}
	if strings.IndexFunc(email, unicode.IsSpace) >= 0 {
		return newError(ErrMissingAuthor, fmt.Sprintf("invalid git author email %q", email), "")
	}
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return newError(ErrMissingAuthor, fmt.Sprintf("invalid git author email %q", email), "")
	}
	if strings.Contains(strings.ToLower(email), "(none)") {
		return newError(ErrMissingAuthor, fmt.Sprintf("invalid auto-detected git author email %q", email), "set git user.email explicitly")
	}
	return nil
}

func hasUnsafeIdentChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '<' || r == '>' {
			return true
		}
	}
	return false
}

// ResolveAuthor resolves the commit author from explicit, env, or git config and validates it.
func (e *Engine) ResolveAuthor(ctx context.Context, dir string, explicit Author) (Author, error) {
	a := Author{
		Name:  strings.TrimSpace(explicit.Name),
		Email: strings.TrimSpace(explicit.Email),
	}
	if a.Name == "" {
		a.Name = strings.TrimSpace(e.getenv("GIT_AUTHOR_NAME"))
	}
	if a.Email == "" {
		a.Email = strings.TrimSpace(e.getenv("GIT_AUTHOR_EMAIL"))
	}
	if a.Name == "" {
		if out, _, err := e.run(ctx, dir, 0, nil, "config", "--get", "user.name"); err == nil {
			a.Name = strings.TrimSpace(out)
		}
	}
	if a.Email == "" {
		if out, _, err := e.run(ctx, dir, 0, nil, "config", "--get", "user.email"); err == nil {
			a.Email = strings.TrimSpace(out)
		}
	}
	a.Name = strings.TrimSpace(a.Name)
	a.Email = strings.TrimSpace(a.Email)
	if err := ValidateAuthor(a); err != nil {
		return Author{}, err
	}
	return a, nil
}

// Commit performs a safe, scoped checkpoint commit in WorktreeDir.
func (e *Engine) Commit(ctx context.Context, opts CommitOptions) (*CommitResult, error) {
	st, err := e.Status(ctx, opts.WorktreeDir)
	if err != nil {
		return nil, err
	}
	if st.MergeInProgress {
		return nil, newError(ErrMergeInProgress, "a merge is currently in progress in this worktree", "finish or abort the merge before making a checkpoint commit")
	}
	if len(st.Conflicted) > 0 {
		return nil, newError(ErrDirtyTree, fmt.Sprintf("unresolved conflicts in %s", strings.Join(st.Conflicted, ", ")), "resolve merge conflicts before committing")
	}

	msg := strings.TrimSpace(opts.Message)
	if msg == "" {
		msg = DefaultCommitMessage(opts.TaskKey, opts.TaskTitle)
	}
	if msg == "" {
		return nil, newError(ErrValidation, "commit message is required (or pass both TaskKey and TaskTitle)", "")
	}

	author, err := e.ResolveAuthor(ctx, st.Root, opts.Author)
	if err != nil {
		return nil, err
	}

	explicitMode := len(opts.Files) > 0
	rawPaths := opts.Files
	if !explicitMode {
		if len(opts.AgentFiles) == 0 {
			return nil, newError(ErrValidation, "files or agent_files is required (blind git add -A is not permitted)", "")
		}
		rawPaths = opts.AgentFiles
	}

	toCommit, stagedMap, unstagedMap, untrackedSet, err := e.resolveScopedCommitFiles(ctx, st, rawPaths, explicitMode)
	if err != nil {
		return nil, err
	}
	if len(toCommit) == 0 {
		return nil, newError(ErrNothingToCommit, "no changed files to commit in the specified scope", "")
	}

	if !opts.SkipSecretCheck {
		findings, err := CheckSecrets(st.Root, toCommit)
		if err != nil {
			return nil, err
		}
		if len(findings) > 0 {
			return nil, &Error{
				Code:     ErrSecretDetected,
				Message:  formatSecretMessage(findings),
				Hint:     "remove the secret or exclude the file from commit scope",
				Findings: findings,
			}
		}
	}

	var toAdd []string
	var untrackedToAdd []string
	for _, p := range toCommit {
		_, isUnstaged := unstagedMap[p]
		isUntracked := untrackedSet[p]
		if isUnstaged || isUntracked {
			toAdd = append(toAdd, p)
			if isUntracked {
				untrackedToAdd = append(untrackedToAdd, p)
			}
		}
	}

	if len(untrackedToAdd) > 0 {
		args := append([]string{"check-ignore", "-z", "--"}, untrackedToAdd...)
		if ignOut, _, ignErr := e.run(ctx, st.Root, 0, nil, args...); ignErr == nil {
			var ignored []string
			for _, tok := range strings.Split(ignOut, "\x00") {
				if tok != "" {
					ignored = append(ignored, tok)
				}
			}
			if len(ignored) > 0 {
				return nil, newError(ErrInvalidPath, fmt.Sprintf("refusing to stage gitignored file(s): %s", strings.Join(ignored, ", ")), "")
			}
		}
	}

	if len(toAdd) > 0 {
		args := append([]string{"add", "--"}, toAdd...)
		if _, stderr, err := e.run(ctx, st.Root, 0, nil, args...); err != nil {
			return nil, &Error{
				Code:    ErrGitCommand,
				Message: "git add failed",
				Stderr:  stderr,
				Err:     err,
			}
		}
	}

	toCommitSet := make(map[string]bool, len(toCommit))
	for _, p := range toCommit {
		toCommitSet[p] = true
	}
	hasOtherStaged := false
	for p := range stagedMap {
		if !toCommitSet[p] {
			hasOtherStaged = true
			break
		}
	}

	commitEnv := []string{
		"GIT_AUTHOR_NAME=" + author.Name,
		"GIT_AUTHOR_EMAIL=" + author.Email,
		"GIT_COMMITTER_NAME=" + author.Name,
		"GIT_COMMITTER_EMAIL=" + author.Email,
	}

	if !hasOtherStaged {
		if _, stderr, err := e.run(ctx, st.Root, 0, commitEnv, "commit", "-m", msg); err != nil {
			return nil, &Error{
				Code:    ErrGitCommand,
				Message: "git commit failed",
				Stderr:  stderr,
				Err:     err,
			}
		}
	} else {
		pathspecs := make([]string, 0, len(toCommit)+4)
		seenSpec := make(map[string]bool, len(toCommit)+4)
		for _, p := range toCommit {
			if !seenSpec[p] {
				seenSpec[p] = true
				pathspecs = append(pathspecs, p)
			}
			if c, ok := stagedMap[p]; ok && c.OrigPath != "" && !seenSpec[c.OrigPath] {
				seenSpec[c.OrigPath] = true
				pathspecs = append(pathspecs, c.OrigPath)
			}
		}
		sort.Strings(pathspecs)
		args := append([]string{"commit", "--only", "-m", msg, "--"}, pathspecs...)
		if _, stderr, err := e.run(ctx, st.Root, 0, commitEnv, args...); err != nil {
			return nil, &Error{
				Code:    ErrGitCommand,
				Message: "git commit --only failed",
				Stderr:  stderr,
				Err:     err,
			}
		}
	}

	sha, err := e.revParseCommit(ctx, st.Root, "HEAD")
	if err != nil {
		return nil, err
	}
	shortOut, stderr, err := e.run(ctx, st.Root, 0, nil, "rev-parse", "--short", "HEAD")
	if err != nil {
		return nil, &Error{Code: ErrGitCommand, Message: "git rev-parse --short HEAD failed", Stderr: stderr, Err: err}
	}
	filesOut, stderr, err := e.run(ctx, st.Root, 0, nil, "diff-tree", "--no-commit-id", "--name-only", "-r", "-z", "--root", "HEAD")
	if err != nil {
		return nil, &Error{Code: ErrGitCommand, Message: "git diff-tree failed", Stderr: stderr, Err: err}
	}
	var committed []string
	for _, f := range strings.Split(filesOut, "\x00") {
		if f != "" {
			committed = append(committed, f)
		}
	}
	sort.Strings(committed)

	postSt, err := e.Status(ctx, st.Root)
	if err != nil {
		return nil, err
	}

	return &CommitResult{
		WorktreePath: st.Root,
		Branch:       st.Branch,
		CommitSHA:    sha,
		ShortSHA:     strings.TrimSpace(shortOut),
		Message:      msg,
		Author:       author,
		Files:        committed,
		Remaining:    postSt.ChangedPaths(),
	}, nil
}

func (e *Engine) resolveScopedCommitFiles(
	ctx context.Context,
	st *TreeStatus,
	rawPaths []string,
	explicitMode bool,
) (toCommit []string, stagedMap, unstagedMap map[string]FileChange, untrackedSet map[string]bool, err error) {
	stagedMap = make(map[string]FileChange, len(st.Staged))
	for _, c := range st.Staged {
		stagedMap[c.Path] = c
	}
	unstagedMap = make(map[string]FileChange, len(st.Unstaged))
	for _, c := range st.Unstaged {
		unstagedMap[c.Path] = c
	}
	untrackedSet = make(map[string]bool, len(st.Untracked))
	for _, p := range st.Untracked {
		untrackedSet[p] = true
	}

	allDirty := st.ChangedPaths()
	dirtySet := make(map[string]bool, len(allDirty))
	for _, p := range allDirty {
		dirtySet[p] = true
	}

	cleaned := make([]string, 0, len(rawPaths))
	seenClean := make(map[string]bool, len(rawPaths))
	for _, raw := range rawPaths {
		p, cerr := cleanRepoRelPath(st.Root, raw)
		if cerr != nil {
			return nil, nil, nil, nil, cerr
		}
		if !seenClean[p] {
			seenClean[p] = true
			cleaned = append(cleaned, p)
		}
	}

	commitSet := make(map[string]bool)
	for _, p := range cleaned {
		full := filepath.Join(st.Root, filepath.FromSlash(p))
		fsInfo, statErr := os.Stat(full)
		isDir := statErr == nil && fsInfo.IsDir()

		if isDir {
			for _, d := range allDirty {
				if strings.HasPrefix(d, p+"/") {
					commitSet[d] = true
				}
			}
			continue
		}

		// Handle deleted directories or explicit directory prefixes when not on disk.
		hasPrefixDirty := false
		if !dirtySet[p] {
			for _, d := range allDirty {
				if strings.HasPrefix(d, p+"/") {
					hasPrefixDirty = true
					commitSet[d] = true
				}
			}
		}
		if hasPrefixDirty {
			continue
		}

		if explicitMode && !dirtySet[p] {
			existsOnDisk := statErr == nil
			if errors.Is(statErr, os.ErrNotExist) {
				existsOnDisk = false
			}
			_, _, lsErr := e.run(ctx, st.Root, 0, nil, "ls-files", "--error-unmatch", "--", p)
			if !existsOnDisk {
				if lsErr != nil {
					return nil, nil, nil, nil, newError(ErrInvalidPath, fmt.Sprintf("path %q does not exist in working tree or git index", p), "")
				}
			} else if lsErr != nil {
				if _, _, ignErr := e.run(ctx, st.Root, 0, nil, "check-ignore", "-q", "--", p); ignErr == nil {
					return nil, nil, nil, nil, newError(ErrInvalidPath, fmt.Sprintf("refusing to stage gitignored file %q", p), "")
				}
			}
		}

		if dirtySet[p] {
			commitSet[p] = true
		}
	}

	toCommit = make([]string, 0, len(commitSet))
	for p := range commitSet {
		toCommit = append(toCommit, p)
	}
	sort.Strings(toCommit)
	return toCommit, stagedMap, unstagedMap, untrackedSet, nil
}

func cleanRepoRelPath(root, raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", newError(ErrInvalidPath, "empty file path in commit scope", "")
	}
	if strings.ContainsAny(p, "*?") {
		return "", newError(ErrInvalidPath, fmt.Sprintf("glob patterns are not permitted in commit scope: %q", raw), "")
	}
	if filepath.IsAbs(p) {
		cp := canonicalPath(p)
		cRoot := canonicalPath(root)
		rel, err := filepath.Rel(cRoot, cp)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", newError(ErrInvalidPath, fmt.Sprintf("path %q is outside repository root %s", raw, root), "")
		}
		p = filepath.ToSlash(rel)
	} else {
		p = path.Clean(strings.ReplaceAll(p, "\\", "/"))
		if p == "." || p == ".." || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "../") {
			return "", newError(ErrInvalidPath, fmt.Sprintf("invalid repository-relative path %q", raw), "")
		}
	}
	if p == ".git" || strings.HasPrefix(p, ".git/") {
		return "", newError(ErrInvalidPath, fmt.Sprintf("refusing to stage internal git path %q", raw), "")
	}
	return p, nil
}

func formatSecretMessage(findings []SecretFinding) string {
	parts := make([]string, 0, min(len(findings), 5))
	for i, f := range findings {
		if i == 5 {
			parts = append(parts, fmt.Sprintf("and %d more", len(findings)-i))
			break
		}
		if f.Line > 0 {
			parts = append(parts, fmt.Sprintf("%s:%d (%s)", f.Path, f.Line, f.Rule))
		} else {
			parts = append(parts, fmt.Sprintf("%s (%s)", f.Path, f.Rule))
		}
	}
	return "potential secret(s) detected: " + strings.Join(parts, ", ")
}
