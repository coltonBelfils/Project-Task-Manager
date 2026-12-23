package git

import (
	"context"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// Land statuses beyond the MergeStatus* values (hierarchical task branches, PTM-533).
const (
	// LandStatusNoBranch: the parent task has no integration branch; nothing to land.
	LandStatusNoBranch = model.LandNoBranch
	// LandStatusNothing: the integration branch has no commits its parent branch lacks.
	LandStatusNothing = model.LandNothing
)

// LandOptions configures Engine.Land.
type LandOptions struct {
	RepoDir string
	// TaskKey is the parent task whose integration branch lands; Branch defaults to its
	// DefaultBranchName.
	TaskKey string
	// TaskCreatedAt is when the parent task was created, "" if not known: the branch of an
	// earlier task with the same key is not landed.
	TaskCreatedAt string
	Branch        string
	// Ancestors are the parent task's own parent tasks' branches, nearest first, and
	// BaseBranch what the outermost forks from. The branch lands in its recorded parent
	// branch, else Ancestors[0], else BaseBranch, else the main checkout's branch.
	Ancestors  []model.BranchAncestor
	BaseBranch string
	Remote     string
	Agent      string
	Author     Author
	TaskLookup TaskContextClient
	Verify     VerifyFunc
	SkipVerify bool
	Strategy   string
	PRTitle    string
	PRBody     string
}

// Land merges a parent task's integration branch into its own parent branch once all
// its children are done: the chain syncs, the parent branch is merged in, the verify
// gate runs, and the parent branch fast-forwards and is pushed (or, with StrategyPR, a
// pull request opens). A conflict is aborted, so nothing is left in progress: the
// caller reports it as work for an agent. The integration branch is deleted after it
// lands, locally and on the remote.
func (e *Engine) Land(ctx context.Context, opts LandOptions) (*MergeResult, error) {
	ctx, unlock, err := e.lockRepo(ctx, opts.RepoDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	info, err := e.InspectRepo(ctx, opts.RepoDir)
	if err != nil {
		return nil, err
	}
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = "origin"
	}
	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		branch = DefaultBranchName(opts.TaskKey)
	}
	if err := e.validateBranch(ctx, info.MainRoot, branch); err != nil {
		return nil, err
	}
	hasRemote, err := e.checkRemoteConfigured(ctx, info.MainRoot, remote, false)
	if err != nil {
		return nil, err
	}
	if hasRemote {
		if _, err := e.Fetch(ctx, info.MainRoot, FetchOptions{Remote: remote, AllowMissingRemote: true}); err != nil {
			return nil, err
		}
	}
	localRef, remoteRef := "refs/heads/"+branch, "refs/remotes/"+remote+"/"+branch
	result := func(status, parent string) *MergeResult {
		return &MergeResult{Status: status, MainRoot: info.MainRoot, Branch: branch, ParentBranch: parent, Remote: remote}
	}
	rec, err := loadBranchRecord(info.GitCommonDir, branch)
	if err != nil {
		return nil, err
	}
	if rec.ofEarlierTask(opts.TaskKey, opts.TaskCreatedAt) {
		return result(LandStatusNoBranch, ""), nil
	}
	if !e.refExists(ctx, info.MainRoot, localRef) {
		if !hasRemote || !e.refExists(ctx, info.MainRoot, remoteRef) {
			return result(LandStatusNoBranch, ""), nil
		}
		if _, stderr, err := e.run(ctx, info.MainRoot, 0, nil, "branch", "--", branch, remoteRef); err != nil {
			return nil, &Error{Code: ErrGitCommand, Message: fmt.Sprintf("failed to create local %s from %s", branch, remoteRef), Stderr: stderr, Err: err}
		}
	}

	parent := ""
	switch {
	case rec != nil && rec.ParentBranch != "" && rec.ParentBranch != branch:
		parent = rec.ParentBranch
	case len(opts.Ancestors) > 0:
		parent = opts.Ancestors[0].Branch
	case strings.TrimSpace(opts.BaseBranch) != "":
		parent = strings.TrimSpace(opts.BaseBranch)
	default:
		parent = mainWorktreeBranch(info)
	}
	if parent == "" {
		return nil, newError(ErrDetachedHead, fmt.Sprintf("cannot determine where %s lands", branch), "")
	}
	if rec == nil || rec.ParentBranch != parent {
		nr := BranchRecord{TaskKey: opts.TaskKey, TaskCreatedAt: opts.TaskCreatedAt, Branch: branch, ParentBranch: parent, Remote: remote}
		if rec != nil {
			nr.CreatedAt, nr.BaseCommit, nr.WorktreePath, nr.ManagedWorktree = rec.CreatedAt, rec.BaseCommit, rec.WorktreePath, rec.ManagedWorktree
		}
		if err := saveBranchRecord(info.GitCommonDir, nr); err != nil {
			return nil, err
		}
	}

	// The parent branch may itself be a missing integration branch (its own parent task's).
	if chain := chainFrom(opts.Ancestors, parent); len(chain) > 0 {
		if _, err := e.ensureAncestorBranches(ctx, info, chain, opts.BaseBranch, remote); err != nil {
			return nil, err
		}
	}
	_, branchSHA, err := e.resolveTargetParent(ctx, info.MainRoot, branch, remote, hasRemote)
	if err != nil {
		return nil, err
	}
	_, parentSHA, err := e.resolveTargetParent(ctx, info.MainRoot, parent, remote, hasRemote)
	if err != nil {
		return nil, err
	}
	// The remote copy may be ahead (a child's pull request merged on the host): catch up.
	if cur, err := e.revParseCommit(ctx, info.MainRoot, localRef); err == nil && cur != branchSHA {
		if err := e.fastForwardParent(ctx, info.MainRoot, branch, branchSHA); err != nil {
			return nil, err
		}
	}
	if e.isAncestor(ctx, info.MainRoot, branchSHA, parentSHA) {
		e.deleteLandedBranch(ctx, info, branch, remote, hasRemote)
		return result(LandStatusNothing, parent), nil
	}

	dir, temp, err := e.landCheckout(ctx, info, branch)
	if err != nil {
		return nil, err
	}
	res, err := e.Merge(ctx, MergeOptions{
		WorktreeDir:     dir,
		Branch:          branch,
		ParentBranch:    parent,
		Remote:          remote,
		TaskKey:         opts.TaskKey,
		Agent:           opts.Agent,
		Author:          opts.Author,
		TaskLookup:      opts.TaskLookup,
		Verify:          opts.Verify,
		SkipVerify:      opts.SkipVerify,
		KeepWorktree:    !temp,
		KeepBranch:      !temp, // someone's own checkout of the branch stays as it is
		RemoveUnmanaged: true,
		Strategy:        opts.Strategy,
		PRTitle:         opts.PRTitle,
		PRBody:          opts.PRBody,
		Ancestors:       opts.Ancestors,
		BaseBranch:      opts.BaseBranch,
	})
	if err != nil {
		if temp {
			e.removeSyncWorktree(ctx, info.MainRoot, dir)
		}
		return nil, err
	}
	switch res.Status {
	case MergeStatusConflict:
		if _, abErr := e.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: MergeOptions{WorktreeDir: dir, Branch: branch}, Abort: true}); abErr != nil {
			return nil, abErr
		}
		if temp {
			e.removeSyncWorktree(ctx, info.MainRoot, dir)
		}
	case MergeStatusVerifyFailed:
		// Merge committed the parent branch into the integration branch locally; drop that
		// merge commit so the branch is as its children left it.
		if temp {
			e.removeSyncWorktree(ctx, info.MainRoot, dir)
		}
		res.CleanupWarning = e.undoLandMerge(ctx, info.MainRoot, dir, temp, branch, parent, branchSHA, res.CommitSHA)
	case MergeStatusMerged:
		if temp {
			e.deleteLandedBranch(ctx, info, branch, remote, hasRemote)
		} else if hasRemote {
			e.deleteRemoteBranch(ctx, info.MainRoot, branch, remote)
		}
	case MergeStatusPROpened:
		if temp {
			e.removeSyncWorktree(ctx, info.MainRoot, dir)
		}
	}
	return res, nil
}

