package git

import (
	"context"
	"fmt"
	"strings"
)

// TeardownOptions configures Engine.Teardown.
type TeardownOptions struct {
	RepoDir         string
	Branch          string
	WorktreePath    string
	KeepBranch      bool
	Force           bool
	RemoveUnmanaged bool
}

// TeardownResult summarizes what Engine.Teardown removed or skipped.
type TeardownResult struct {
	MainRoot         string `json:"main_root"`
	WorktreePath     string `json:"worktree_path,omitempty"`
	Branch           string `json:"branch,omitempty"`
	ParentBranch     string `json:"parent_branch,omitempty"`
	WorktreeRemoved  bool   `json:"worktree_removed,omitempty"`
	BranchDeleted    bool   `json:"branch_deleted,omitempty"`
	RecordRemoved    bool   `json:"record_removed,omitempty"`
	UnmanagedSkipped bool   `json:"unmanaged_skipped,omitempty"`
}

// teardownTarget is the worktree and branch Teardown works on, filled in from whichever of
// them the caller gave, the branch record, and the registered worktrees.
type teardownTarget struct {
	info         *RepoInfo
	branch       string
	wtPath       string
	rec          *BranchRecord
	matchedWt    *WorktreeInfo
	parentBranch string
	remote       string
}

// resolveTeardownTarget inspects the repository and works out the branch, worktree path and
// branch record to tear down.
func (e *Engine) resolveTeardownTarget(ctx context.Context, opts TeardownOptions) (*teardownTarget, error) {
	inspectDir := strings.TrimSpace(opts.RepoDir)
	if inspectDir == "" {
		inspectDir = strings.TrimSpace(opts.WorktreePath)
	}
	if inspectDir == "" {
		return nil, newError(ErrValidation, "repo_dir or worktree_path is required", "")
	}

	info, err := e.InspectRepo(ctx, inspectDir)
	if err != nil {
		return nil, err
	}
	t := &teardownTarget{info: info, branch: strings.TrimSpace(opts.Branch), wtPath: canonicalPath(opts.WorktreePath), remote: "origin"}
	if t.branch == "" && t.wtPath == "" {
		if !info.IsLinkedWorktree {
			return nil, newError(ErrValidation, "branch or worktree_path is required when RepoDir is the main checkout", "")
		}
		t.wtPath = info.CheckoutRoot
	}

	if t.branch != "" {
		if t.rec, err = loadBranchRecord(info.GitCommonDir, t.branch); err != nil {
			return nil, err
		}
	}
	if t.rec == nil && t.wtPath != "" {
		if t.rec, err = branchRecordForWorktree(info.GitCommonDir, t.wtPath); err != nil {
			return nil, err
		}
	}
	t.matchedWt = matchTeardownWorktree(info.Worktrees, t.wtPath, t.branch)

	if t.wtPath == "" {
		switch {
		case t.matchedWt != nil: // where the branch is now, which the record may not know
			t.wtPath = t.matchedWt.Path
		case t.rec != nil && t.rec.WorktreePath != "":
			t.wtPath = canonicalPath(t.rec.WorktreePath)
		}
	}
	if t.branch == "" {
		switch {
		case t.rec != nil && t.rec.Branch != "":
			t.branch = t.rec.Branch
		case t.matchedWt != nil && t.matchedWt.Branch != "":
			t.branch = t.matchedWt.Branch
		}
	}
	if t.rec == nil && t.branch != "" {
		if t.rec, err = loadBranchRecord(info.GitCommonDir, t.branch); err != nil {
			return nil, err
		}
	}

	if t.wtPath == info.MainRoot {
		return nil, newError(ErrWorktreeMismatch, fmt.Sprintf("refusing to remove main repository checkout %s", info.MainRoot), "")
	}
	if t.rec != nil {
		t.parentBranch = t.rec.ParentBranch
		if r := strings.TrimSpace(t.rec.Remote); r != "" {
			t.remote = r
		}
	}
	return t, nil
}

// branchRecordForWorktree returns the branch record whose worktree is wtPath, if any.
func branchRecordForWorktree(gitCommonDir, wtPath string) (*BranchRecord, error) {
	records, err := listBranchRecordsFromDir(gitCommonDir)
	if err != nil {
		return nil, err
	}
	for i := range records {
		if records[i].WorktreePath != "" && canonicalPath(records[i].WorktreePath) == wtPath {
			r := records[i]
			return &r, nil
		}
	}
	return nil, nil
}

