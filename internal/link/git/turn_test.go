package git

import (
	"context"
	"strings"
	"testing"
	"time"
)

func taskWorktree(t *testing.T, eng *Engine, mainDir, key, file string) string {
	t.Helper()
	w, err := eng.PrepareWorktree(context.Background(), PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: key, Fetch: true})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, w.WorktreePath, key, file, "x\n")
	return w.WorktreePath
}

// PTM-959: once the push went through the merge has landed, whatever becomes of merge_done.
func TestMergeLandedWhenMergeDoneFails(t *testing.T) {
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)
	wt := taskWorktree(t, eng, mainDir, "PTM-20", "x.txt")
	turns := &fakeTurnClient{yourTurn: true, doneErr: newError(ErrConflict, "it is not your turn to merge into main", "")}
	r, err := eng.Merge(context.Background(), MergeOptions{WorktreeDir: wt, Agent: "amber", TurnClient: turns})
	if err != nil || r.Status != MergeStatusMerged || !strings.Contains(r.CleanupWarning, "not your turn") {
		t.Fatalf("merge: %+v %v", r, err)
	}
	if got := runGit(t, bareDir, "rev-parse", "main"); got != r.CommitSHA || pathExists(wt) {
		t.Fatalf("remote main = %s, merged %s, worktree left: %v", got, r.CommitSHA, pathExists(wt))
	}
	if last := turns.dones[len(turns.dones)-1]; !last.GaveUp {
		t.Fatalf("the turn was not given up: %+v", turns.dones)
	}
}

// A turn expires when its agent is quiet for long, and checks can take longer than that.
func TestMergeRenewsItsTurn(t *testing.T) {
	defer func(d time.Duration) { turnRenewEvery = d }(turnRenewEvery)
	turnRenewEvery = 20 * time.Millisecond
	eng := New()
	mainDir, _ := newTestRepo(t, true)
	wt := taskWorktree(t, eng, mainDir, "PTM-20", "x.txt")
	turns := &fakeTurnClient{yourTurn: true}
	count := func() int {
		turns.mu.Lock()
		defer turns.mu.Unlock()
		return len(turns.starts)
	}
	r, err := eng.Merge(context.Background(), MergeOptions{WorktreeDir: wt, Agent: "amber", TurnClient: turns,
		Verify: func(context.Context, string, string) (*VerifyOutcome, error) {
			for end := time.Now().Add(10 * time.Second); count() < 3 && time.Now().Before(end); {
				time.Sleep(5 * time.Millisecond)
			}
			return &VerifyOutcome{Status: "passed", Passed: true}, nil
		}})
	if err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("merge: %+v %v", r, err)
	}
	n := count()
	if n < 3 {
		t.Fatalf("the turn was renewed %d times", n-1)
	}
	time.Sleep(5 * turnRenewEvery)
	if count() != n {
		t.Fatal("the turn was taken again after the merge")
	}
}

// PTM-961: the user's git config must not change how ptm merges.
func TestMergeWithFastForwardOnlyConfig(t *testing.T) {
	ctx := context.Background()
	for _, kv := range [][2]string{{"merge.ff", "only"}, {"branch.ptm-20.mergeOptions", "--no-commit"}, {"branch.ptm-20.mergeOptions", "--squash"}} {
		eng := New()
		mainDir, _ := newTestRepo(t, true)
		runGit(t, mainDir, "config", kv[0], kv[1])
		wt := taskWorktree(t, eng, mainDir, "PTM-20", "x.txt")
		commitOnMain(t, mainDir, "m.txt", "main\n")
		if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt, Agent: "amber"}); err != nil || r.Status != MergeStatusMerged {
			t.Errorf("%v: %+v %v", kv, r, err)
		}
	}

	eng := New()
	mainDir, _ := newTestRepo(t, true)
	runGit(t, mainDir, "config", "merge.ff", "only")
	for _, key := range []string{"PTM-11", "PTM-12"} { // the second child needs ptm-10 to take in main
		w, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: key, Fetch: true, Ancestors: anc("PTM-10")})
		if err != nil {
			t.Fatal(err)
		}
		commitFile(t, eng, w.WorktreePath, key, key+".txt", "x\n")
		commitOnMain(t, mainDir, "main-"+key+".txt", "main\n")
		if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: w.WorktreePath, Agent: "amber", Ancestors: anc("PTM-10")}); err != nil || r.Status != MergeStatusMerged {
			t.Fatalf("%s: %+v %v", key, r, err)
		}
	}
}