// undoLandMerge moves branch back from mergedSHA, the merge commit whose checks failed, to
// branchSHA, where its children left it. Anything done while the checks ran is kept: when
// the branch has moved on, or its checkout has changes the move would discard, the branch
// stays where it is and the returned warning says so.
func (e *Engine) undoLandMerge(ctx context.Context, mainRoot, dir string, temp bool, branch, parent, branchSHA, mergedSHA string) string {
	localRef := "refs/heads/" + branch
	cur, err := e.revParseCommit(ctx, mainRoot, localRef)
	if err != nil || cur == branchSHA {
		return ""
	}
	if cur != mergedSHA {
		return fmt.Sprintf("%s moved to %s while the checks ran, so it was left there with %s merged in (merge commit %s)",
			branch, shortID(cur), parent, shortID(mergedSHA))
	}
	// Someone's checkout: they may have edited files while the checks ran, or switched to
	// another branch, which must not move. --keep moves the branch back but refuses rather
	// than discard their changes.
	head := ""
	if !temp {
		head, _, _ = e.run(ctx, dir, 0, nil, "symbolic-ref", "--quiet", "HEAD")
	}
	var stderr string
	if strings.TrimSpace(head) == localRef {
		_, stderr, err = e.run(ctx, dir, 0, nil, "reset", "--keep", branchSHA)
	} else {
		_, stderr, err = e.run(ctx, mainRoot, 0, nil, "update-ref", localRef, branchSHA, mergedSHA)
	}
	if err != nil {
		return strings.TrimSpace(fmt.Sprintf(
			"could not move %s back to %s after the failed checks, so it still has %s merged in (merge commit %s); uncommitted changes in %s were kept: %s",
			branch, shortID(branchSHA), parent, shortID(cur), dir, strings.TrimSpace(stderr)))
	}
	return ""
}