// matchTeardownWorktree finds the registered worktree at wtPath or, with no path, the one
// that has branch checked out.
func matchTeardownWorktree(worktrees []WorktreeInfo, wtPath, branch string) *WorktreeInfo {
	for i := range worktrees {
		wt := &worktrees[i]
		if wt.Bare {
			continue
		}
		if wtPath != "" && wt.Path == wtPath {
			return wt
		}
		if wtPath == "" && branch != "" && wt.Branch == branch {
			return wt
		}
	}
	return nil
}

// registered reports whether git knows the target's worktree.
func (t *teardownTarget) registered() bool {
	if t.matchedWt != nil {
		return true
	}
	if t.wtPath == "" {
		return false
	}
	for i := range t.info.Worktrees {
		if t.info.Worktrees[i].Path == t.wtPath {
			return true
		}
	}
	return false
}

// checkTeardownSafe refuses, unless Force, to drop uncommitted changes or an unmerged branch,
// and always refuses to delete the parent branch.
func (e *Engine) checkTeardownSafe(ctx context.Context, t *teardownTarget, wtRegistered bool, opts TeardownOptions) error {
	if !opts.Force && wtRegistered && t.wtPath != "" && pathExists(t.wtPath) {
		wtSt, err := e.Status(ctx, t.wtPath)
		if err != nil {
			return err
		}
		if wtSt.Dirty {
			return newError(ErrWorktreeDirty, fmt.Sprintf("worktree %s has uncommitted changes", t.wtPath), "commit or discard changes, or pass Force=true")
		}
	}
	if opts.KeepBranch || t.branch == "" {
		return nil
	}
	mainRoot := t.info.MainRoot
	if err := e.validateBranch(ctx, mainRoot, t.branch); err != nil {
		return err
	}
	if !e.refExists(ctx, mainRoot, "refs/heads/"+t.branch) {
		return nil
	}
	if t.parentBranch != "" && t.branch == t.parentBranch {
		return newError(ErrInvalidRef, fmt.Sprintf("refusing to delete parent branch %q", t.branch), "")
	}
	if !opts.Force && !e.isBranchMerged(ctx, mainRoot, t.branch, t.parentBranch, t.remote) {
		return newError(ErrUnmergedBranch, fmt.Sprintf("branch %q is not fully merged", t.branch), "merge the branch first or pass Force=true")
	}
	return nil
}

// removeTeardownWorktree removes the target's worktree and prunes git's worktree metadata.
func (e *Engine) removeTeardownWorktree(ctx context.Context, t *teardownTarget, wtRegistered, force bool) (bool, error) {
	if t.wtPath == "" {
		return false, nil
	}
	mainRoot := t.info.MainRoot
	removed := false
	if wtRegistered && pathExists(t.wtPath) {
		args := []string{"worktree", "remove"}
		if force {
			args = append(args, "--force")
		}
		args = append(args, "--", t.wtPath)
		if _, stderr, err := e.run(ctx, mainRoot, 0, nil, args...); err != nil {
			return false, &Error{
				Code:    ErrGitCommand,
				Message: fmt.Sprintf("failed to remove worktree %s", t.wtPath),
				Stderr:  stderr,
				Err:     err,
			}
		}
		removed = true
	}
	if wtRegistered || removed {
		if _, stderr, err := e.run(ctx, mainRoot, 0, nil, "worktree", "prune"); err != nil {
			return removed, &Error{
				Code:    ErrGitCommand,
				Message: "failed to prune worktrees",
				Stderr:  stderr,
				Err:     err,
			}
		}
	}
	return removed, nil
}

