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

// Teardown cleanly removes a task worktree, prunes stale metadata, deletes the
// merged branch (unless KeepBranch is set), and removes its BranchRecord.
// Pre-existing unmanaged worktrees (such as T3-bound worktrees) are left intact
// unless RemoveUnmanaged is true.
func (e *Engine) Teardown(ctx context.Context, opts TeardownOptions) (*TeardownResult, error) {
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

	branch := strings.TrimSpace(opts.Branch)
	wtPath := canonicalPath(opts.WorktreePath)
	if branch == "" && wtPath == "" {
		if !info.IsLinkedWorktree {
			return nil, newError(ErrValidation, "branch or worktree_path is required when RepoDir is the main checkout", "")
		}
		wtPath = info.CheckoutRoot
	}

	var rec *BranchRecord
	if branch != "" {
		rec, err = loadBranchRecord(info.GitCommonDir, branch)
		if err != nil {
			return nil, err
		}
	}
	if rec == nil && wtPath != "" {
		records, err := listBranchRecordsFromDir(info.GitCommonDir)
		if err != nil {
			return nil, err
		}
		for i := range records {
			if records[i].WorktreePath != "" && canonicalPath(records[i].WorktreePath) == wtPath {
				r := records[i]
				rec = &r
				break
			}
		}
	}

	var matchedWt *WorktreeInfo
	for i := range info.Worktrees {
		wt := &info.Worktrees[i]
		if wt.Bare {
			continue
		}
		if wtPath != "" && wt.Path == wtPath {
			matchedWt = wt
			break
		}
		if wtPath == "" && branch != "" && wt.Branch == branch {
			matchedWt = wt
			break
		}
	}

	if wtPath == "" {
		switch {
		case rec != nil && rec.WorktreePath != "":
			wtPath = canonicalPath(rec.WorktreePath)
		case matchedWt != nil:
			wtPath = matchedWt.Path
		}
	}
	if branch == "" {
		switch {
		case rec != nil && rec.Branch != "":
			branch = rec.Branch
		case matchedWt != nil && matchedWt.Branch != "":
			branch = matchedWt.Branch
		}
	}
	if rec == nil && branch != "" {
		rec, err = loadBranchRecord(info.GitCommonDir, branch)
		if err != nil {
			return nil, err
		}
	}

	if wtPath == info.MainRoot {
		return nil, newError(ErrWorktreeMismatch, fmt.Sprintf("refusing to remove main repository checkout %s", info.MainRoot), "")
	}

	parentBranch := ""
	remote := "origin"
	if rec != nil {
		parentBranch = rec.ParentBranch
		if strings.TrimSpace(rec.Remote) != "" {
			remote = strings.TrimSpace(rec.Remote)
		}
	}

	if rec != nil && !rec.ManagedWorktree && !opts.RemoveUnmanaged {
		removed, err := deleteBranchRecord(info.GitCommonDir, branch)
		if err != nil {
			return nil, err
		}
		return &TeardownResult{
			MainRoot:         info.MainRoot,
			WorktreePath:     wtPath,
			Branch:           branch,
			ParentBranch:     parentBranch,
			RecordRemoved:    removed,
			UnmanagedSkipped: true,
		}, nil
	}

	wtRegistered := matchedWt != nil
	if !wtRegistered && wtPath != "" {
		for i := range info.Worktrees {
			if info.Worktrees[i].Path == wtPath {
				wtRegistered = true
				break
			}
		}
	}
	if !opts.Force && wtRegistered && wtPath != "" && pathExists(wtPath) {
		wtSt, err := e.Status(ctx, wtPath)
		if err != nil {
			return nil, err
		}
		if wtSt.Dirty {
			return nil, newError(ErrWorktreeDirty, fmt.Sprintf("worktree %s has uncommitted changes", wtPath), "commit or discard changes, or pass Force=true")
		}
	}

	if !opts.KeepBranch && branch != "" {
		if err := e.validateBranch(ctx, info.MainRoot, branch); err != nil {
			return nil, err
		}
		if e.refExists(ctx, info.MainRoot, "refs/heads/"+branch) {
			if parentBranch != "" && branch == parentBranch {
				return nil, newError(ErrInvalidRef, fmt.Sprintf("refusing to delete parent branch %q", branch), "")
			}
			if !opts.Force && !e.isBranchMerged(ctx, info.MainRoot, branch, parentBranch, remote) {
				return nil, newError(ErrUnmergedBranch, fmt.Sprintf("branch %q is not fully merged", branch), "merge the branch first or pass Force=true")
			}
		}
	}

	worktreeRemoved := false
	if wtPath != "" {
		if wtRegistered && pathExists(wtPath) {
			args := []string{"worktree", "remove"}
			if opts.Force {
				args = append(args, "--force")
			}
			args = append(args, "--", wtPath)
			if _, stderr, err := e.run(ctx, info.MainRoot, 0, nil, args...); err != nil {
				return nil, &Error{
					Code:    ErrGitCommand,
					Message: fmt.Sprintf("failed to remove worktree %s", wtPath),
					Stderr:  stderr,
					Err:     err,
				}
			}
			worktreeRemoved = true
		}
		if wtRegistered || worktreeRemoved {
			if _, stderr, err := e.run(ctx, info.MainRoot, 0, nil, "worktree", "prune"); err != nil {
				return nil, &Error{
					Code:    ErrGitCommand,
					Message: "failed to prune worktrees",
					Stderr:  stderr,
					Err:     err,
				}
			}
		}
	}

	branchDeleted := false
	if !opts.KeepBranch && branch != "" {
		if e.refExists(ctx, info.MainRoot, "refs/heads/"+branch) {
			wtOut, stderr, err := e.run(ctx, info.MainRoot, 0, nil, "worktree", "list", "--porcelain")
			if err != nil {
				return nil, &Error{
					Code:    ErrGitCommand,
					Message: "failed to verify worktrees before branch deletion",
					Stderr:  stderr,
					Err:     err,
				}
			}
			for _, wt := range parseWorktreeList(wtOut) {
				if wt.Branch == branch {
					return nil, newError(ErrBranchInUse, fmt.Sprintf("branch %q is still checked out in worktree %s", branch, wt.Path), "")
				}
			}
			if _, stderr, err := e.run(ctx, info.MainRoot, 0, nil, "branch", "-D", "--", branch); err != nil {
				return nil, &Error{
					Code:    ErrGitCommand,
					Message: fmt.Sprintf("failed to delete branch %q", branch),
					Stderr:  stderr,
					Err:     err,
				}
			}
			branchDeleted = true
		}
	}

	recordRemoved, err := deleteBranchRecord(info.GitCommonDir, branch)
	if err != nil {
		return nil, err
	}

	return &TeardownResult{
		MainRoot:        info.MainRoot,
		WorktreePath:    wtPath,
		Branch:          branch,
		ParentBranch:    parentBranch,
		WorktreeRemoved: worktreeRemoved,
		BranchDeleted:   branchDeleted,
		RecordRemoved:   recordRemoved,
	}, nil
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
