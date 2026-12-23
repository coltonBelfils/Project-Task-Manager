package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"ptm/internal/projpath"
)

// A worktree whose folder is missing may be deleted for good or sit on a drive that is not
// mounted. `git worktree prune` forgets all of them, with their staged changes, so ptm never
// runs it: it forgets one entry, only when that is in the way and ptm made it (PTM-967).

// missing reports whether the worktree's folder is not there, or is no checkout any more (an
// empty mount point, say).
func (wt WorktreeInfo) missing() bool {
	return !wt.Bare && !pathExists(filepath.Join(wt.Path, ".git"))
}

// clearMissing forgets wt if its folder is missing and ptm made it, and reports whether it did.
// It is an error if the missing worktree is somebody else's, or locked.
func (e *Engine) clearMissing(ctx context.Context, mainRoot string, wt WorktreeInfo) (bool, error) {
	if !wt.missing() || wt.Path == mainRoot {
		return false, nil
	}
	common, err := e.commonDir(ctx, mainRoot)
	if err != nil {
		return false, err
	}
	made, err := e.madeWorktree(common, mainRoot, wt)
	if err != nil {
		return false, err
	}
	if made && !wt.Locked {
		return true, forgetWorktree(common, wt.Path)
	}
	return false, newError(ErrBranchInUse, fmt.Sprintf("branch %q is checked out in worktree %s, whose folder is missing", wt.Branch, wt.Path),
		fmt.Sprintf("If it is on a drive that is not mounted, mount it. If it is gone for good: git -C %q worktree remove --force --force -- %q", mainRoot, wt.Path))
}

// clearMissingFor clears the missing worktrees that hold branch, or stand at path if one is
// asked for, and returns info without them.
func (e *Engine) clearMissingFor(ctx context.Context, info *RepoInfo, branch, path string) (*RepoInfo, error) {
	out := *info
	out.Worktrees = nil
	for _, wt := range info.Worktrees {
		if (branch != "" && wt.Branch == branch) || (path != "" && wt.Path == path) {
			if cleared, err := e.clearMissing(ctx, info.MainRoot, wt); err != nil {
				return nil, err
			} else if cleared {
				continue
			}
		}
		out.Worktrees = append(out.Worktrees, wt)
	}
	return &out, nil
}

// madeWorktree reports whether ptm made wt: its branch's record says so or, without a record
// (a sync worktree has none), it stands in ptm's own folder.
func (e *Engine) madeWorktree(common, mainRoot string, wt WorktreeInfo) (bool, error) {
	rec, err := loadBranchRecord(common, wt.Branch)
	if wt.Branch == "" || (err == nil && (rec == nil || projpath.Resolve(rec.WorktreePath) != wt.Path)) {
		rec, err = branchRecordForWorktree(common, wt.Path)
	}
	if err != nil {
		return false, err
	}
	if rec != nil {
		return rec.ManagedWorktree, nil
	}
	return isUnderDir(wt.Path, e.worktreeBaseDir(mainRoot, "")), nil
}

// forgetWorktree removes git's entry for the worktree at path, whose folder is missing, as
// `git worktree prune` does for all of them.
func forgetWorktree(common, path string) error {
	entries, err := os.ReadDir(filepath.Join(common, "worktrees"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		dir := filepath.Join(common, "worktrees", entry.Name())
		b, err := os.ReadFile(filepath.Join(dir, "gitdir"))
		if err != nil {
			continue
		}
		dotGit := strings.TrimRight(string(b), "\r\n")
		if !filepath.IsAbs(dotGit) {
			dotGit = filepath.Join(dir, dotGit)
		}
		if projpath.Resolve(filepath.Dir(dotGit)) == projpath.Resolve(path) && !pathExists(dotGit) && !pathExists(filepath.Join(dir, "locked")) {
			return os.RemoveAll(dir)
		}
	}
	return nil
}

func (e *Engine) commonDir(ctx context.Context, mainRoot string) (string, error) {
	out, stderr, err := e.run(ctx, mainRoot, 0, nil, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", &Error{Code: ErrGitCommand, Message: "failed to find the repository's git folder", Stderr: stderr, Err: err}
	}
	dir := strings.TrimRight(out, "\r\n")
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(mainRoot, dir)
	}
	return projpath.Resolve(dir), nil
}
