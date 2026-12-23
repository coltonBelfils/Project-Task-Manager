package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"ptm/internal/model"
	"ptm/internal/projpath"
)

// DefaultBranchName derives a git branch name from a task key (e.g. "PTM-271" -> "ptm-271").
func DefaultBranchName(taskKey string) string { return model.TaskBranchName(taskKey) }

// PrepareWorktreeOptions configures Engine.PrepareWorktree.
type PrepareWorktreeOptions struct {
	RepoDir string
	TaskKey string
	// TaskCreatedAt is when the task was created (RFC 3339), which tells it from an earlier
	// task with the same key; "" if not known.
	TaskCreatedAt   string
	Branch          string
	ParentBranch    string
	Remote          string
	Fetch           bool
	StartPoint      string
	WorktreeDir     string
	WorktreeBaseDir string
	BindExisting    bool
	// Ancestors are the task's parent tasks' integration branches, nearest first, and
	// BaseBranch what the outermost one forks from (hierarchical task branches,
	// PTM-529). PrepareWorktree creates the missing ones and, when ParentBranch is
	// empty, cuts the task branch from Ancestors[0].
	Ancestors  []model.BranchAncestor
	BaseBranch string
}

// PrepareWorktree creates or reuses a ptm-managed worktree and branch from the
// current (parent) branch, or binds a pre-existing linked worktree (e.g. from T3),
// recording the parent branch for later merge and cleanup.
func (e *Engine) PrepareWorktree(ctx context.Context, opts PrepareWorktreeOptions) (*WorktreeResult, error) {
	ctx, unlock, err := e.lockRepo(ctx, opts.RepoDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	info, err := e.InspectRepo(ctx, opts.RepoDir)
	if err != nil {
		return nil, err
	}
	if info.Unborn {
		return nil, newError(ErrUnbornRepo, "repository has no commits yet", "create an initial commit before creating a task worktree")
	}

	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = "origin"
	}
	if strings.HasPrefix(remote, "-") {
		return nil, newError(ErrInvalidRef, fmt.Sprintf("invalid remote name %q", remote), "")
	}

	fetched := false
	if opts.Fetch {
		fr, err := e.Fetch(ctx, info.MainRoot, FetchOptions{Remote: remote, AllowMissingRemote: true})
		if err != nil {
			return nil, err
		}
		fetched = !fr.Skipped
	}

	mainDirty, err := e.IsDirty(ctx, info.MainRoot)
	if err != nil {
		return nil, err
	}

	var ancestors []AncestorBranchResult
	if len(opts.Ancestors) > 0 {
		if ancestors, err = e.ensureAncestorBranches(ctx, info, opts.Ancestors, opts.BaseBranch, remote); err != nil {
			return nil, err
		}
		if strings.TrimSpace(opts.ParentBranch) == "" {
			opts.ParentBranch = strings.TrimSpace(opts.Ancestors[0].Branch)
		}
		// A task branch cut before its parent had a branch keeps its recorded parent:
		// re-targeting work in flight is a merge somebody did not ask for.
		branch := strings.TrimSpace(opts.Branch)
		if branch == "" {
			branch = DefaultBranchName(opts.TaskKey)
		}
		if rec, err := loadBranchRecord(info.GitCommonDir, branch); err == nil {
			if rec = recordForTask(rec, opts.TaskKey, opts.TaskCreatedAt); rec != nil && rec.ParentBranch != "" && rec.ParentBranch != branch {
				opts.ParentBranch = rec.ParentBranch
			}
		}
	}

	var res *WorktreeResult
	if opts.BindExisting {
		res, err = e.bindExistingWorktree(ctx, info, opts, remote, fetched, mainDirty)
	} else {
		res, err = e.createOrReuseWorktree(ctx, info, opts, remote, fetched, mainDirty)
	}
	if err != nil {
		return nil, err
	}
	res.Ancestors = ancestors
	return res, nil
}

