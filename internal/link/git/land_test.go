package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// PTM-533: once its children are in, an epic's integration branch lands in main and is
// deleted; a failed check leaves it unlanded and as its children left it.
func TestLandIntegrationBranch(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)
	chain := anc("PTM-10")

	// No branch yet: nothing to land.
	if r, err := eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "PTM-10"}); err != nil || r.Status != LandStatusNoBranch {
		t.Fatalf("no branch: %+v %v", r, err)
	}

	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-11", Fetch: true, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt.WorktreePath, "PTM-11", "a.txt", "a\n")
	if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Ancestors: chain}); err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("child merge: %+v %v", r, err)
	}
	commitOnMain(t, mainDir, "m.txt", "main\n")
	epicSHA := runGit(t, mainDir, "rev-parse", "ptm-10")

	// A failing check: not landed, ptm-10 back where its children left it.
	failing := func(context.Context, string, string) (*VerifyOutcome, error) {
		return &VerifyOutcome{Status: "failed", Passed: false, FailedCmd: "go test ./...", Excerpt: "FAIL"}, nil
	}
	mainBefore := runGit(t, mainDir, "rev-parse", "main")
	r, err := eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "PTM-10", Verify: failing})
	if err != nil || r.Status != MergeStatusVerifyFailed || r.Verify == nil || r.ParentBranch != "main" {
		t.Fatalf("verify failure: %+v %v", r, err)
	}
	if got := runGit(t, mainDir, "rev-parse", "ptm-10"); got != epicSHA {
		t.Fatalf("ptm-10 moved to %s after a failed land", got)
	}
	if runGit(t, mainDir, "rev-parse", "main") != mainBefore {
		t.Fatalf("main moved after a failed land")
	}

	// Passing: lands in main, deleted locally and on the remote.
	r, err = eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "PTM-10"})
	if err != nil || r.Status != MergeStatusMerged || r.ParentBranch != "main" || !r.Pushed {
		t.Fatalf("land: %+v %v", r, err)
	}
	if got := runGit(t, mainDir, "show", "main:a.txt"); got != "a" {
		t.Fatalf("main a.txt = %q", got)
	}
	if got := runGit(t, bareDir, "rev-parse", "main"); got != r.CommitSHA {
		t.Fatalf("origin/main = %s, want %s", got, r.CommitSHA)
	}
	if eng.refExists(ctx, mainDir, "refs/heads/ptm-10") || eng.refExists(ctx, bareDir, "refs/heads/ptm-10") {
		t.Fatalf("ptm-10 not deleted after landing")
	}
	if pathExists(eng.syncWorktreePath(&RepoInfo{MainRoot: mainDir}, "ptm-10")) {
		t.Fatalf("land worktree left behind")
	}

	// Two levels: PTM-21 under PTM-20 lands in ptm-20, then ptm-20 in main.
	deep := anc("PTM-21", "PTM-20")
	wt2, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-22", Fetch: true, Ancestors: deep})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt2.WorktreePath, "PTM-22", "deep.txt", "deep\n")
	if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt2.WorktreePath, Agent: "amber", Ancestors: deep}); err != nil || r.Status != MergeStatusMerged || r.ParentBranch != "ptm-21" {
		t.Fatalf("deep child: %+v %v", r, err)
	}
	r1, err := eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "PTM-21", Ancestors: deep[1:]})
	if err != nil || r1.Status != MergeStatusMerged || r1.ParentBranch != "ptm-20" {
		t.Fatalf("land ptm-21: %+v %v", r1, err)
	}
	r2, err := eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "PTM-20"})
	if err != nil || r2.Status != MergeStatusMerged || r2.ParentBranch != "main" {
		t.Fatalf("land ptm-20: %+v %v", r2, err)
	}
	if got := runGit(t, mainDir, "show", "main:deep.txt"); got != "deep" {
		t.Fatalf("main deep.txt = %q", got)
	}

	// Already in its parent: nothing to land, and the stale branch goes.
	runGit(t, mainDir, "branch", "ptm-30", "main")
	if r, err := eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "PTM-30"}); err != nil || r.Status != LandStatusNothing {
		t.Fatalf("nothing: %+v %v", r, err)
	}
	if eng.refExists(ctx, mainDir, "refs/heads/ptm-30") {
		t.Fatalf("ptm-30 not deleted")
	}
}