// landCheckout is the worktree to land branch from: the one that has it checked out, or
// a new temporary one.
func (e *Engine) landCheckout(ctx context.Context, info *RepoInfo, branch string) (string, bool, error) {
	info, err := e.clearMissingFor(ctx, info, branch, "")
	if err != nil {
		return "", false, err
	}
	for _, wt := range info.Worktrees {
		if !wt.Bare && wt.Branch == branch {
			if wt.Path == info.MainRoot {
				return "", false, newError(ErrBranchInUse, fmt.Sprintf("%s is checked out in the main checkout %s", branch, info.MainRoot), "switch the main checkout back to its usual branch")
			}
			return wt.Path, false, nil
		}
	}
	dir, _, err := e.syncCheckout(ctx, info, branch)
	if err != nil {
		return "", false, err
	}
	return dir, true, nil
}

func (e *Engine) deleteLandedBranch(ctx context.Context, info *RepoInfo, branch, remote string, hasRemote bool) {
	for _, wt := range info.Worktrees {
		if wt.Branch == branch {
			return // somebody's checkout: leave it
		}
	}
	if _, _, err := e.run(ctx, info.MainRoot, 0, nil, "branch", "-D", "--", branch); err == nil {
		_, _ = deleteBranchRecord(info.GitCommonDir, branch)
	}
	if hasRemote {
		e.deleteRemoteBranch(ctx, info.MainRoot, branch, remote)
	}
}

func (e *Engine) deleteRemoteBranch(ctx context.Context, mainRoot, branch, remote string) {
	if e.refExists(ctx, mainRoot, "refs/remotes/"+remote+"/"+branch) {
		_, _, _ = e.run(ctx, mainRoot, e.fetchTimeout(), nil, "push", "--delete", "--", remote, branch)
	}
}