func (e *Engine) bindExistingWorktree(ctx context.Context, info *RepoInfo, opts PrepareWorktreeOptions, remote string, fetched, mainDirty bool) (*WorktreeResult, error) {
	targetDir := info.CheckoutRoot
	if strings.TrimSpace(opts.WorktreeDir) != "" {
		targetDir = projpath.Resolve(opts.WorktreeDir)
	}
	if targetDir == info.MainRoot {
		return nil, newError(ErrWorktreeMismatch, fmt.Sprintf("%s is the main checkout, not a linked worktree", targetDir), "pass a linked worktree path or set BindExisting=false")
	}

	var wt *WorktreeInfo
	for i := range info.Worktrees {
		if info.Worktrees[i].Path == targetDir {
			wt = &info.Worktrees[i]
			break
		}
	}
	if wt == nil {
		return nil, newError(ErrWorktreeMismatch, fmt.Sprintf("%s is not a registered linked worktree of %s", targetDir, info.MainRoot), "")
	}

	reqBranch := strings.TrimSpace(opts.Branch)
	branch := wt.Branch
	reusedBranch, reusedRemote := branch != "", ""

	if reqBranch == "" && (wt.Detached || branch == "") {
		if strings.TrimSpace(opts.TaskKey) != "" {
			reqBranch = DefaultBranchName(opts.TaskKey)
		}
		if reqBranch == "" {
			return nil, newError(ErrDetachedHead, fmt.Sprintf("worktree %s is on a detached HEAD", targetDir), "pass Branch or TaskKey to name a branch")
		}
	}

	if reqBranch != "" && reqBranch != wt.Branch {
		if err := e.validateBranch(ctx, info.MainRoot, reqBranch); err != nil {
			return nil, err
		}
		wtStatus, err := e.Status(ctx, targetDir)
		if err != nil {
			return nil, err
		}
		if wtStatus.Dirty {
			return nil, newError(ErrDirtyTree, fmt.Sprintf("cannot switch branch in dirty worktree %s", targetDir), "commit or clean changes before switching branch")
		}
		if info, err = e.clearMissingFor(ctx, info, reqBranch, ""); err != nil {
			return nil, err
		}
		if err := e.clearLeftover(ctx, info, reqBranch, opts.TaskKey, opts.TaskCreatedAt, parentHint(info, opts, reqBranch), remote, false); err != nil {
			return nil, err
		}
		for _, other := range info.Worktrees {
			if other.Path != targetDir && other.Branch == reqBranch {
				return nil, newError(ErrBranchInUse, fmt.Sprintf("branch %q is already checked out at %s", reqBranch, other.Path), "")
			}
		}
		var args []string
		reusedBranch = false
		if e.refExists(ctx, info.MainRoot, "refs/heads/"+reqBranch) {
			args = []string{"checkout", reqBranch}
			reusedBranch = true
		} else if ref := e.remoteOnlyRef(ctx, info.MainRoot, reqBranch, opts.ParentBranch, remote); ref != "" && e.onSomeBranch(ctx, targetDir) {
			args = []string{"checkout", "-b", reqBranch, "--track", ref}
			reusedBranch, reusedRemote = true, remote+"/"+reqBranch
		} else {
			args = []string{"checkout", "-b", reqBranch}
		}
		if _, stderr, err := e.run(ctx, targetDir, 0, nil, args...); err != nil {
			return nil, &Error{
				Code:    ErrGitCommand,
				Message: fmt.Sprintf("failed to switch worktree to branch %q", reqBranch),
				Stderr:  stderr,
				Err:     err,
			}
		}
		branch = reqBranch
	}

	rec, err := loadBranchRecord(info.GitCommonDir, branch)
	if err != nil {
		return nil, err
	}
	rec = recordForTask(rec, opts.TaskKey, opts.TaskCreatedAt)
	parentBranch, err := e.resolveExistingParentBranch(ctx, info, rec, opts.ParentBranch, branch, remote)
	if err != nil {
		return nil, err
	}
	if err := e.clearLeftover(ctx, info, branch, opts.TaskKey, opts.TaskCreatedAt, parentBranch, remote, true); err != nil {
		return nil, err
	}

	// Another tool's worktree, perhaps with an agent already at work in it: report commits
	// its branch lacks, but do not move it.
	sync, err := e.syncRemoteBranch(ctx, info, branch, parentBranch, remote, false)
	if err != nil {
		return nil, err
	}

	managed := false
	createdAt := ""
	baseCommit := ""
	if rec != nil {
		managed = rec.managesWorktree(targetDir)
		createdAt = rec.CreatedAt
		baseCommit = rec.BaseCommit
	}

	headCommit, err := e.revParseCommit(ctx, targetDir, "HEAD")
	if err != nil {
		return nil, err
	}
	if baseCommit == "" {
		baseCommit = e.inferBaseCommit(ctx, targetDir, parentBranch, remote, headCommit)
	}

	taskKey := strings.TrimSpace(opts.TaskKey)
	if taskKey == "" && rec != nil {
		taskKey = rec.TaskKey
	}

	if err := saveBranchRecord(info.GitCommonDir, BranchRecord{
		TaskKey:         taskKey,
		TaskCreatedAt:   recordedCreation(opts, rec),
		Branch:          branch,
		ParentBranch:    parentBranch,
		Remote:          remote,
		BaseCommit:      baseCommit,
		WorktreePath:    targetDir,
		ManagedWorktree: managed,
		CreatedAt:       createdAt,
	}); err != nil {
		return nil, err
	}

	return &WorktreeResult{
		MainRoot:        info.MainRoot,
		WorktreePath:    targetDir,
		Branch:          branch,
		ParentBranch:    parentBranch,
		Remote:          remote,
		BaseCommit:      baseCommit,
		HeadCommit:      headCommit,
		ManagedWorktree: managed,
		ReusedBranch:    reusedBranch,
		ReusedRemote:    reusedRemote,
		Warning:         sync.warning,
		ReusedWorktree:  true,
		Fetched:         fetched,
		MainDirty:       mainDirty,
	}, nil
}

