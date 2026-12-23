package git

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// pushFromElsewhere commits a file to branch in another clone of bareDir and pushes it,
// creating the branch from main when the remote has none. It returns the commit.
func pushFromElsewhere(t *testing.T, bareDir, branch, file string) string {
	t.Helper()
	clone := filepath.Join(t.TempDir(), "elsewhere")
	runGit(t, "", "clone", bareDir, clone)
	if runGit(t, clone, "branch", "-r", "--list", "origin/"+branch) != "" {
		runGit(t, clone, "checkout", branch)
	} else {
		runGit(t, clone, "checkout", "-b", branch)
	}
	writeRepoFile(t, clone, file, "from elsewhere\n")
	runGit(t, clone, "add", file)
	runGit(t, clone, "commit", "-m", "work elsewhere")
	runGit(t, clone, "push", "origin", branch)
	return runGit(t, clone, "rev-parse", "HEAD")
}

func prepare7(t *testing.T, eng *Engine, mainDir string) *WorktreeResult {
	t.Helper()
	res, err := eng.PrepareWorktree(context.Background(), PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-7", Fetch: true})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// PTM-914: a task moved from another machine goes on with the branch pushed there instead of
// starting again from the parent branch.
func TestPrepareWorktreeReusesRemoteOnlyBranch(t *testing.T) {
	mainDir, bareDir := newTestRepo(t, true)
	eng := New()
	pushed := pushFromElsewhere(t, bareDir, "ptm-7", "work.txt")
	commitOnMain(t, mainDir, "m.txt", "main moved on\n")

	res := prepare7(t, eng, mainDir)
	if res.HeadCommit != pushed || !res.ReusedBranch || res.ReusedRemote != "origin/ptm-7" || res.ParentBranch != "main" || res.Warning != "" {
		t.Fatalf("remote-only branch: %+v, want it at %s", res, pushed)
	}
	if got := runGit(t, res.WorktreePath, "rev-parse", "--abbrev-ref", "ptm-7@{upstream}"); got != "origin/ptm-7" {
		t.Fatalf("upstream = %q", got)
	}
	// Asking again finds nothing new.
	if res = prepare7(t, eng, mainDir); res.ReusedRemote != "" || !res.ReusedWorktree {
		t.Fatalf("second call: %+v", res)
	}
}

// What was pushed and has since landed in the parent holds nothing to go on with.
func TestPrepareWorktreeIgnoresLandedRemoteBranch(t *testing.T) {
	mainDir, bareDir := newTestRepo(t, true)
	pushFromElsewhere(t, bareDir, "ptm-7", "work.txt")
	runGit(t, mainDir, "pull", "origin", "ptm-7")
	commitOnMain(t, mainDir, "m.txt", "main moved on\n")
	res := prepare7(t, New(), mainDir)
	if res.HeadCommit != runGit(t, mainDir, "rev-parse", "main") || res.ReusedBranch || res.ReusedRemote != "" {
		t.Fatalf("landed remote branch: %+v", res)
	}
}

func TestPrepareWorktreeLocalAndRemoteBranchDiffer(t *testing.T) {
	setup := func(t *testing.T) (mainDir, bareDir string, eng *Engine, wt *WorktreeResult) {
		mainDir, bareDir = newTestRepo(t, true)
		eng = New()
		wt = prepare7(t, eng, mainDir)
		commitFile(t, eng, wt.WorktreePath, "PTM-7", "local.txt", "local\n")
		runGit(t, wt.WorktreePath, "push", "origin", "ptm-7")
		return mainDir, bareDir, eng, wt
	}
	t.Run("local behind, checked out", func(t *testing.T) {
		mainDir, bareDir, eng, _ := setup(t)
		pushed := pushFromElsewhere(t, bareDir, "ptm-7", "more.txt")
		if res := prepare7(t, eng, mainDir); res.HeadCommit != pushed || res.ReusedRemote != "origin/ptm-7" || !res.ReusedWorktree || res.Warning != "" {
			t.Fatalf("%+v, want it fast-forwarded to %s", res, pushed)
		}
	})
	t.Run("local behind, no worktree", func(t *testing.T) {
		mainDir, bareDir, eng, wt := setup(t)
		runGit(t, mainDir, "worktree", "remove", wt.WorktreePath)
		pushed := pushFromElsewhere(t, bareDir, "ptm-7", "more.txt")
		if res := prepare7(t, eng, mainDir); res.HeadCommit != pushed || res.ReusedRemote != "origin/ptm-7" || res.ReusedWorktree || res.Warning != "" {
			t.Fatalf("%+v, want it fast-forwarded to %s", res, pushed)
		}
	})
	t.Run("local behind, edits in the way", func(t *testing.T) {
		mainDir, bareDir, eng, wt := setup(t)
		pushFromElsewhere(t, bareDir, "ptm-7", "more.txt")
		writeRepoFile(t, wt.WorktreePath, "more.txt", "mine, not committed\n")
		before := runGit(t, wt.WorktreePath, "rev-parse", "HEAD")
		res := prepare7(t, eng, mainDir)
		if res.HeadCommit != before || res.ReusedRemote != "" || !strings.Contains(res.Warning, "origin/ptm-7 has 1 commit ") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("local ahead", func(t *testing.T) {
		mainDir, _, eng, wt := setup(t)
		commitFile(t, eng, wt.WorktreePath, "PTM-7", "ahead.txt", "ahead\n")
		head := runGit(t, wt.WorktreePath, "rev-parse", "HEAD")
		if res := prepare7(t, eng, mainDir); res.HeadCommit != head || res.ReusedRemote != "" || res.Warning != "" {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("diverged", func(t *testing.T) {
		mainDir, bareDir, eng, wt := setup(t)
		pushFromElsewhere(t, bareDir, "ptm-7", "more.txt")
		commitFile(t, eng, wt.WorktreePath, "PTM-7", "ahead.txt", "ahead\n")
		head := runGit(t, wt.WorktreePath, "rev-parse", "HEAD")
		res := prepare7(t, eng, mainDir)
		if res.HeadCommit != head || res.ReusedRemote != "" || !strings.Contains(res.Warning, "have diverged") {
			t.Fatalf("%+v", res)
		}
	})
}

// A worktree another tool made (T3) is bound to the pushed branch when switching to it loses
// nothing, but one that already has the branch checked out is never moved, only reported.
func TestBindWorktreeWithRemoteBranch(t *testing.T) {
	ctx := context.Background()
	mainDir, bareDir := newTestRepo(t, true)
	eng := New()
	pushed := pushFromElsewhere(t, bareDir, "ptm-7", "work.txt")
	detached := filepath.Join(t.TempDir(), "detached")
	runGit(t, mainDir, "worktree", "add", "--detach", detached, "main")
	res, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, WorktreeDir: detached, TaskKey: "PTM-7", Fetch: true, BindExisting: true})
	if err != nil || res.HeadCommit != pushed || res.ReusedRemote != "origin/ptm-7" {
		t.Fatalf("detached: %+v %v", res, err)
	}

	pushFromElsewhere(t, bareDir, "ptm-8", "work.txt")
	own := filepath.Join(t.TempDir(), "own")
	runGit(t, mainDir, "worktree", "add", "-b", "ptm-8", own, "main")
	before := runGit(t, own, "rev-parse", "HEAD")
	res, err = eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, WorktreeDir: own, TaskKey: "PTM-8", Fetch: true, BindExisting: true})
	if err != nil || res.HeadCommit != before || !strings.Contains(res.Warning, "origin/ptm-8 has 1 commit ") {
		t.Fatalf("own branch: %+v %v", res, err)
	}
}