// A land conflict is aborted: nothing stays in progress and ptm-10 does not move.
func TestLandConflictAborts(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, true)
	chain := anc("PTM-10")
	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-11", Fetch: true, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt.WorktreePath, "PTM-11", "README.md", "epic\n")
	if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Ancestors: chain}); err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("child merge: %+v %v", r, err)
	}
	commitOnMain(t, mainDir, "README.md", "main\n")
	before := runGit(t, mainDir, "rev-parse", "ptm-10")
	r, err := eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "PTM-10"})
	if err != nil || r.Status != MergeStatusConflict || r.Conflict == nil || len(r.Conflict.Files) == 0 {
		t.Fatalf("conflict: %+v %v", r, err)
	}
	if runGit(t, mainDir, "rev-parse", "ptm-10") != before {
		t.Fatalf("ptm-10 moved")
	}
	if pathExists(eng.syncWorktreePath(&RepoInfo{MainRoot: mainDir}, "ptm-10")) {
		t.Fatalf("land worktree left behind")
	}
	if ms, _ := eng.GetMergeState(ctx, mainDir, "ptm-10"); ms != nil {
		t.Fatalf("merge state left: %+v", ms)
	}
}

// PTM-810: when the integration branch is checked out in someone's worktree and the checks
// fail, rolling the merge commit back must never discard edits made there while the
// checks ran. A rollback that would is refused and reported as a cleanup warning.
func TestLandVerifyFailedKeepsCheckoutChanges(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, true)
	chain := anc("PTM-30")
	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-31", Fetch: true, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt.WorktreePath, "PTM-31", "a.txt", "a\n")
	if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Ancestors: chain}); err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("child merge: %+v %v", r, err)
	}
	commitOnMain(t, mainDir, "m.txt", "main\n")
	epicSHA := runGit(t, mainDir, "rev-parse", "ptm-30")
	checkout := filepath.Join(t.TempDir(), "epic")
	runGit(t, mainDir, "worktree", "add", checkout, "ptm-30")

	// Edits to a file the merge did not touch, plus a new file: the rollback keeps both.
	editing := func(_ context.Context, dir, _ string) (*VerifyOutcome, error) {
		writeRepoFile(t, dir, "a.txt", "edited while checks ran\n")
		writeRepoFile(t, dir, "notes.txt", "new\n")
		return &VerifyOutcome{Status: "failed", Passed: false, FailedCmd: "go test ./...", Excerpt: "FAIL"}, nil
	}
	r, err := eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "PTM-30", Verify: editing})
	if err != nil || r.Status != MergeStatusVerifyFailed {
		t.Fatalf("verify failure: %+v %v", r, err)
	}
	if r.CleanupWarning != "" {
		t.Fatalf("unexpected cleanup warning: %s", r.CleanupWarning)
	}
	if got := runGit(t, mainDir, "rev-parse", "ptm-30"); got != epicSHA {
		t.Fatalf("ptm-30 = %s, want %s rolled back", got, epicSHA)
	}
	for rel, want := range map[string]string{"a.txt": "edited while checks ran\n", "notes.txt": "new\n"} {
		if b, err := os.ReadFile(filepath.Join(checkout, rel)); err != nil || string(b) != want {
			t.Fatalf("%s after rollback = %q %v, want %q", rel, b, err, want)
		}
	}
	runGit(t, checkout, "checkout", "--", "a.txt")
	if err := os.Remove(filepath.Join(checkout, "notes.txt")); err != nil {
		t.Fatal(err)
	}

	// An edit to a file the merge brought in cannot survive a rollback: refuse and say so.
	editingMerged := func(_ context.Context, dir, _ string) (*VerifyOutcome, error) {
		writeRepoFile(t, dir, "m.txt", "edited merged file\n")
		return &VerifyOutcome{Status: "failed", Passed: false, FailedCmd: "go test ./...", Excerpt: "FAIL"}, nil
	}
	r, err = eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "PTM-30", Verify: editingMerged})
	if err != nil || r.Status != MergeStatusVerifyFailed {
		t.Fatalf("verify failure: %+v %v", r, err)
	}
	if !strings.Contains(r.CleanupWarning, "could not move ptm-30 back") {
		t.Fatalf("cleanup warning = %q", r.CleanupWarning)
	}
	if b, err := os.ReadFile(filepath.Join(checkout, "m.txt")); err != nil || string(b) != "edited merged file\n" {
		t.Fatalf("m.txt = %q %v: the edit was discarded", b, err)
	}
}

