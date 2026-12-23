package git

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"ptm/internal/model"
	"ptm/internal/projpath"
)

// Hierarchical task branches (PTM-532): before a child task lands in its parent task's
// integration branch, every branch of the chain takes in its own parent, outermost
// first, so conflicts with main (or another base) show up early and in small pieces.

// syncConflict describes an ancestor branch whose sync merge stopped on conflicts. The
// merge is left in progress in WorktreePath for the agent to resolve and resume.
type syncConflict struct {
	Branch       string
	ParentBranch string
	WorktreePath string
	Temp         bool
	BaseCommit   string
	TargetCommit string
}

// syncWorktreePath is where a temporary sync worktree for branch lives. The hash keeps apart
// branches whose names look the same as a folder name.
func (e *Engine) syncWorktreePath(info *RepoInfo, branch string) string {
	sum := sha256.Sum256([]byte(branch))
	return filepath.Join(e.worktreeBaseDir(info.MainRoot, ""), "sync-"+sanitizePrefix(branch)+"-"+hex.EncodeToString(sum[:6]))
}

// syncAncestorChain brings each ancestor branch (outermost first) up to date with its
// parent branch. It stops at the first conflict.
func (e *Engine) syncAncestorChain(ctx context.Context, info *RepoInfo, ancestors []model.BranchAncestor, base, remote string, hasRemote bool, env []string) ([]AncestorBranchResult, *syncConflict, error) {
	chain, err := e.ensureAncestorBranches(ctx, info, ancestors, base, remote)
	if err != nil {
		return nil, nil, err
	}
	for _, a := range chain {
		conflict, err := e.syncBranch(ctx, info, a.Branch, a.ParentBranch, remote, hasRemote, env)
		if err != nil || conflict != nil {
			return chain, conflict, err
		}
	}
	return chain, nil, nil
}

// syncBranch merges parent into branch: nothing when branch already contains it, a
// fast-forward when branch has no commits of its own, else a merge commit made in the
// worktree that has branch checked out (if clean) or a temporary one.
func (e *Engine) syncBranch(ctx context.Context, info *RepoInfo, branch, parent, remote string, hasRemote bool, env []string) (*syncConflict, error) {
	_, parentSHA, err := e.resolveTargetParent(ctx, info.MainRoot, parent, remote, hasRemote)
	if err != nil {
		return nil, err
	}
	_, branchSHA, err := e.resolveTargetParent(ctx, info.MainRoot, branch, remote, hasRemote)
	if err != nil {
		return nil, err
	}
	// Local first catches up with the remote copy, if that is ahead.
	if local, lErr := e.revParseCommit(ctx, info.MainRoot, "refs/heads/"+branch); lErr != nil || local != branchSHA {
		if err := e.fastForwardParent(ctx, info.MainRoot, branch, branchSHA); err != nil {
			return nil, err
		}
	}
	if e.isAncestor(ctx, info.MainRoot, parentSHA, branchSHA) {
		return nil, nil
	}

	if e.isAncestor(ctx, info.MainRoot, branchSHA, parentSHA) {
		if err := e.ensureParentCheckoutClean(ctx, info.MainRoot, branch); err != nil {
			return nil, err
		}
		if err := e.fastForwardParent(ctx, info.MainRoot, branch, parentSHA); err != nil {
			return nil, err
		}
		return nil, e.pushSyncedBranch(ctx, info.MainRoot, branch, remote, hasRemote)
	}

	dir, temp, err := e.syncCheckout(ctx, info, branch)
	if err != nil {
		return nil, err
	}
	baseSHA := ""
	if out, _, err := e.run(ctx, dir, 0, nil, "merge-base", "HEAD", parentSHA); err == nil {
		baseSHA = strings.TrimSpace(out)
	}
	msg := fmt.Sprintf("Merge branch '%s' into %s", parent, branch)
	if _, stderr, mErr := e.run(ctx, dir, 0, env, mergeArgs(msg, parentSHA)...); mErr != nil {
		if ranOutOfTime(mErr) {
			e.abortMerge(ctx, dir)
			ctx = context.WithoutCancel(ctx) // to clean up below
		}
		if st, stErr := e.Status(ctx, dir); stErr == nil && (st.MergeInProgress || len(st.Conflicted) > 0) {
			return &syncConflict{Branch: branch, ParentBranch: parent, WorktreePath: dir, Temp: temp, BaseCommit: baseSHA, TargetCommit: parentSHA}, nil
		}
		if temp {
			e.removeSyncWorktree(ctx, info.MainRoot, dir)
		}
		return nil, &Error{Code: ErrGitCommand, Message: fmt.Sprintf("git merge %s into %s failed", parent, branch), Stderr: stderr, Err: mErr}
	}
	if temp {
		e.removeSyncWorktree(ctx, info.MainRoot, dir)
	}
	return nil, e.pushSyncedBranch(ctx, info.MainRoot, branch, remote, hasRemote)
}

