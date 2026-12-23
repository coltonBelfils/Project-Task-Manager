package git

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// PTM-918: a merge nobody waits for any more stops before its push.
func TestMergeStoppedDuringItsChecksPushesNothing(t *testing.T) {
	eng := New()
	for _, remote := range []bool{true, false} {
		mainDir, bareDir := newTestRepo(t, remote)
		wt := taskWorktree(t, eng, mainDir, "PTM-20", "x.txt")
		before := runGit(t, mainDir, "rev-parse", "main")
		turns := &fakeTurnClient{yourTurn: true}
		ctx, cancel := context.WithCancel(context.Background())
		r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt, Agent: "amber", TurnClient: turns,
			Verify: func(context.Context, string, string) (*VerifyOutcome, error) {
				cancel()
				return &VerifyOutcome{Status: "passed", Passed: true}, nil
			}})
		if err == nil {
			t.Fatalf("remote %v: a stopped merge succeeded: %+v", remote, r)
		}
		if got := runGit(t, mainDir, "rev-parse", "main"); got != before {
			t.Errorf("remote %v: local main moved to %s", remote, got)
		}
		if remote {
			if got := runGit(t, bareDir, "rev-parse", "main"); got != before {
				t.Errorf("remote main moved to %s", got)
			}
		}
		if n := len(turns.dones); n == 0 || !turns.dones[n-1].GaveUp {
			t.Errorf("remote %v: the turn was not given up: %+v", remote, turns.dones)
		}
	}
}

// Once the push has begun it may already have landed, so the merge finishes and says so.
func TestMergeStoppedDuringItsPushFinishes(t *testing.T) {
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)
	wt := taskWorktree(t, eng, mainDir, "PTM-20", "x.txt")
	flag := filepath.Join(t.TempDir(), "pushed")
	hook := "#!/bin/sh\ntouch '" + flag + "'\nsleep 1\n"
	if err := os.WriteFile(filepath.Join(bareDir, "hooks", "post-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if pathExists(flag) {
				cancel()
				return
			}
		}
	}()
	turns := &fakeTurnClient{yourTurn: true}
	r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt, Agent: "amber", TurnClient: turns})
	if ctx.Err() == nil {
		t.Fatal("the merge was not stopped during its push")
	}
	if err != nil || r.Status != MergeStatusMerged || !r.Pushed || r.CleanupWarning != "" {
		t.Fatalf("merge: %+v %v", r, err)
	}
	if got := runGit(t, mainDir, "rev-parse", "main"); got != r.CommitSHA || pathExists(wt) {
		t.Errorf("local main = %s, merged %s, worktree left: %v", got, r.CommitSHA, pathExists(wt))
	}
	if n := len(turns.dones); n != 1 || turns.dones[0].GaveUp {
		t.Errorf("merge_done: %+v", turns.dones)
	}
}