func (e *Engine) createOrReuseWorktree(ctx context.Context, info *RepoInfo, opts PrepareWorktreeOptions, remote string, fetched, mainDirty bool) (*WorktreeResult, error) {
	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		branch = DefaultBranchName(opts.TaskKey)
	}
	if branch == "" {
		return nil, newError(ErrValidation, "branch or task_key is required", "")
	}
	if err := e.validateBranch(ctx, info.MainRoot, branch); err != nil {
		return nil, err
	}

	baseDir := e.worktreeBaseDir(info.MainRoot, opts.WorktreeBaseDir)
	reqWt := ""
	if strings.TrimSpace(opts.WorktreeDir) != "" {
		reqWt = projpath.Resolve(opts.WorktreeDir)
	}

	info, err := e.clearMissingFor(ctx, info, branch, reqWt)
	if err != nil {
		return nil, err
	}
	parent := parentHint(info, opts, branch)
	if err := e.clearLeftover(ctx, info, branch, opts.TaskKey, opts.TaskCreatedAt, parent, remote, false); err != nil {
		return nil, err
	}
	// Check if the branch is already checked out in any worktree.
	for _, wt := range info.Worktrees {
		if wt.Branch != branch {
			continue
		}
		if wt.Path == info.MainRoot {
			return nil, newError(ErrBranchInUse, fmt.Sprintf("branch %q is currently checked out in main checkout %s", branch, info.MainRoot), "use a task branch or switch the main checkout first")
		}
		if reqWt != "" && reqWt != wt.Path {
			return nil, newError(ErrBranchInUse, fmt.Sprintf("branch %q is already checked out in worktree %s", branch, wt.Path), "")
		}
		sync, err := e.syncRemoteBranch(ctx, info, branch, parent, remote, true)
		if err != nil {
			return nil, err
		}
		return sync.report(e.reuseLinkedWorktree(ctx, info, wt, opts, branch, remote, baseDir, fetched, mainDirty))
	}

	if reqWt != "" {
		if err := ensureWorktreeTargetAvailable(info, reqWt); err != nil {
			return nil, err
		}
	}

	sync, err := e.syncRemoteBranch(ctx, info, branch, parent, remote, true)
	if err != nil {
		return nil, err
	}
	// Check if the local branch already exists without a worktree.
	if e.refExists(ctx, info.MainRoot, "refs/heads/"+branch) {
		rec, err := loadBranchRecord(info.GitCommonDir, branch)
		if err != nil {
			return nil, err
		}
		rec = recordForTask(rec, opts.TaskKey, opts.TaskCreatedAt)
		parentBranch, err := e.resolveExistingParentBranch(ctx, info, rec, opts.ParentBranch, branch, remote)
		if err != nil {
			return nil, err
		}

		wtPath := reqWt
		if wtPath == "" {
			wtPath = defaultWorktreePath(info, baseDir, branch)
		}
		if err := ensureWorktreeTargetAvailable(info, wtPath); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
			return nil, err
		}
		if _, stderr, err := e.run(ctx, info.MainRoot, 0, nil, "worktree", "add", "--", wtPath, branch); err != nil {
			return nil, &Error{
				Code:    ErrGitCommand,
				Message: fmt.Sprintf("failed to attach worktree %s for existing branch %q", wtPath, branch),
				Stderr:  stderr,
				Err:     err,
			}
		}

		headCommit, err := e.revParseCommit(ctx, wtPath, "HEAD")
		if err != nil {
			return nil, err
		}
		createdAt, baseCommit, taskKey := "", "", strings.TrimSpace(opts.TaskKey)
		if rec != nil {
			createdAt = rec.CreatedAt
			baseCommit = rec.BaseCommit
			if taskKey == "" {
				taskKey = rec.TaskKey
			}
		}
		if baseCommit == "" {
			baseCommit = e.inferBaseCommit(ctx, wtPath, parentBranch, remote, headCommit)
		}
		if err := saveBranchRecord(info.GitCommonDir, BranchRecord{
			TaskKey:         taskKey,
			TaskCreatedAt:   recordedCreation(opts, rec),
			Branch:          branch,
			ParentBranch:    parentBranch,
			Remote:          remote,
			BaseCommit:      baseCommit,
			WorktreePath:    wtPath,
			ManagedWorktree: true,
			CreatedAt:       createdAt,
		}); err != nil {
			return nil, err
		}
		return &WorktreeResult{
			MainRoot:        info.MainRoot,
			WorktreePath:    wtPath,
			Branch:          branch,
			ParentBranch:    parentBranch,
			Remote:          remote,
			BaseCommit:      baseCommit,
			HeadCommit:      headCommit,
			ManagedWorktree: true,
			ReusedBranch:    true,
			ReusedRemote:    sync.from,
			Warning:         sync.warning,
			ReusedWorktree:  false,
			Fetched:         fetched,
			MainDirty:       mainDirty,
		}, nil
	}

	// Create a brand new task branch from the parent branch.
	parentBranch := strings.TrimSpace(opts.ParentBranch)
	if parentBranch == "" {
		if info.Detached || info.Branch == "" {
			return nil, newError(ErrDetachedHead, "cannot determine parent branch from detached HEAD", "pass ParentBranch explicitly")
		}
		parentBranch = info.Branch
	}
	if parentBranch == branch {
		return nil, newError(ErrInvalidRef, fmt.Sprintf("task branch %q cannot equal parent branch", branch), "")
	}
	if err := e.validateBranch(ctx, info.MainRoot, parentBranch); err != nil {
		return nil, err
	}

	startRef, err := e.resolveStartPoint(ctx, info.MainRoot, parentBranch, remote, opts.StartPoint)
	if err != nil {
		return nil, err
	}
	baseCommit, err := e.revParseCommit(ctx, info.MainRoot, startRef)
	if err != nil {
		return nil, err
	}

	wtPath := reqWt
	if wtPath == "" {
		wtPath = defaultWorktreePath(info, baseDir, branch)
	}
	if err := ensureWorktreeTargetAvailable(info, wtPath); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		return nil, err
	}
	if _, stderr, err := e.run(ctx, info.MainRoot, 0, nil, "worktree", "add", "-b", branch, "--", wtPath, baseCommit); err != nil {
		return nil, &Error{
			Code:    ErrGitCommand,
			Message: fmt.Sprintf("failed to create worktree %s on branch %q", wtPath, branch),
			Stderr:  stderr,
			Err:     err,
		}
	}

	if err := saveBranchRecord(info.GitCommonDir, BranchRecord{
		TaskKey:         strings.TrimSpace(opts.TaskKey),
		TaskCreatedAt:   strings.TrimSpace(opts.TaskCreatedAt),
		Branch:          branch,
		ParentBranch:    parentBranch,
		Remote:          remote,
		BaseCommit:      baseCommit,
		WorktreePath:    wtPath,
		ManagedWorktree: true,
	}); err != nil {
		return nil, err
	}

	return &WorktreeResult{
		MainRoot:        info.MainRoot,
		WorktreePath:    wtPath,
		Branch:          branch,
		ParentBranch:    parentBranch,
		Remote:          remote,
		BaseCommit:      baseCommit,
		HeadCommit:      baseCommit,
		ManagedWorktree: true,
		ReusedBranch:    false,
		ReusedWorktree:  false,
		Fetched:         fetched,
		MainDirty:       mainDirty,
	}, nil
}

