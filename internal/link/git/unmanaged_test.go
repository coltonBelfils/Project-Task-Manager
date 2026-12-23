package git

import (
	"context"
	"path/filepath"
	"testing"

	"ptm/internal/model"
	"ptm/internal/projpath"
)

// theirWorktree is a worktree ptm did not make (as T3 Code does), with an ignored file in it.
func theirWorktree(t *testing.T, mainDir, branch, start string) string {
	t.Helper()
	wt := projpath.Resolve(filepath.Join(t.TempDir(), "theirs"))
	runGit(t, mainDir, "worktree", "add", "-b", branch, wt, start)
	writeRepoFile(t, mainDir, ".git/info/exclude", ".env\n")
	writeRepoFile(t, wt, ".env", "SECRET=1\n")
	return wt
}

func addCommit(t *testing.T, dir, name string) {
	t.Helper()
	writeRepoFile(t, dir, name, name+"\n")
	runGit(t, dir, "add", name)
	runGit(t, dir, "commit", "-m", "add "+name)
}

func requireTheirs(t *testing.T, eng *Engine, mainDir, wt, branch string) {
	t.Helper()
	if !pathExists(filepath.Join(wt, ".env")) {
		t.Fatalf("the user's worktree or its ignored files are gone: %s", wt)
	}
	if !eng.refExists(context.Background(), mainDir, "refs/heads/"+branch) {
		t.Fatalf("branch %s was deleted", branch)
	}
}

// PTM-953: merging again from a worktree ptm did not make must keep it, and must land in the
// same parent branch as the first merge.
func TestMergeTwiceFromUnmanagedWorktree(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, true)
	runGit(t, mainDir, "branch", "integration")
	mainSHA := runGit(t, mainDir, "rev-parse", "main")
	wt := theirWorktree(t, mainDir, "theirs", "integration")
	if _, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: wt, TaskKey: "PTM-9", BindExisting: true, ParentBranch: "integration"}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"one.txt", "two.txt"} {
		addCommit(t, wt, f)
		res, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt})
		if err != nil {
			t.Fatalf("merge of %s: %v", f, err)
		}
		if res.ParentBranch != "integration" {
			t.Errorf("merge of %s landed in %s, want integration", f, res.ParentBranch)
		}
		requireTheirs(t, eng, mainDir, wt, "theirs")
	}
	if got := runGit(t, mainDir, "rev-parse", "main"); got != mainSHA {
		t.Errorf("main moved from %s to %s", mainSHA, got)
	}
}

// A worktree without a branch record is not ptm's to remove, unless it is in ptm's own folder.
func TestTeardownWithoutRecord(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, false)
	wt := theirWorktree(t, mainDir, "theirs", "main")
	res, err := eng.Teardown(ctx, TeardownOptions{RepoDir: mainDir, WorktreePath: wt})
	if err != nil {
		t.Fatal(err)
	}
	if !res.UnmanagedSkipped || res.WorktreeRemoved || res.BranchDeleted {
		t.Errorf("unexpected result: %+v", res)
	}
	requireTheirs(t, eng, mainDir, wt, "theirs")

	own, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-10"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deleteBranchRecord(filepath.Join(mainDir, ".git"), own.Branch); err != nil {
		t.Fatal(err)
	}
	res, err = eng.Teardown(ctx, TeardownOptions{RepoDir: mainDir, Branch: own.Branch})
	if err != nil {
		t.Fatal(err)
	}
	if !res.WorktreeRemoved || !res.BranchDeleted {
		t.Errorf("ptm's own worktree was not cleaned up: %+v", res)
	}
}

// A record says who made one worktree. When its branch is later checked out in a worktree the
// user made, that one is not ptm's.
func TestRecordOfRemovedWorktreeDoesNotCoverAnother(t *testing.T) {
	for _, bind := range []bool{false, true} {
		ctx := context.Background()
		eng := New()
		mainDir, _ := newTestRepo(t, false)
		own, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-11"})
		if err != nil {
			t.Fatal(err)
		}
		runGit(t, mainDir, "worktree", "remove", own.WorktreePath)
		wt := projpath.Resolve(filepath.Join(t.TempDir(), "theirs"))
		runGit(t, mainDir, "worktree", "add", wt, own.Branch)
		writeRepoFile(t, mainDir, ".git/info/exclude", ".env\n")
		writeRepoFile(t, wt, ".env", "SECRET=1\n")

		opts := PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-11", BindExisting: bind}
		if bind {
			opts.RepoDir = wt
		}
		got, err := eng.PrepareWorktree(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		if got.ManagedWorktree {
			t.Errorf("bind=%v: the user's worktree is recorded as ptm's", bind)
		}
		if _, err := eng.Teardown(ctx, TeardownOptions{RepoDir: mainDir, Branch: own.Branch}); err != nil {
			t.Fatal(err)
		}
		requireTheirs(t, eng, mainDir, wt, own.Branch)
	}
}

// The next task in a worktree ptm left in place does not inherit the last task's parent branch,
// whether or not it calls git_branch first.
func TestNextTaskInUnmanagedWorktree(t *testing.T) {
	ctx := context.Background()
	for _, prepare := range []bool{true, false} {
		for _, tc := range []struct {
			name      string
			ancestors []model.BranchAncestor
			want      string
		}{
			{"top-level task", nil, "main"},
			{"task with a parent", []model.BranchAncestor{{TaskKey: "PTM-20", Branch: "ptm-20"}}, "ptm-20"},
		} {
			eng := New()
			mainDir, _ := newTestRepo(t, true)
			runGit(t, mainDir, "branch", "integration")
			wt := theirWorktree(t, mainDir, "theirs", "integration")
			if _, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: wt, TaskKey: "PTM-9", BindExisting: true, ParentBranch: "integration"}); err != nil {
				t.Fatal(err)
			}
			addCommit(t, wt, "one.txt")
			if _, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt, TaskKey: "PTM-9"}); err != nil {
				t.Fatal(err)
			}
			if prepare {
				if _, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: wt, TaskKey: "PTM-21", BindExisting: true, Ancestors: tc.ancestors}); err != nil {
					t.Fatal(err)
				}
			}
			addCommit(t, wt, "two.txt")
			res, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt, TaskKey: "PTM-21", Ancestors: tc.ancestors})
			if err != nil {
				t.Fatalf("%s, prepare=%v: %v", tc.name, prepare, err)
			}
			if res.ParentBranch != tc.want {
				t.Errorf("%s, prepare=%v: landed in %s, want %s", tc.name, prepare, res.ParentBranch, tc.want)
			}
			requireTheirs(t, eng, mainDir, wt, "theirs")
		}
	}
}
