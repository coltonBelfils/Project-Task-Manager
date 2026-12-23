package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

func TestSyncWorktreePathsDiffer(t *testing.T) {
	eng, info := New(), &RepoInfo{MainRoot: filepath.Join(t.TempDir(), "repo")}
	long := strings.Repeat("long-prefix-", 5)
	seen := map[string]string{}
	for _, b := range []string{"feature/auth", "feature-auth", long + "a", long + "b", "ptm-10"} {
		p := eng.syncWorktreePath(info, b)
		if other, ok := seen[p]; ok {
			t.Errorf("%s and %s share the sync worktree %s", b, other, p)
		}
		seen[p] = b
	}
}

// Whatever checkout already sits where a sync worktree is to go, one with work in it stays.
func TestSyncCheckoutKeepsACheckoutInUse(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, mainDir, dir string)
	}{
		{"of another branch", func(t *testing.T, mainDir, dir string) {
			runGit(t, mainDir, "worktree", "add", "-b", "other", dir)
		}},
		{"detached, with a merge in progress", func(t *testing.T, mainDir, dir string) {
			runGit(t, mainDir, "worktree", "add", "--detach", dir)
			runGit(t, mainDir, "commit", "--allow-empty", "-m", "ahead")
			runGit(t, dir, "commit", "--allow-empty", "-m", "side")
			runGit(t, dir, "merge", "--no-commit", "--no-ff", "main")
		}},
		{"of another repository, with a merge in progress", func(t *testing.T, mainDir, dir string) {
			runGit(t, mainDir, "clone", "-q", mainDir, dir)
			runGit(t, dir, "checkout", "-q", "-b", "side")
			runGit(t, dir, "commit", "--allow-empty", "-m", "side")
			runGit(t, mainDir, "commit", "--allow-empty", "-m", "ahead")
			runGit(t, dir, "fetch", "-q")
			runGit(t, dir, "merge", "--no-commit", "--no-ff", "origin/main")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := New()
			mainDir, _ := newTestRepo(t, false)
			info, err := eng.InspectRepo(ctx, mainDir)
			if err != nil {
				t.Fatal(err)
			}
			dir := eng.syncWorktreePath(info, "ptm-10")
			tc.setup(t, mainDir, dir)
			writeRepoFile(t, dir, "work.txt", "work\n")
			runGit(t, mainDir, "branch", "ptm-10")
			if _, _, err := eng.syncCheckout(ctx, info, "ptm-10"); err == nil || !strings.Contains(err.Error(), dir) {
				t.Errorf("want a refusal that names %s, got %v", dir, err)
			}
			if !pathExists(filepath.Join(dir, "work.txt")) {
				t.Error("the work in the checkout is gone")
			}
		})
	}
	t.Run("a leftover folder is replaced", func(t *testing.T) {
		eng := New()
		mainDir, _ := newTestRepo(t, false)
		info, err := eng.InspectRepo(ctx, mainDir)
		if err != nil {
			t.Fatal(err)
		}
		runGit(t, mainDir, "branch", "ptm-10")
		writeRepoFile(t, eng.syncWorktreePath(info, "ptm-10"), "left.txt", "left\n")
		dir, temp, err := eng.syncCheckout(ctx, info, "ptm-10")
		if err != nil || !temp || pathExists(filepath.Join(dir, "left.txt")) {
			t.Errorf("dir=%s temp=%v err=%v", dir, temp, err)
		}
	})
}

// blockMergeState is a task lookup that makes the merge state of branch impossible to save.
type blockMergeState struct{ path string }

func (b blockMergeState) TaskResolutions(context.Context, []string) (map[string]TaskResolutionInfo, error) {
	return nil, os.MkdirAll(b.path, 0o755)
}

// When a sync conflict cannot be handed to the agent, nothing of it stays: not the merge turn,
// the half-done merge, or the temporary worktree.
func TestSyncConflictThatCannotBeReportedIsCleanedUp(t *testing.T) {
	ctx := context.Background()
	for _, temp := range []bool{true, false} {
		t.Run(fmt.Sprintf("temp=%v", temp), func(t *testing.T) {
			eng := New()
			mainDir, _ := newTestRepo(t, true)
			chain := anc("PTM-10")
			wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-11", Fetch: true, Ancestors: chain})
			if err != nil {
				t.Fatal(err)
			}
			commitFile(t, eng, wt.WorktreePath, "PTM-11", "README.md", "epic\n")
			if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Ancestors: chain, KeepWorktree: true}); err != nil || r.Status != MergeStatusMerged {
				t.Fatalf("%+v %v", r, err)
			}
			commitFile(t, eng, wt.WorktreePath, "PTM-11", "x.txt", "x\n")
			writeRepoFile(t, mainDir, "README.md", "main\n")
			runGit(t, mainDir, "commit", "-am", "PTM-99: main") // the key makes ptm look the task up
			runGit(t, mainDir, "push", "origin", "main")
			dir := eng.syncWorktreePath(&RepoInfo{MainRoot: mainDir}, "ptm-10")
			if !temp {
				dir = filepath.Join(t.TempDir(), "epic")
				runGit(t, mainDir, "worktree", "add", dir, "ptm-10")
			}
			turn := &fakeTurnClient{yourTurn: true}
			block := blockMergeState{mergeStates.path(filepath.Join(mainDir, ".git"), "ptm-11")}
			res, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", TurnClient: turn, TaskLookup: block, Ancestors: chain})
			if err == nil {
				t.Fatalf("saving the merge state should have failed: %+v", res)
			}
			if len(turn.dones) != 1 || !turn.dones[0].GaveUp {
				t.Errorf("the merge turn was not given up: %+v", turn.dones)
			}
			if temp && pathExists(dir) {
				t.Errorf("the sync worktree %s was left behind", dir)
			}
			if !temp {
				if st, err := eng.Status(ctx, dir); err != nil || st.MergeInProgress || st.Dirty {
					t.Errorf("the checkout of ptm-10 was not left clean: %+v %v", st, err)
				}
			}
		})
	}
}