// parentHint is the best guess at a task branch's parent branch before its record is read.
func parentHint(info *RepoInfo, opts PrepareWorktreeOptions, branch string) string {
	if p := strings.TrimSpace(opts.ParentBranch); p != "" {
		return p
	}
	if info.Branch != "" && info.Branch != branch {
		return info.Branch
	}
	if mb := mainWorktreeBranch(info); mb != branch {
		return mb
	}
	return ""
}

// recordedCreation is the task's creation date to keep in the branch record: the caller's, or
// the one recorded before when the caller sends none.
func recordedCreation(opts PrepareWorktreeOptions, rec *BranchRecord) string {
	if c := strings.TrimSpace(opts.TaskCreatedAt); c != "" || rec == nil {
		return c
	}
	return rec.TaskCreatedAt
}

func (e *Engine) reuseLinkedWorktree(ctx context.Context, info *RepoInfo, wt WorktreeInfo, opts PrepareWorktreeOptions, branch, remote, baseDir string, fetched, mainDirty bool) (*WorktreeResult, error) {
	rec, err := loadBranchRecord(info.GitCommonDir, branch)
	if err != nil {
		return nil, err
	}
	rec = recordForTask(rec, opts.TaskKey, opts.TaskCreatedAt)
	parentBranch, err := e.resolveExistingParentBranch(ctx, info, rec, opts.ParentBranch, branch, remote)
	if err != nil {
		return nil, err
	}

	managed := isUnderDir(wt.Path, baseDir)
	createdAt, baseCommit, taskKey := "", "", strings.TrimSpace(opts.TaskKey)
	if rec != nil {
		managed = rec.managesWorktree(wt.Path)
		createdAt = rec.CreatedAt
		baseCommit = rec.BaseCommit
		if taskKey == "" {
			taskKey = rec.TaskKey
		}
	}

	headCommit, err := e.revParseCommit(ctx, wt.Path, "HEAD")
	if err != nil {
		return nil, err
	}
	if baseCommit == "" {
		baseCommit = e.inferBaseCommit(ctx, wt.Path, parentBranch, remote, headCommit)
	}

	if err := saveBranchRecord(info.GitCommonDir, BranchRecord{
		TaskKey:         taskKey,
		TaskCreatedAt:   recordedCreation(opts, rec),
		Branch:          branch,
		ParentBranch:    parentBranch,
		Remote:          remote,
		BaseCommit:      baseCommit,
		WorktreePath:    wt.Path,
		ManagedWorktree: managed,
		CreatedAt:       createdAt,
	}); err != nil {
		return nil, err
	}

	return &WorktreeResult{
		MainRoot:        info.MainRoot,
		WorktreePath:    wt.Path,
		Branch:          branch,
		ParentBranch:    parentBranch,
		Remote:          remote,
		BaseCommit:      baseCommit,
		HeadCommit:      headCommit,
		ManagedWorktree: managed,
		ReusedBranch:    true,
		ReusedWorktree:  true,
		Fetched:         fetched,
		MainDirty:       mainDirty,
	}, nil
}