// syncCheckout returns a clean checkout of branch to merge in: its own worktree if one
// has it, else a new temporary worktree.
func (e *Engine) syncCheckout(ctx context.Context, info *RepoInfo, branch string) (dir string, temp bool, err error) {
	worktrees, err := e.listWorktrees(ctx, info.MainRoot)
	if err != nil {
		return "", false, err
	}
	for _, wt := range worktrees {
		if wt.Bare || wt.Branch != branch {
			continue
		}
		if cleared, err := e.clearMissing(ctx, info.MainRoot, wt); err != nil {
			return "", false, err
		} else if cleared {
			continue
		}
		if err := e.ensureParentCheckoutClean(ctx, info.MainRoot, branch); err != nil {
			return "", false, err
		}
		return wt.Path, false, nil
	}
	dir = e.syncWorktreePath(info, branch)
	if pathExists(dir) {
		if err := e.checkSyncPathFree(ctx, worktrees, dir); err != nil {
			return "", false, err
		}
		e.removeSyncWorktree(ctx, info.MainRoot, dir)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", false, err
	}
	if _, stderr, err := e.run(ctx, info.MainRoot, 0, nil, "worktree", "add", "--", dir, branch); err != nil {
		return "", false, &Error{Code: ErrGitCommand, Message: fmt.Sprintf("failed to create a sync worktree for %q", branch), Stderr: stderr, Err: err}
	}
	return projpath.Resolve(dir), true, nil
}

// checkSyncPathFree refuses to replace what is at dir if somebody may be using it: a worktree
// of this repository (one of the branch to sync would have been used instead), or another
// checkout with a merge in progress.
func (e *Engine) checkSyncPathFree(ctx context.Context, worktrees []WorktreeInfo, dir string) error {
	hint := "finish the work there, then remove it with git worktree remove"
	canon := projpath.Resolve(dir)
	for _, wt := range worktrees {
		if wt.Path == canon {
			return newError(ErrWorktreeMismatch, fmt.Sprintf("%s, where the branch would be synced, is a worktree of %s", dir, cmp.Or(wt.Branch, "a detached commit")), hint)
		}
	}
	if st, err := e.Status(ctx, dir); err == nil && st.Root == canon && st.MergeInProgress {
		return newError(ErrMergeInProgress, fmt.Sprintf("a merge is in progress in %s, where the branch would be synced", dir), hint)
	}
	return nil
}

func (e *Engine) removeSyncWorktree(ctx context.Context, mainRoot, dir string) {
	if _, stderr, err := e.run(ctx, mainRoot, 0, nil, "worktree", "remove", "--force", "--", dir); err != nil {
		if strings.Contains(stderr, "locked") {
			return // somebody asked git to keep it
		}
		_ = os.RemoveAll(dir)
		if common, err := e.commonDir(ctx, mainRoot); err == nil {
			_ = forgetWorktree(common, projpath.Resolve(dir))
		}
	}
}

