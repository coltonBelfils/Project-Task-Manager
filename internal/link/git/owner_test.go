package git

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

// Task keys can be used again: resetting a project restarts its numbers, and so does
// deleting and creating it. A new task must not go on with, or land, the work an earlier
// task left on the branch of that name (PTM-940).

const oldTask, newTask = "2025-01-01T10:00:00.123456789Z", "2026-06-01T10:00:00.5Z"

func prepareLow1(eng *Engine, mainDir, created string) (*WorktreeResult, error) {
	return eng.PrepareWorktree(context.Background(), PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "LOW-1", TaskCreatedAt: created, Fetch: true})
}

func mustPrepareLow1(t *testing.T, eng *Engine, mainDir, created string) *WorktreeResult {
	t.Helper()
	res, err := prepareLow1(eng, mainDir, created)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func wantLeftover(t *testing.T, err error, branch string) {
	t.Helper()
	var ge *Error
	if !errors.As(err, &ge) || ge.Code != ErrBranchInUse || !strings.Contains(ge.Message, "earlier task") || !strings.Contains(ge.Message, branch) || !strings.Contains(ge.Hint, "git branch -m "+branch) {
		t.Fatalf("err = %#v, want %s refused as an earlier task's", err, branch)
	}
}

func TestPrepareWorktreeRefusesAnEarlierTasksWork(t *testing.T) {
	mainDir, _ := newTestRepo(t, true)
	eng := New()
	first := mustPrepareLow1(t, eng, mainDir, oldTask)
	commitFile(t, eng, first.WorktreePath, "LOW-1", "old.txt", "old work\n")

	// The same task goes on where it was, also from inside its worktree.
	if res := mustPrepareLow1(t, eng, mainDir, oldTask); !res.ReusedWorktree || res.WorktreePath != first.WorktreePath {
		t.Fatalf("resumed: %+v", res)
	}
	// A server that sends no identity keeps working, and does not erase the recorded one.
	if res := mustPrepareLow1(t, eng, mainDir, ""); !res.ReusedWorktree {
		t.Fatalf("no identity: %+v", res)
	}

	_, err := prepareLow1(eng, mainDir, newTask)
	wantLeftover(t, err, "low-1")
	_, err = eng.PrepareWorktree(context.Background(), PrepareWorktreeOptions{RepoDir: first.WorktreePath, WorktreeDir: first.WorktreePath,
		TaskKey: "LOW-1", TaskCreatedAt: newTask, BindExisting: true})
	wantLeftover(t, err, "low-1")
	runGit(t, mainDir, "worktree", "remove", first.WorktreePath)
	_, err = prepareLow1(eng, mainDir, newTask)
	wantLeftover(t, err, "low-1")

	// Out of the way under another name, as the hint says, the new task starts clean.
	runGit(t, mainDir, "branch", "-m", "low-1", "low-1-old")
	res := mustPrepareLow1(t, eng, mainDir, newTask)
	if res.HeadCommit != runGit(t, mainDir, "rev-parse", "main") || res.ReusedBranch {
		t.Fatalf("after the rename: %+v", res)
	}
	if rec, err := eng.GetBranchRecord(context.Background(), mainDir, "low-1"); err != nil || rec.TaskCreatedAt != newTask {
		t.Fatalf("record: %+v %v", rec, err)
	}
}

// A leftover branch with nothing that is not in the parent branch already is just replaced.
func TestPrepareWorktreeReplacesALandedLeftover(t *testing.T) {
	mainDir, _ := newTestRepo(t, true)
	eng := New()
	first := mustPrepareLow1(t, eng, mainDir, oldTask)
	runGit(t, mainDir, "worktree", "remove", first.WorktreePath)
	commitOnMain(t, mainDir, "m.txt", "main moved on\n")
	res := mustPrepareLow1(t, eng, mainDir, newTask)
	if res.HeadCommit != runGit(t, mainDir, "rev-parse", "main") || res.ReusedBranch {
		t.Fatalf("%+v, want a new branch from main", res)
	}
}

// Records from before identities were kept, and branches with no record at all, are judged by
// their dates: a task's branch is not older than the task.
func TestPrepareWorktreeJudgesBranchesWithoutIdentityByDate(t *testing.T) {
	mainDir, bareDir := newTestRepo(t, true)
	eng := New()
	first := mustPrepareLow1(t, eng, mainDir, "")
	commitFile(t, eng, first.WorktreePath, "LOW-1", "work.txt", "work\n")
	if res := mustPrepareLow1(t, eng, mainDir, oldTask); !res.ReusedWorktree {
		t.Fatalf("record made after the task: %+v", res)
	}
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)

	// The branch pushed to the remote, seen from a clone that knows nothing about it.
	runGit(t, first.WorktreePath, "push", "origin", "low-1")
	clone := t.TempDir()
	runGit(t, "", "clone", bareDir, clone)
	_, err := prepareLow1(eng, clone, future)
	wantLeftover(t, err, "low-1")
	if res := mustPrepareLow1(t, eng, clone, oldTask); res.ReusedRemote != "origin/low-1" {
		t.Fatalf("pushed by this task: %+v", res)
	}
}

func TestParentBranchOfAnEarlierTask(t *testing.T) {
	ctx := context.Background()
	mainDir, _ := newTestRepo(t, true)
	eng := New()
	chain := func(created string) []model.BranchAncestor {
		return []model.BranchAncestor{{TaskKey: "LOW-1", Branch: "low-1", TaskCreatedAt: created}}
	}
	child, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "LOW-2", TaskCreatedAt: oldTask, Ancestors: chain(oldTask)})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, child.WorktreePath, "LOW-2", "a.txt", "a\n")
	if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: child.WorktreePath, Agent: "amber", Ancestors: chain(oldTask)}); err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("child merge: %+v %v", r, err)
	}

	_, err = eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "LOW-3", TaskCreatedAt: newTask, Ancestors: chain(newTask)})
	wantLeftover(t, err, "low-1")

	before := runGit(t, mainDir, "rev-parse", "main")
	if r, err := eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "LOW-1", TaskCreatedAt: newTask}); err != nil || r.Status != LandStatusNoBranch {
		t.Fatalf("landing for another task: %+v %v", r, err)
	}
	if runGit(t, mainDir, "rev-parse", "main") != before || !eng.refExists(ctx, mainDir, "refs/heads/low-1") {
		t.Fatal("the earlier task's branch landed or is gone")
	}
	if r, err := eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "LOW-1", TaskCreatedAt: oldTask}); err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("landing for its own task: %+v %v", r, err)
	}
}