func (e *Engine) validateBranch(ctx context.Context, dir, branch string) error {
	if branch == "" || strings.HasPrefix(branch, "-") {
		return newError(ErrInvalidRef, fmt.Sprintf("invalid branch name %q", branch), "")
	}
	if _, stderr, err := e.run(ctx, dir, 0, nil, "check-ref-format", "--branch", branch); err != nil {
		return &Error{
			Code:    ErrInvalidRef,
			Message: fmt.Sprintf("invalid branch name %q", branch),
			Stderr:  stderr,
			Err:     err,
		}
	}
	return nil
}

func (e *Engine) refExists(ctx context.Context, dir, fullRef string) bool {
	_, _, err := e.run(ctx, dir, 0, nil, "show-ref", "--verify", "--quiet", fullRef)
	return err == nil
}

func (e *Engine) revParseCommit(ctx context.Context, dir, ref string) (string, error) {
	if strings.HasPrefix(ref, "-") {
		return "", newError(ErrInvalidRef, fmt.Sprintf("invalid ref %q", ref), "")
	}
	out, stderr, err := e.run(ctx, dir, 0, nil, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", &Error{
			Code:    ErrInvalidRef,
			Message: fmt.Sprintf("ref %q does not resolve to a commit", ref),
			Stderr:  stderr,
			Err:     err,
		}
	}
	return strings.TrimSpace(out), nil
}