func (e *Engine) pushSyncedBranch(ctx context.Context, mainRoot, branch, remote string, hasRemote bool) error {
	if !hasRemote {
		return nil
	}
	refspec := "refs/heads/" + branch + ":refs/heads/" + branch
	if _, stderr, err := e.run(ctx, mainRoot, e.fetchTimeout(), nil, "push", "--", remote, refspec); err != nil {
		code := ErrRemoteFailed
		if isPushNonFastForward(stderr) {
			code = ErrPushRejected
		}
		return &Error{Code: code, Message: fmt.Sprintf("git push of synced %s to %s failed", branch, remote), Stderr: stderr, Err: err}
	}
	return nil
}

func (e *Engine) isAncestor(ctx context.Context, dir, ancestor, descendant string) bool {
	_, _, err := e.run(ctx, dir, 0, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

// publishSync pushes the ancestor branch whose sync in ms.SyncWorktree is now committed, and
// removes that worktree if it was temporary.
func (e *Engine) publishSync(ctx context.Context, info *RepoInfo, ms *MergeState) error {
	hasRemote, err := e.checkRemoteConfigured(ctx, info.MainRoot, ms.Remote, false)
	if err != nil {
		return err
	}
	if err := e.pushSyncedBranch(ctx, info.MainRoot, ms.SyncBranch, ms.Remote, hasRemote); err != nil {
		return err
	}
	if ms.SyncTemp {
		e.removeSyncWorktree(ctx, info.MainRoot, ms.SyncWorktree)
	}
	return nil
}

// abortSyncConflict abandons a paused sync merge.
func (e *Engine) abortSyncConflict(ctx context.Context, info *RepoInfo, ms *MergeState) error {
	if st, err := e.Status(ctx, ms.SyncWorktree); err == nil && st.MergeInProgress {
		if _, stderr, err := e.run(ctx, ms.SyncWorktree, 0, nil, "merge", "--abort"); err != nil {
			return &Error{Code: ErrGitCommand, Message: "git merge --abort failed in " + ms.SyncWorktree, Stderr: stderr, Err: err}
		}
	}
	if ms.SyncTemp {
		e.removeSyncWorktree(ctx, info.MainRoot, ms.SyncWorktree)
	}
	return nil
}

// stageResolved stages conflicted paths that were resolved (git add) or deleted (git rm).
func (e *Engine) stageResolved(ctx context.Context, dir string, conflicted []string) error {
	var toAdd, toRemove []string
	for _, rel := range conflicted {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if _, err := os.Lstat(full); err == nil { // a link may point nowhere
			toAdd = append(toAdd, rel)
		} else if os.IsNotExist(err) {
			toRemove = append(toRemove, rel)
		} else {
			return err
		}
	}
	if len(toAdd) > 0 {
		findings, err := e.checkMergedSecrets(ctx, dir, toAdd)
		if err != nil {
			return err
		}
		if len(findings) > 0 {
			return &Error{Code: ErrSecretDetected, Message: formatSecretMessage(findings), Hint: "remove the secret before resuming merge; if the line only holds a made-up test value, say so in a comment on it: " + allowSecretMarker, Findings: findings}
		}
		if _, stderr, err := e.run(ctx, dir, 0, nil, append([]string{"add", "--"}, literalPaths(toAdd...)...)...); err != nil {
			return &Error{Code: ErrGitCommand, Message: "failed to stage resolved conflict files", Stderr: stderr, Err: err}
		}
	}
	if len(toRemove) > 0 {
		if _, stderr, err := e.run(ctx, dir, 0, nil, append([]string{"rm", "--"}, literalPaths(toRemove...)...)...); err != nil {
			return &Error{Code: ErrGitCommand, Message: "failed to stage deleted conflict files", Stderr: stderr, Err: err}
		}
	}
	if st, err := e.Status(ctx, dir); err == nil && len(st.Conflicted) > 0 {
		return newError(ErrConflict, fmt.Sprintf("unresolved conflicts remain in %s", strings.Join(st.Conflicted, ", ")), "")
	}
	return nil
}
