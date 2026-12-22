package git

import (
	"context"
	"fmt"
	"strings"

	"ptm/internal/model"
)

// EnsureAncestorBranches makes sure every parent task's integration branch in ancestors
// (nearest first) exists, from the outermost down. A missing branch is created (branch
// only, no worktree) from its own parent branch: the next ancestor out, or for the
// outermost one base, its recorded parent, or the main checkout's branch. An existing
// branch is never moved; one without a BranchRecord gets one. It returns the chain
// outermost first.
func (e *Engine) EnsureAncestorBranches(ctx context.Context, repoDir string, ancestors []model.BranchAncestor, base, remote string) ([]AncestorBranchResult, error) {
	if len(ancestors) == 0 {
		return nil, nil
	}
	ctx, unlock, err := e.lockRepo(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	info, err := e.InspectRepo(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	return e.ensureAncestorBranches(ctx, info, ancestors, base, remote)
}

func (e *Engine) ensureAncestorBranches(ctx context.Context, info *RepoInfo, ancestors []model.BranchAncestor, base, remote string) ([]AncestorBranchResult, error) {
	if strings.TrimSpace(remote) == "" {
		remote = "origin"
	}
	var out []AncestorBranchResult
	for i := len(ancestors) - 1; i >= 0; i-- {
		a := ancestors[i]
		branch := strings.TrimSpace(a.Branch)
		if branch == "" {
			return nil, newError(ErrValidation, fmt.Sprintf("ancestor %s has no branch name", a.TaskKey), "")
		}
		if err := e.validateBranch(ctx, info.MainRoot, branch); err != nil {
			return nil, err
		}
		rec, err := loadBranchRecord(info.GitCommonDir, branch)
		if err != nil {
			return nil, err
		}
		rec = recordForTask(rec, a.TaskKey, a.TaskCreatedAt)

		parent := ""
		if i+1 < len(ancestors) {
			parent = strings.TrimSpace(ancestors[i+1].Branch)
		} else if b := strings.TrimSpace(base); b != "" {
			parent = b
		}
		if rec != nil && rec.ParentBranch != "" && rec.ParentBranch != branch && i+1 == len(ancestors) && strings.TrimSpace(base) == "" {
			parent = rec.ParentBranch // the outermost ancestor keeps where it was cut from
		}
		if parent == "" {
			parent = mainWorktreeBranch(info)
			if parent == "" && !info.Detached {
				parent = info.Branch
			}
		}
		if parent == "" {
			return nil, newError(ErrDetachedHead, fmt.Sprintf("cannot determine the parent branch of %q", branch), "pass parent_branch explicitly")
		}
		if parent == branch {
			return nil, newError(ErrInvalidRef, fmt.Sprintf("task branch %q cannot equal its parent branch", branch), "")
		}

		if err := e.clearLeftover(ctx, info, branch, a.TaskKey, a.TaskCreatedAt, parent, remote, false); err != nil {
			return nil, err
		}

		res := AncestorBranchResult{TaskKey: a.TaskKey, Branch: branch, ParentBranch: parent}
		localRef := "refs/heads/" + branch
		remoteRef := "refs/remotes/" + remote + "/" + branch
		switch {
		case e.refExists(ctx, info.MainRoot, localRef):
			// Never move an existing branch.
		case e.refExists(ctx, info.MainRoot, remoteRef):
			if _, stderr, err := e.run(ctx, info.MainRoot, 0, nil, "branch", "--", branch, remoteRef); err != nil {
				return nil, &Error{Code: ErrGitCommand, Message: fmt.Sprintf("failed to create branch %q from %s", branch, remoteRef), Stderr: stderr, Err: err}
			}
			res.Created = true
		default:
			startRef, err := e.resolveStartPoint(ctx, info.MainRoot, parent, remote, "")
			if err != nil {
				return nil, err
			}
			if _, stderr, err := e.run(ctx, info.MainRoot, 0, nil, "branch", "--", branch, startRef); err != nil {
				return nil, &Error{Code: ErrGitCommand, Message: fmt.Sprintf("failed to create integration branch %q from %s", branch, startRef), Stderr: stderr, Err: err}
			}
			res.Created = true
		}

		if rec == nil || rec.ParentBranch != parent || (rec.TaskCreatedAt == "" && a.TaskCreatedAt != "") {
			nr := BranchRecord{TaskKey: a.TaskKey, TaskCreatedAt: a.TaskCreatedAt, Branch: branch, ParentBranch: parent, Remote: remote}
			if rec != nil {
				nr.CreatedAt, nr.WorktreePath, nr.ManagedWorktree = rec.CreatedAt, rec.WorktreePath, rec.ManagedWorktree
				if nr.TaskKey == "" {
					nr.TaskKey = rec.TaskKey
				}
				if nr.TaskCreatedAt == "" {
					nr.TaskCreatedAt = rec.TaskCreatedAt
				}
			}
			if tip, err := e.revParseCommit(ctx, info.MainRoot, localRef); err == nil {
				nr.BaseCommit = tip
				for _, ref := range []string{"refs/heads/" + parent, "refs/remotes/" + remote + "/" + parent} {
					if !e.refExists(ctx, info.MainRoot, ref) {
						continue
					}
					if mb, _, err := e.run(ctx, info.MainRoot, 0, nil, "merge-base", ref, localRef); err == nil && strings.TrimSpace(mb) != "" {
						nr.BaseCommit = strings.TrimSpace(mb)
						break
					}
				}
			}
			if err := saveBranchRecord(info.GitCommonDir, nr); err != nil {
				return nil, err
			}
		}
		out = append(out, res)
	}
	return out, nil
}