// deleteTeardownBranch deletes branch unless a worktree still has it checked out.
func (e *Engine) deleteTeardownBranch(ctx context.Context, mainRoot, branch string) (bool, error) {
	if !e.refExists(ctx, mainRoot, "refs/heads/"+branch) {
		return false, nil
	}
	wtOut, stderr, err := e.run(ctx, mainRoot, 0, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return false, &Error{
			Code:    ErrGitCommand,
			Message: "failed to verify worktrees before branch deletion",
			Stderr:  stderr,
			Err:     err,
		}
	}
	for _, wt := range parseWorktreeList(wtOut) {
		if wt.Branch == branch {
			return false, newError(ErrBranchInUse, fmt.Sprintf("branch %q is still checked out in worktree %s", branch, wt.Path), "")
		}
	}
	if _, stderr, err := e.run(ctx, mainRoot, 0, nil, "branch", "-D", "--", branch); err != nil {
		return false, &Error{
			Code:    ErrGitCommand,
			Message: fmt.Sprintf("failed to delete branch %q", branch),
			Stderr:  stderr,
			Err:     err,
		}
	}
	return true, nil
}

// Teardown cleanly removes a task worktree, prunes stale metadata, deletes the
// merged branch (unless KeepBranch is set), and removes its BranchRecord.
// Worktrees ptm did not make (such as T3's) are left intact, with their branch and its
// record, unless RemoveUnmanaged is true.
func (e *Engine) Teardown(ctx context.Context, opts TeardownOptions) (*TeardownResult, error) {
	t, err := e.resolveTeardownTarget(ctx, opts)
	if err != nil {
		return nil, err
	}
	res := &TeardownResult{
		MainRoot:     t.info.MainRoot,
		WorktreePath: t.wtPath,
		Branch:       t.branch,
		ParentBranch: t.parentBranch,
	}

	wtRegistered := t.registered()
	if !opts.RemoveUnmanaged && !e.mayRemove(t, wtRegistered) {
		// Keep the record: without it the next merge from here would not know its parent branch
		// and would land in the main checkout's branch (PTM-953).
		if t.rec != nil && t.rec.Branch == t.branch {
			rec := *t.rec
			rec.WorktreePath, rec.ManagedWorktree, rec.Released, rec.BaseCommit = t.wtPath, false, true, ""
			if err := saveBranchRecord(t.info.GitCommonDir, rec); err != nil {
				return nil, err
			}
		}
		res.UnmanagedSkipped = true
		return res, nil
	}

	if err := e.checkTeardownSafe(ctx, t, wtRegistered, opts); err != nil {
		return nil, err
	}
	if res.WorktreeRemoved, err = e.removeTeardownWorktree(ctx, t, wtRegistered, opts.Force); err != nil {
		return nil, err
	}
	if !opts.KeepBranch && t.branch != "" {
		if res.BranchDeleted, err = e.deleteTeardownBranch(ctx, t.info.MainRoot, t.branch); err != nil {
			return nil, err
		}
	}
	if res.RecordRemoved, err = deleteBranchRecord(t.info.GitCommonDir, t.branch); err != nil {
		return nil, err
	}
	return res, nil
}

// mayRemove reports whether the target's worktree is ptm's to remove: its record says ptm made
// it, or it has no record but is in ptm's own worktree folder. With no worktree left, only a
// record of someone else's worktree stands in the way of deleting the branch.
func (e *Engine) mayRemove(t *teardownTarget, wtRegistered bool) bool {
	if !wtRegistered || !pathExists(t.wtPath) {
		return t.rec == nil || t.rec.ManagedWorktree
	}
	if t.rec == nil {
		return isUnderDir(t.wtPath, e.worktreeBaseDir(t.info.MainRoot, ""))
	}
	return t.rec.managesWorktree(t.wtPath)
}

func (e *Engine) isBranchMerged(ctx context.Context, mainRoot, branch, parentBranch, remote string) bool {
	branchRef := "refs/heads/" + branch
	var targets []string
	if parentBranch != "" {
		if ref := "refs/heads/" + parentBranch; e.refExists(ctx, mainRoot, ref) {
			targets = append(targets, ref)
		}
		if remote != "" {
			if ref := "refs/remotes/" + remote + "/" + parentBranch; e.refExists(ctx, mainRoot, ref) {
				targets = append(targets, ref)
			}
		}
	}
	if len(targets) == 0 {
		targets = append(targets, "HEAD")
	}
	for _, target := range targets {
		if _, _, err := e.run(ctx, mainRoot, 0, nil, "merge-base", "--is-ancestor", branchRef, target); err == nil {
			return true
		}
	}
	return false
}
