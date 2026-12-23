package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/projpath"
)

// away moves a worktree's folder off, as if its drive were not mounted, and returns a function
// that brings it back.
func away(t *testing.T, path string) (back func()) {
	t.Helper()
	if err := os.Rename(path, path+".away"); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Rename(path+".away", path); err != nil {
			t.Fatal(err)
		}
	}
}

// PTM-967: other people's worktrees, and other tasks', keep their staged changes when their
// folders are missing while ptm prepares, merges and removes a task's worktree.
func TestMissingWorktreesOfOthersAreKept(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, true)
	users := filepath.Join(projpath.Resolve(t.TempDir()), "users")
	runGit(t, mainDir, "worktree", "add", "-b", "users", users)
	other := taskWorktree(t, eng, mainDir, "PTM-30", "o.txt")
	var back []func()
	for _, wt := range []string{users, other} {
		writeRepoFile(t, wt, "staged.txt", "staged\n")
		runGit(t, wt, "add", "staged.txt")
		back = append(back, away(t, wt))
	}
	wt := taskWorktree(t, eng, mainDir, "PTM-31", "x.txt")
	if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt}); err != nil || r.Status != MergeStatusMerged || pathExists(wt) {
		t.Fatalf("merge: %+v %v", r, err)
	}
	for i, wt := range []string{users, other} {
		back[i]()
		if got := runGit(t, wt, "diff", "--cached", "--name-only"); got != "staged.txt" {
			t.Errorf("%s came back with %q staged", wt, got)
		}
	}
}

// A missing worktree in the way is replaced if ptm made it, and named if it did not.
func TestMissingWorktreeInTheWay(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, true)

	wt := taskWorktree(t, eng, mainDir, "PTM-32", "x.txt")
	for _, emptyMountPoint := range []bool{false, true} {
		if err := os.RemoveAll(wt); err != nil {
			t.Fatal(err)
		}
		if emptyMountPoint {
			if err := os.Mkdir(wt, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		r, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-32"})
		if err != nil || r.WorktreePath != wt || r.ReusedWorktree || !pathExists(filepath.Join(wt, "x.txt")) {
			t.Fatalf("empty mount point %v: %+v %v", emptyMountPoint, r, err)
		}
	}

	users := filepath.Join(projpath.Resolve(t.TempDir()), "users")
	runGit(t, mainDir, "worktree", "add", "-b", "ptm-33", users)
	child := taskWorktree(t, eng, mainDir, "PTM-34", "y.txt")
	back := away(t, users)
	_, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-33"})
	if CodeOf(err) != ErrBranchInUse || !strings.Contains(err.Error(), users) {
		t.Errorf("prepare the branch of a missing worktree: %v", err)
	}
	_, err = eng.Merge(ctx, MergeOptions{WorktreeDir: child, ParentBranch: "ptm-33"})
	if CodeOf(err) != ErrBranchInUse || !strings.Contains(err.Error(), users) {
		t.Errorf("merge into the branch of a missing worktree: %v", err)
	}
	back()
	if got := runGit(t, users, "status", "--porcelain"); got != "" {
		t.Errorf("the worktree came back as %q", got)
	}
}

// Teardown of a worktree whose folder is gone forgets that one and deletes its branch.
func TestTeardownOfAMissingWorktree(t *testing.T) {
	eng := New()
	mainDir, _ := newTestRepo(t, true)
	wt := taskWorktree(t, eng, mainDir, "PTM-35", "x.txt")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	r, err := eng.Teardown(context.Background(), TeardownOptions{RepoDir: mainDir, Branch: "ptm-35", Force: true})
	if err != nil || !r.BranchDeleted {
		t.Fatalf("teardown: %+v %v", r, err)
	}
	if list := runGit(t, mainDir, "worktree", "list"); strings.Contains(list, "ptm-35") {
		t.Fatalf("still listed: %s", list)
	}
}
