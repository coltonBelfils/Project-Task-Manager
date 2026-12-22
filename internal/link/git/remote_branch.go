package git

import (
	"context"
	"fmt"
	"strings"
)

// A task can move between machines, so its branch may exist on the remote with commits this
// repository's own branch lacks, or only there (PTM-914).

// remoteSync is what bringing in a task branch's remote copy did: from is the copy commits
// came from ("origin/ptm-7"), warning says why commits on it were left out.
type remoteSync struct{ from, warning string }

func (s remoteSync) report(res *WorktreeResult, err error) (*WorktreeResult, error) {
	if err == nil {
		res.ReusedRemote, res.Warning = s.from, s.warning
	}
	return res, err
}

// remoteOnlyRef returns the remote-tracking ref of a task branch that exists only on the
// remote and holds commits parentBranch lacks, else "". A copy that has landed in the parent
// holds nothing to go on with, so the branch starts from the parent instead.
func (e *Engine) remoteOnlyRef(ctx context.Context, dir, branch, parentBranch, remote string) string {
	ref := "refs/remotes/" + remote + "/" + branch
	if e.refExists(ctx, dir, "refs/heads/"+branch) || !e.refExists(ctx, dir, ref) || e.landedIn(ctx, dir, ref, parentBranch, remote) {
		return ""
	}
	return ref
}

func (e *Engine) landedIn(ctx context.Context, dir, ref, parentBranch, remote string) bool {
	if parentBranch = strings.TrimSpace(parentBranch); parentBranch == "" {
		return false
	}
	for _, parent := range []string{"refs/heads/" + parentBranch, "refs/remotes/" + remote + "/" + parentBranch} {
		if e.refExists(ctx, dir, parent) && e.isAncestor(ctx, dir, ref, parent) {
			return true
		}
	}
	return false
}

// syncRemoteBranch brings the local task branch up to its remote copy: it creates a missing
// one, tracking the copy, and with move fast-forwards one that is behind, in its worktree if
// it has one. It never discards or merges anything; what it cannot bring in it reports.
func (e *Engine) syncRemoteBranch(ctx context.Context, info *RepoInfo, branch, parentBranch, remote string, move bool) (remoteSync, error) {
	dir, name := info.MainRoot, remote+"/"+branch
	localRef, remoteRef := "refs/heads/"+branch, "refs/remotes/"+name
	if !e.refExists(ctx, dir, remoteRef) {
		return remoteSync{}, nil
	}
	if !e.refExists(ctx, dir, localRef) {
		if e.remoteOnlyRef(ctx, dir, branch, parentBranch, remote) == "" {
			return remoteSync{}, nil
		}
		if _, stderr, err := e.run(ctx, dir, 0, nil, "branch", "--track", "--", branch, remoteRef); err != nil {
			return remoteSync{}, &Error{Code: ErrGitCommand, Message: fmt.Sprintf("failed to create branch %q from %s", branch, name), Stderr: stderr, Err: err}
		}
		return remoteSync{from: name}, nil
	}
	if e.isAncestor(ctx, dir, remoteRef, localRef) {
		return remoteSync{}, nil
	}
	missing := e.countCommits(ctx, dir, localRef, remoteRef)
	if !e.isAncestor(ctx, dir, localRef, remoteRef) {
		if e.landedIn(ctx, dir, remoteRef, parentBranch, remote) {
			return remoteSync{}, nil // merging the parent branch brings those in
		}
		return remoteSync{warning: fmt.Sprintf("%s and %s have diverged: %s has %s this branch lacks. Look at them (git log %s..%s) and merge them before you go on.",
			branch, name, name, missing, branch, name)}, nil
	}
	why := ""
	if move {
		sha, err := e.revParseCommit(ctx, dir, remoteRef)
		if err != nil {
			return remoteSync{}, err
		}
		if err = e.fastForwardParent(ctx, dir, branch, sha); err == nil {
			return remoteSync{from: name}, nil
		}
		why = " Fast-forwarding failed: " + err.Error() + "."
	}
	return remoteSync{warning: fmt.Sprintf("%s has %s this worktree lacks.%s Bring them in before you go on: git merge --ff-only %s", name, missing, why, name)}, nil
}

// countCommits is how many commits to has that from lacks, in words.
func (e *Engine) countCommits(ctx context.Context, dir, from, to string) string {
	out, _, err := e.run(ctx, dir, 0, nil, "rev-list", "--count", from+".."+to)
	switch n := strings.TrimSpace(out); {
	case err != nil || n == "":
		return "commits"
	case n == "1":
		return "1 commit"
	default:
		return n + " commits"
	}
}

// onSomeBranch reports whether a branch, local or remote, contains the commit dir is on, so
// switching dir away from it loses nothing.
func (e *Engine) onSomeBranch(ctx context.Context, dir string) bool {
	out, _, err := e.run(ctx, dir, 0, nil, "for-each-ref", "--count=1", "--format=%(refname)", "--contains=HEAD", "refs/heads", "refs/remotes")
	return err == nil && strings.TrimSpace(out) != ""
}
