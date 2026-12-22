package git

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// A task key can come back: resetting a project restarts its numbers, and so does deleting
// and creating it again. Branches are named after keys, so a branch or its record may belong
// to an earlier task with the same key. Tasks are told apart by when they were created
// (PTM-940). A server that does not send that date gets the old behaviour: same name, same task.

// clockSlack is how much older than its task a branch may look before it counts as an earlier
// task's: the task's date comes from the server's clock, the branch's from this computer's.
const clockSlack = 10 * time.Minute

func parseTime(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s))
	return t, err == nil
}

// ofEarlierTask reports whether rec was left by another task with the key taskKey than the
// one created at createdAt. A record from before identities were kept is an earlier task's if
// it is older than the task.
func (r *BranchRecord) ofEarlierTask(taskKey, createdAt string) bool {
	created, ok := parseTime(createdAt)
	if r == nil || !ok || !strings.EqualFold(strings.TrimSpace(taskKey), r.TaskKey) {
		return false
	}
	if of, ok := parseTime(r.TaskCreatedAt); ok {
		return !of.Equal(created)
	}
	made, ok := parseTime(r.CreatedAt)
	return ok && made.Add(clockSlack).Before(created)
}

// olderThanTask reports whether the last commit on ref was made before the task existed, so
// that none of the commits on it can be the task's.
func (e *Engine) olderThanTask(ctx context.Context, dir, ref, createdAt string) bool {
	created, ok := parseTime(createdAt)
	if !ok {
		return false
	}
	out, _, err := e.run(ctx, dir, 0, nil, "log", "-1", "--format=%cI", ref, "--")
	made, ok := parseTime(out)
	return err == nil && ok && made.Add(clockSlack).Before(created)
}

// clearLeftover makes way for a task on a branch name an earlier task with the same key used:
// it forgets that task's record, and deletes its local branch if that holds nothing the parent
// branch lacks. It refuses when there is work on the branch, which the task must not go on
// with. bound says that the caller already has the branch checked out where it wants it.
func (e *Engine) clearLeftover(ctx context.Context, info *RepoInfo, branch, taskKey, createdAt, parentBranch, remote string, bound bool) error {
	if _, ok := parseTime(createdAt); !ok {
		return nil
	}
	dir, localRef, remoteRef := info.MainRoot, "refs/heads/"+branch, "refs/remotes/"+remote+"/"+branch
	rec, err := loadBranchRecord(info.GitCommonDir, branch)
	if err != nil {
		return err
	}
	leftover := rec.ofEarlierTask(taskKey, createdAt)
	if e.refExists(ctx, dir, localRef) {
		landed := e.landedIn(ctx, dir, localRef, parentBranch, remote)
		if !leftover && (rec != nil || landed || !e.olderThanTask(ctx, dir, localRef, createdAt)) {
			return nil
		}
		if !landed {
			return leftoverError(branch, taskKey, createdAt, parentBranch, "")
		}
		if !bound {
			for _, wt := range info.Worktrees {
				if wt.Branch == branch {
					return leftoverError(branch, taskKey, createdAt, parentBranch, wt.Path)
				}
			}
			if _, stderr, err := e.run(ctx, dir, 0, nil, "branch", "-D", "--", branch); err != nil {
				return &Error{Code: ErrGitCommand, Message: fmt.Sprintf("failed to delete the leftover branch %q", branch), Stderr: stderr, Err: err}
			}
		}
	}
	// Whoever pushed the remote copy, commits older than the task are not the task's.
	if !e.refExists(ctx, dir, localRef) && e.remoteOnlyRef(ctx, dir, branch, parentBranch, remote) != "" && e.olderThanTask(ctx, dir, remoteRef, createdAt) {
		err := leftoverError(branch, taskKey, createdAt, parentBranch, "")
		err.Message = fmt.Sprintf("%s/%s", remote, err.Message)
		err.Hint += fmt.Sprintf(" It is on %s: fetch it with git branch %s %s/%s first, and remove it there with git push %s --delete %s.", remote, branch, remote, branch, remote, branch)
		return err
	}
	if leftover {
		_, err = deleteBranchRecord(info.GitCommonDir, branch)
	}
	return err
}

func leftoverError(branch, taskKey, createdAt, parentBranch, worktree string) *Error {
	msg := fmt.Sprintf("%s is the branch of an earlier task with the key %s, not of the one created %s", branch, strings.TrimSpace(taskKey), strings.TrimSpace(createdAt))
	hint := fmt.Sprintf("Keep its work under another name, then try again: git branch -m %s %s-old. To see what is on it: git log %s..%s. Delete it only if the user says so.",
		branch, branch, parentBranch, branch)
	if worktree != "" {
		msg += ", and is checked out in " + worktree
		hint = fmt.Sprintf("Remove that worktree if nobody uses it (git worktree remove %s), or give the branch another name (git branch -m %s %s-old), then try again.", worktree, branch, branch)
	}
	return newError(ErrBranchInUse, msg, hint)
}
