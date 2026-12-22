package git

import (
	"context"
	"strings"
	"testing"
)

func commitFile(t *testing.T, eng *Engine, dir, task, rel, content string) {
	t.Helper()
	writeRepoFile(t, dir, rel, content)
	if _, err := eng.Commit(context.Background(), CommitOptions{WorktreeDir: dir, Files: []string{rel}, TaskKey: task, TaskTitle: "work"}); err != nil {
		t.Fatalf("commit %s: %v", rel, err)
	}
}

func commitOnMain(t *testing.T, mainDir, rel, content string) string {
	t.Helper()
	writeRepoFile(t, mainDir, rel, content)
	runGit(t, mainDir, "add", rel)
	runGit(t, mainDir, "commit", "-m", "main: "+rel)
	runGit(t, mainDir, "push", "origin", "main")
	return runGit(t, mainDir, "rev-parse", "HEAD")
}

// Hierarchical task branches (PTM-532): a child merges into its parent task's branch,
// which first takes in main; main itself is untouched.
func TestMergeChildIntoParentBranchSyncsChain(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)
	chain := anc("PTM-10")

	// (a) child lands in ptm-10, not in main.
	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-11", Fetch: true, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt.WorktreePath, "PTM-11", "a.txt", "a\n")
	mainBefore := runGit(t, mainDir, "rev-parse", "main")
	turns := &fakeTurnClient{yourTurn: true}
	res, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", TurnClient: turns, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != MergeStatusMerged || res.ParentBranch != "ptm-10" || !res.Pushed {
		t.Fatalf("child merge: %+v", res)
	}
	if got := runGit(t, mainDir, "rev-parse", "main"); got != mainBefore {
		t.Fatalf("main moved")
	}
	if got := runGit(t, bareDir, "rev-parse", "ptm-10"); got != res.CommitSHA {
		t.Fatalf("origin/ptm-10 = %s, want %s", got, res.CommitSHA)
	}
	if turns.starts[0] != "amber:ptm-10" {
		t.Fatalf("merge turn on %v", turns.starts)
	}

	// (b) main moved ahead: ptm-10 takes in main before the next child lands.
	mainSHA := commitOnMain(t, mainDir, "m.txt", "main\n")
	wt2, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-12", Fetch: true, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt2.WorktreePath, "PTM-12", "b.txt", "b\n")
	res2, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt2.WorktreePath, Agent: "amber", Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Status != MergeStatusMerged {
		t.Fatalf("second child: %+v", res2)
	}
	if !eng.isAncestor(ctx, mainDir, mainSHA, "ptm-10") || !eng.isAncestor(ctx, mainDir, res2.CommitSHA, "ptm-10") {
		t.Fatalf("ptm-10 is missing main or the child")
	}
	if pathExists(eng.syncWorktreePath(&RepoInfo{MainRoot: mainDir}, "ptm-10")) {
		t.Fatalf("temporary sync worktree left behind")
	}

	// (c) a sync conflict on ptm-10 returns a packet for the sync worktree; resume finishes it.
	wt3, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-13", Fetch: true, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt3.WorktreePath, "PTM-13", "a.txt", "child edit\n")
	// Land a conflicting change on ptm-10 through another child, then move main too.
	wt4, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-14", Fetch: true, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt4.WorktreePath, "PTM-14", "shared.txt", "epic side\n")
	if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt4.WorktreePath, Agent: "amber", Ancestors: chain}); err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("PTM-14 merge: %+v %v", r, err)
	}
	commitOnMain(t, mainDir, "shared.txt", "main side\n")

	turns3 := &fakeTurnClient{yourTurn: true}
	res3, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt3.WorktreePath, Agent: "amber", TurnClient: turns3, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	if res3.Status != MergeStatusConflict || res3.Conflict == nil || res3.Conflict.Branch != "ptm-10" || res3.Conflict.ParentBranch != "main" {
		t.Fatalf("sync conflict: %+v", res3)
	}
	syncDir := res3.Conflict.WorktreePath
	if syncDir == wt3.WorktreePath || !strings.Contains(res3.Conflict.Summary, "git_resume") {
		t.Fatalf("conflict packet should point at the sync worktree: %+v", res3.Conflict)
	}
	if len(turns3.dones) != 0 {
		t.Fatalf("merge turn released during a conflict")
	}
	// Resuming with markers still present reports the conflict again.
	again, err := eng.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: MergeOptions{WorktreeDir: wt3.WorktreePath, Agent: "amber", Ancestors: chain}})
	if err != nil || again.Status != MergeStatusConflict {
		t.Fatalf("resume with markers: %+v %v", again, err)
	}
	writeRepoFile(t, syncDir, "shared.txt", "epic side\nmain side\n")
	res4, err := eng.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: MergeOptions{WorktreeDir: wt3.WorktreePath, Agent: "amber", TurnClient: turns3, Ancestors: chain}})
	if err != nil {
		t.Fatal(err)
	}
	if res4.Status != MergeStatusMerged || res4.ParentBranch != "ptm-10" {
		t.Fatalf("resume: %+v", res4)
	}
	if got := runGit(t, mainDir, "show", "ptm-10:shared.txt"); got != "epic side\nmain side" {
		t.Fatalf("ptm-10 shared.txt = %q", got)
	}
	if got := runGit(t, mainDir, "show", "ptm-10:a.txt"); got != "child edit" {
		t.Fatalf("ptm-10 a.txt = %q", got)
	}
	if pathExists(syncDir) {
		t.Fatalf("sync worktree %s not removed", syncDir)
	}

	// (d) a top-level task still merges into main.
	top, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-30", Fetch: true})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, top.WorktreePath, "PTM-30", "top.txt", "top\n")
	resTop, err := eng.Merge(ctx, MergeOptions{WorktreeDir: top.WorktreePath, Agent: "amber"})
	if err != nil || resTop.Status != MergeStatusMerged || resTop.ParentBranch != "main" {
		t.Fatalf("top-level merge: %+v %v", resTop, err)
	}
}

// Aborting a paused sync conflict leaves the ancestor branch where it was.
func TestMergeSyncConflictAbort(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, true)
	chain := anc("PTM-10")
	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-11", Fetch: true, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt.WorktreePath, "PTM-11", "x.txt", "child\n")
	// Give ptm-10 its own commit on README.md, and main a conflicting one.
	other, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-12", Fetch: true, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, other.WorktreePath, "PTM-12", "README.md", "epic\n")
	if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: other.WorktreePath, Agent: "amber", Ancestors: chain}); err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("PTM-12: %+v %v", r, err)
	}
	commitOnMain(t, mainDir, "README.md", "main\n")
	before := runGit(t, mainDir, "rev-parse", "ptm-10")

	res, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Ancestors: chain})
	if err != nil || res.Status != MergeStatusConflict {
		t.Fatalf("expected sync conflict: %+v %v", res, err)
	}
	ab, err := eng.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Ancestors: chain}, Abort: true})
	if err != nil || ab.Status != MergeStatusAborted {
		t.Fatalf("abort: %+v %v", ab, err)
	}
	if got := runGit(t, mainDir, "rev-parse", "ptm-10"); got != before {
		t.Fatalf("ptm-10 moved on abort")
	}
	if pathExists(res.Conflict.WorktreePath) {
		t.Fatalf("sync worktree left after abort")
	}
}