func (e *Engine) resolveStartPoint(ctx context.Context, dir, parentBranch, remote, explicit string) (string, error) {
	if sp := strings.TrimSpace(explicit); sp != "" {
		if strings.HasPrefix(sp, "-") {
			return "", newError(ErrInvalidRef, fmt.Sprintf("invalid start point %q", sp), "")
		}
		return sp, nil
	}
	localRef := "refs/heads/" + parentBranch
	remoteRef := "refs/remotes/" + remote + "/" + parentBranch
	hasLocal := e.refExists(ctx, dir, localRef)
	hasRemote := e.refExists(ctx, dir, remoteRef)

	switch {
	case hasLocal && hasRemote:
		localSHA, errL := e.revParseCommit(ctx, dir, localRef)
		remoteSHA, errR := e.revParseCommit(ctx, dir, remoteRef)
		if errL == nil && errR == nil && localSHA != remoteSHA {
			if e.isAncestor(ctx, dir, localRef, remoteRef) {
				return remoteRef, nil
			}
		}
		return localRef, nil
	case hasLocal:
		return localRef, nil
	case hasRemote:
		return remoteRef, nil
	default:
		return "", newError(ErrInvalidRef, fmt.Sprintf("parent branch %q not found locally or on remote %q", parentBranch, remote), "")
	}
}

func (e *Engine) resolveExistingParentBranch(ctx context.Context, info *RepoInfo, rec *BranchRecord, explicitParent, branch, remote string) (string, error) {
	reqParent := strings.TrimSpace(explicitParent)
	if reqParent != "" {
		if reqParent == branch {
			return "", newError(ErrInvalidRef, fmt.Sprintf("parent branch %q cannot equal task branch", reqParent), "")
		}
		if err := e.validateBranch(ctx, info.MainRoot, reqParent); err != nil {
			return "", err
		}
		if rec != nil && rec.ParentBranch != "" && reqParent == rec.ParentBranch {
			return rec.ParentBranch, nil
		}
		if !e.refExists(ctx, info.MainRoot, "refs/heads/"+reqParent) && !e.refExists(ctx, info.MainRoot, "refs/remotes/"+remote+"/"+reqParent) {
			return "", newError(ErrInvalidRef, fmt.Sprintf("parent branch %q not found locally or on remote %q", reqParent, remote), "")
		}
		return reqParent, nil
	}
	if rec != nil && rec.ParentBranch != "" && rec.ParentBranch != branch {
		return rec.ParentBranch, nil
	}
	if !info.Detached && info.Branch != "" && info.Branch != branch {
		return info.Branch, nil
	}
	if mb := mainWorktreeBranch(info); mb != "" && mb != branch {
		return mb, nil
	}
	if rh := e.remoteHeadBranch(ctx, info.MainRoot, remote); rh != "" && rh != branch {
		return rh, nil
	}
	return "", newError(ErrDetachedHead, fmt.Sprintf("cannot determine parent branch for %q", branch), "pass ParentBranch explicitly")
}