// PTM-843: a commit added to the integration branch while the checks ran is not dropped by
// the rollback after they fail; the branch stays where it is and the result says so.
func TestLandVerifyFailedKeepsNewCommits(t *testing.T) {
	for _, temp := range []bool{true, false} {
		name := map[bool]string{true: "temporary worktree", false: "someone's checkout"}[temp]
		t.Run(name, func(t *testing.T) {
			mainDir, checkout, eng := landRepo(t, !temp)
			var added string
			committing := func(_ context.Context, dir, _ string) (*VerifyOutcome, error) {
				if !temp && dir != checkout {
					t.Fatalf("checks ran in %s, want %s", dir, checkout)
				}
				writeRepoFile(t, dir, "late.txt", "late\n")
				runGit(t, dir, "add", "late.txt")
				runGit(t, dir, "commit", "-m", "late")
				added = runGit(t, dir, "rev-parse", "HEAD")
				return &VerifyOutcome{Status: "failed", Passed: false, FailedCmd: "go test ./...", Excerpt: "FAIL"}, nil
			}
			r, err := eng.Land(context.Background(), LandOptions{RepoDir: mainDir, TaskKey: "PTM-30", Verify: committing})
			if err != nil || r.Status != MergeStatusVerifyFailed {
				t.Fatalf("verify failure: %+v %v", r, err)
			}
			if got := runGit(t, mainDir, "rev-parse", "ptm-30"); got != added {
				t.Fatalf("ptm-30 = %s, want the new commit %s kept", got, added)
			}
			if !strings.Contains(r.CleanupWarning, "while the checks ran") || !strings.Contains(r.CleanupWarning, shortID(added)) {
				t.Fatalf("cleanup warning = %q", r.CleanupWarning)
			}
		})
	}
}

// PTM-843: whoever has the branch checked out may switch away while the checks run. The
// rollback then moves the integration branch, not the branch they switched to.
func TestLandVerifyFailedAfterCheckoutSwitched(t *testing.T) {
	mainDir, checkout, eng := landRepo(t, true)
	epicSHA := runGit(t, mainDir, "rev-parse", "ptm-30")
	var other string
	switching := func(_ context.Context, dir, _ string) (*VerifyOutcome, error) {
		runGit(t, dir, "checkout", "-b", "other")
		other = runGit(t, dir, "rev-parse", "HEAD")
		return &VerifyOutcome{Status: "failed", Passed: false, FailedCmd: "go test ./...", Excerpt: "FAIL"}, nil
	}
	r, err := eng.Land(context.Background(), LandOptions{RepoDir: mainDir, TaskKey: "PTM-30", Verify: switching})
	if err != nil || r.Status != MergeStatusVerifyFailed || r.CleanupWarning != "" {
		t.Fatalf("verify failure: %+v %v", r, err)
	}
	if got := runGit(t, mainDir, "rev-parse", "ptm-30"); got != epicSHA {
		t.Fatalf("ptm-30 = %s, want %s rolled back", got, epicSHA)
	}
	if got := runGit(t, checkout, "rev-parse", "HEAD"); got != other {
		t.Fatalf("the branch switched to moved to %s, want %s", got, other)
	}
}

// landRepo is a repository whose integration branch ptm-30 has one child merged in and is
// behind main, optionally checked out in a worktree of its own.
func landRepo(t *testing.T, withCheckout bool) (mainDir, checkout string, eng *Engine) {
	t.Helper()
	ctx := context.Background()
	eng = New()
	mainDir, _ = newTestRepo(t, true)
	chain := anc("PTM-30")
	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-31", Fetch: true, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt.WorktreePath, "PTM-31", "a.txt", "a\n")
	if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Ancestors: chain}); err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("child merge: %+v %v", r, err)
	}
	commitOnMain(t, mainDir, "m.txt", "main\n")
	if withCheckout {
		checkout = filepath.Join(t.TempDir(), "epic")
		runGit(t, mainDir, "worktree", "add", checkout, "ptm-30")
	}
	return mainDir, checkout, eng
}