// DefaultBranch is the branch that remote's HEAD names, or "" when the clone does not say.
func (e *Engine) DefaultBranch(ctx context.Context, dir, remote string) string {
	return e.remoteHeadBranch(ctx, dir, remote)
}

func (e *Engine) remoteHeadBranch(ctx context.Context, dir, remote string) string {
	out, _, err := e.run(ctx, dir, 0, nil, "symbolic-ref", "--quiet", "--short", "refs/remotes/"+remote+"/HEAD")
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(out)
	return strings.TrimPrefix(s, remote+"/")
}

func mainWorktreeBranch(info *RepoInfo) string {
	for _, wt := range info.Worktrees {
		if wt.Path == info.MainRoot && !wt.Detached {
			return wt.Branch
		}
	}
	return ""
}

func (e *Engine) inferBaseCommit(ctx context.Context, dir, parentBranch, remote, fallback string) string {
	for _, ref := range []string{"refs/heads/" + parentBranch, "refs/remotes/" + remote + "/" + parentBranch} {
		if e.refExists(ctx, dir, ref) {
			if out, _, err := e.run(ctx, dir, 0, nil, "merge-base", ref, "HEAD"); err == nil {
				if sha := strings.TrimSpace(out); sha != "" {
					return sha
				}
			}
		}
	}
	return fallback
}

func (e *Engine) worktreeBaseDir(mainRoot, optBase string) string {
	if strings.TrimSpace(optBase) != "" {
		return projpath.Resolve(optBase)
	}
	if e != nil && strings.TrimSpace(e.WorktreeBaseDir) != "" {
		return projpath.Resolve(e.WorktreeBaseDir)
	}
	return filepath.Join(filepath.Dir(mainRoot), ".ptm-worktrees", filepath.Base(mainRoot))
}

func defaultWorktreePath(info *RepoInfo, baseDir, branch string) string {
	cand := filepath.Join(baseDir, sanitizePrefix(branch))
	if ensureWorktreeTargetAvailable(info, cand) == nil {
		return cand
	}
	sum := sha256.Sum256([]byte(branch))
	return filepath.Join(baseDir, sanitizePrefix(branch)+"-"+hex.EncodeToString(sum[:3]))
}

func ensureWorktreeTargetAvailable(info *RepoInfo, wtPath string) error {
	for _, wt := range info.Worktrees {
		if wt.Path == wtPath {
			return newError(ErrWorktreeMismatch, fmt.Sprintf("worktree path %s is already in use (branch %q)", wtPath, wt.Branch), "")
		}
	}
	st, err := os.Stat(wtPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return newError(ErrWorktreeMismatch, fmt.Sprintf("worktree target %s exists and is not a directory", wtPath), "")
	}
	entries, err := os.ReadDir(wtPath)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return newError(ErrWorktreeMismatch, fmt.Sprintf("worktree directory %s already exists and is non-empty", wtPath), "")
	}
	return nil
}

func isUnderDir(path, base string) bool {
	cPath := projpath.Resolve(path)
	cBase := projpath.Resolve(base)
	if cPath == "" || cBase == "" {
		return false
	}
	rel, err := filepath.Rel(cBase, cPath)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
