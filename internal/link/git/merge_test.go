package git

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type fakeTurnClient struct {
	mu          sync.Mutex
	yourTurn    bool
	ahead       []string
	expired     string
	starts      []string
	dones       []MergeDoneInfo
	startErr    error
	doneErr     error
	yourTurnSeq []bool
}

func (f *fakeTurnClient) MergeStart(_ context.Context, agent, branch string) (MergeTurnResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, agent+":"+branch)
	if f.startErr != nil {
		return MergeTurnResult{}, f.startErr
	}
	yt := f.yourTurn
	if len(f.yourTurnSeq) > 0 {
		yt = f.yourTurnSeq[0]
		f.yourTurnSeq = f.yourTurnSeq[1:]
	}
	if !yt {
		return MergeTurnResult{YourTurn: false, Branch: branch, Ahead: slices.Clone(f.ahead), Expired: f.expired}, nil
	}
	return MergeTurnResult{YourTurn: true, Branch: branch, Expired: f.expired}, nil
}

func (f *fakeTurnClient) MergeDone(_ context.Context, info MergeDoneInfo) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dones = append(f.dones, info)
	return f.doneErr
}

type fakeTaskLookup struct {
	mu      sync.Mutex
	calls   [][]string
	results map[string]TaskResolutionInfo
}

func (f *fakeTaskLookup) TaskResolutions(_ context.Context, keys []string) (map[string]TaskResolutionInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, slices.Clone(keys))
	out := make(map[string]TaskResolutionInfo, len(keys))
	for _, k := range keys {
		if info, ok := f.results[k]; ok {
			out[k] = info
		}
	}
	return out, nil
}

func TestMergeCleanIntoMainAndNonMainParent(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)

	// 1. Merge into main when parent branch is checked out in mainDir.
	wt1, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-10",
		Fetch:   true,
	})
	if err != nil {
		t.Fatalf("PrepareWorktree main: %v", err)
	}
	writeRepoFile(t, wt1.WorktreePath, "feature1.txt", "hello main\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wt1.WorktreePath,
		Files:       []string{"feature1.txt"},
		TaskKey:     "PTM-10",
		TaskTitle:   "Add feature1",
	}); err != nil {
		t.Fatalf("Commit 1: %v", err)
	}

	turns := &fakeTurnClient{yourTurn: true}
	var verifiedFiles []string
	res1, err := eng.Merge(ctx, MergeOptions{
		WorktreeDir: wt1.WorktreePath,
		Agent:       "amber",
		TurnClient:  turns,
		Verify: func(ctx context.Context, dir, baseSHA string) (*VerifyOutcome, error) {
			ch, err := eng.ChangedSince(ctx, dir, baseSHA)
			if err != nil {
				return nil, err
			}
			verifiedFiles = ch.Paths
			return &VerifyOutcome{Status: "passed", Passed: true, Summary: "1/1 passed"}, nil
		},
	})
	if err != nil {
		t.Fatalf("Merge into main: %v", err)
	}
	if res1.Status != MergeStatusMerged || !res1.Pushed || res1.PushAttempts != 1 || res1.ParentBranch != "main" {
		t.Fatalf("unexpected merge result: %+v", res1)
	}
	if !slices.Equal(verifiedFiles, []string{"feature1.txt"}) || !slices.Equal(res1.Files, []string{"feature1.txt"}) {
		t.Fatalf("verified=%v res.Files=%v, want [feature1.txt]", verifiedFiles, res1.Files)
	}
	if res1.Teardown == nil || !res1.Teardown.WorktreeRemoved || !res1.Teardown.BranchDeleted {
		t.Fatalf("expected teardown cleanup, got %+v", res1.Teardown)
	}
	if pathExists(wt1.WorktreePath) {
		t.Fatalf("worktree %s still exists", wt1.WorktreePath)
	}
	if got := runGit(t, mainDir, "rev-parse", "main"); got != res1.CommitSHA {
		t.Fatalf("local main = %s, want %s", got, res1.CommitSHA)
	}
	if got := runGit(t, bareDir, "rev-parse", "refs/heads/main"); got != res1.CommitSHA {
		t.Fatalf("remote main = %s, want %s", got, res1.CommitSHA)
	}
	if len(turns.dones) != 1 || turns.dones[0].GaveUp || turns.dones[0].Branch != "main" || turns.dones[0].Commit != res1.CommitSHA || turns.dones[0].Task != "PTM-10" {
		t.Fatalf("unexpected MergeDone call: %+v", turns.dones)
	}

	// 2. Merge into a non-main parent branch (release/v2) even when mainDir is later switched back to main.
	runGit(t, mainDir, "checkout", "-b", "release/v2")
	writeRepoFile(t, mainDir, "rel.txt", "v2 base\n")
	runGit(t, mainDir, "add", "rel.txt")
	runGit(t, mainDir, "commit", "-m", "v2 base")
	runGit(t, mainDir, "push", "-u", "origin", "release/v2")

	wt2, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-11",
		Fetch:   true,
	})
	if err != nil {
		t.Fatalf("PrepareWorktree release/v2: %v", err)
	}
	if wt2.ParentBranch != "release/v2" {
		t.Fatalf("ParentBranch = %q, want release/v2", wt2.ParentBranch)
	}
	// Switch main checkout back to main while wt2 works, so release/v2 is not checked out anywhere.
	runGit(t, mainDir, "checkout", "main")
	mainBefore := runGit(t, mainDir, "rev-parse", "main")

	writeRepoFile(t, wt2.WorktreePath, "feature2.txt", "for v2\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wt2.WorktreePath,
		Files:       []string{"feature2.txt"},
		TaskKey:     "PTM-11",
		TaskTitle:   "Add v2 feature",
	}); err != nil {
		t.Fatalf("Commit 2: %v", err)
	}

	turns2 := &fakeTurnClient{yourTurn: true}
	res2, err := eng.Merge(ctx, MergeOptions{
		WorktreeDir: wt2.WorktreePath,
		Agent:       "amber",
		TurnClient:  turns2,
		Verify: func(_ context.Context, _ string, _ string) (*VerifyOutcome, error) {
			return &VerifyOutcome{Status: "passed", Passed: true}, nil
		},
	})
	if err != nil {
		t.Fatalf("Merge into release/v2: %v", err)
	}
	if res2.Status != MergeStatusMerged || !res2.Pushed || res2.ParentBranch != "release/v2" {
		t.Fatalf("unexpected non-main merge result: %+v", res2)
	}
	if got := runGit(t, mainDir, "rev-parse", "main"); got != mainBefore {
		t.Fatalf("main moved unexpectedly from %s to %s", mainBefore, got)
	}
	if got := runGit(t, mainDir, "rev-parse", "release/v2"); got != res2.CommitSHA {
		t.Fatalf("local release/v2 = %s, want %s", got, res2.CommitSHA)
	}
	if got := runGit(t, bareDir, "rev-parse", "refs/heads/release/v2"); got != res2.CommitSHA {
		t.Fatalf("remote release/v2 = %s, want %s", got, res2.CommitSHA)
	}
	if len(turns2.starts) != 1 || turns2.starts[0] != "amber:release/v2" || len(turns2.dones) != 1 || turns2.dones[0].Branch != "release/v2" {
		t.Fatalf("turns recorded wrong branch: starts=%v dones=%+v", turns2.starts, turns2.dones)
	}

	// 3. Also merge into non-main parent branch when it IS checked out in mainDir.
	runGit(t, mainDir, "checkout", "release/v2")
	wt3, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-12",
		Fetch:   true,
	})
	if err != nil {
		t.Fatalf("PrepareWorktree release/v2 checked out: %v", err)
	}
	writeRepoFile(t, wt3.WorktreePath, "feature3.txt", "more v2\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wt3.WorktreePath,
		Files:       []string{"feature3.txt"},
		TaskKey:     "PTM-12",
		TaskTitle:   "Add v2 feature3",
	}); err != nil {
		t.Fatalf("Commit 3: %v", err)
	}
	res3, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt3.WorktreePath})
	if err != nil {
		t.Fatalf("Merge into checked-out release/v2: %v", err)
	}
	if res3.Status != MergeStatusMerged || res3.ParentBranch != "release/v2" {
		t.Fatalf("unexpected res3: %+v", res3)
	}
	if got := runGit(t, mainDir, "rev-parse", "HEAD"); got != res3.CommitSHA {
		t.Fatalf("mainDir HEAD = %s, want %s", got, res3.CommitSHA)
	}
	if _, err := os.Stat(filepath.Join(mainDir, "feature3.txt")); err != nil {
		t.Fatalf("expected feature3.txt in mainDir after ff: %v", err)
	}
}

func TestMergeRemoteMovedRetryLoop(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)

	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-20",
		Fetch:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, wt.WorktreePath, "ours.txt", "our work\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wt.WorktreePath,
		Files:       []string{"ours.txt"},
		TaskKey:     "PTM-20",
		TaskTitle:   "Our work",
	}); err != nil {
		t.Fatal(err)
	}

	other := filepath.Join(t.TempDir(), "other")
	runGit(t, "", "clone", bareDir, other)
	runGit(t, other, "config", "user.name", "Peer")
	runGit(t, other, "config", "user.email", "peer@example.com")

	verifyCalls := 0
	turns := &fakeTurnClient{yourTurn: true}
	res, err := eng.Merge(ctx, MergeOptions{
		WorktreeDir: wt.WorktreePath,
		Agent:       "amber",
		TurnClient:  turns,
		Verify: func(ctx context.Context, dir, baseSHA string) (*VerifyOutcome, error) {
			verifyCalls++
			if verifyCalls == 1 {
				// Simulate a peer advancing origin/main after our merge+verify, right before push.
				writeRepoFile(t, other, "peer.txt", "peer work\n")
				runGit(t, other, "add", "peer.txt")
				runGit(t, other, "commit", "-m", "PTM-19: peer work")
				runGit(t, other, "push", "origin", "main")
			}
			ch, err := eng.ChangedSince(ctx, dir, baseSHA)
			if err != nil {
				return nil, err
			}
			if !slices.Equal(ch.Paths, []string{"ours.txt"}) {
				t.Fatalf("ChangedSince on verify #%d = %v, want [ours.txt]", verifyCalls, ch.Paths)
			}
			return &VerifyOutcome{Status: "passed", Passed: true}, nil
		},
	})
	if err != nil {
		t.Fatalf("Merge with remote-moved retry: %v", err)
	}
	if res.Status != MergeStatusMerged || !res.Pushed || res.PushAttempts != 2 || verifyCalls != 2 {
		t.Fatalf("unexpected retry outcome: status=%s pushed=%v pushAttempts=%d verifyCalls=%d", res.Status, res.Pushed, res.PushAttempts, verifyCalls)
	}
	if !slices.Equal(res.Files, []string{"ours.txt"}) {
		t.Fatalf("res.Files = %v, want [ours.txt]", res.Files)
	}
	if _, err := os.Stat(filepath.Join(mainDir, "peer.txt")); err != nil {
		t.Fatalf("peer work lost from mainDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mainDir, "ours.txt")); err != nil {
		t.Fatalf("our work missing from mainDir: %v", err)
	}
	if got := runGit(t, bareDir, "rev-parse", "refs/heads/main"); got != res.CommitSHA {
		t.Fatalf("bare remote main = %s, want %s", got, res.CommitSHA)
	}

	// Exhausting MaxPushRetries returns ErrPushRejected and releases the turn.
	wtFail, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-21",
		Fetch:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, wtFail.WorktreePath, "ours2.txt", "our work 2\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wtFail.WorktreePath,
		Files:       []string{"ours2.txt"},
		TaskKey:     "PTM-21",
		TaskTitle:   "Our work 2",
	}); err != nil {
		t.Fatal(err)
	}
	turnsFail := &fakeTurnClient{yourTurn: true}
	n := 0
	_, err = eng.Merge(ctx, MergeOptions{
		WorktreeDir:    wtFail.WorktreePath,
		Agent:          "amber",
		TurnClient:     turnsFail,
		MaxPushRetries: 2,
		Verify: func(_ context.Context, _ string, _ string) (*VerifyOutcome, error) {
			n++
			runGit(t, other, "pull", "--ff-only", "origin", "main")
			writeRepoFile(t, other, "peer.txt", "peer update "+string(rune('a'+n))+"\n")
			runGit(t, other, "add", "peer.txt")
			runGit(t, other, "commit", "-m", "peer move")
			runGit(t, other, "push", "origin", "main")
			return &VerifyOutcome{Status: "passed", Passed: true}, nil
		},
	})
	if CodeOf(err) != ErrPushRejected {
		t.Fatalf("expected ErrPushRejected, got %v", err)
	}
	if len(turnsFail.dones) != 1 || !turnsFail.dones[0].GaveUp {
		t.Fatalf("expected turn released with GaveUp on push rejection, got %+v", turnsFail.dones)
	}
}

func TestMergeDirtyParentCheckoutRefusal(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)
	origRemote := runGit(t, bareDir, "rev-parse", "refs/heads/main")

	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-30",
		Fetch:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, wt.WorktreePath, "work.txt", "good\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wt.WorktreePath,
		Files:       []string{"work.txt"},
		TaskKey:     "PTM-30",
		TaskTitle:   "Good work",
	}); err != nil {
		t.Fatal(err)
	}

	// Pre-flight dirty parent refusal does not even call MergeStart or push.
	writeRepoFile(t, mainDir, "README.md", "dirty local edit\n")
	turns := &fakeTurnClient{yourTurn: true}
	_, err = eng.Merge(ctx, MergeOptions{
		WorktreeDir: wt.WorktreePath,
		Agent:       "amber",
		TurnClient:  turns,
	})
	if CodeOf(err) != ErrParentCheckoutDirty {
		t.Fatalf("expected ErrParentCheckoutDirty, got %v", err)
	}
	if len(turns.starts) != 0 {
		t.Fatalf("pre-flight dirty check should run before MergeStart, got starts=%v", turns.starts)
	}
	if got := runGit(t, bareDir, "rev-parse", "refs/heads/main"); got != origRemote {
		t.Fatalf("remote moved on dirty parent refusal")
	}

	// Mid-verify dirty parent refusal also aborts before push and releases turn.
	runGit(t, mainDir, "checkout", "--", "README.md")
	_, err = eng.Merge(ctx, MergeOptions{
		WorktreeDir: wt.WorktreePath,
		Agent:       "amber",
		TurnClient:  turns,
		Verify: func(_ context.Context, _ string, _ string) (*VerifyOutcome, error) {
			writeRepoFile(t, mainDir, "untracked.txt", "mid-verify dirty\n")
			return &VerifyOutcome{Status: "passed", Passed: true}, nil
		},
	})
	if CodeOf(err) != ErrParentCheckoutDirty {
		t.Fatalf("expected mid-verify ErrParentCheckoutDirty, got %v", err)
	}
	if len(turns.dones) != 1 || !turns.dones[0].GaveUp {
		t.Fatalf("expected turn released with GaveUp, got %+v", turns.dones)
	}
	if got := runGit(t, bareDir, "rev-parse", "refs/heads/main"); got != origRemote {
		t.Fatalf("remote moved on mid-verify dirty parent refusal")
	}
	b, _ := os.ReadFile(filepath.Join(mainDir, "untracked.txt"))
	if string(b) != "mid-verify dirty\n" {
		t.Fatalf("dirty parent file was altered: %q", string(b))
	}
}

// Once the push landed the work is merged, even if the main checkout cannot follow: the turn
// ends and the result says how to catch up (PTM-460).
func TestMergePushedButLocalParentCannotFollow(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)
	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-31", Fetch: true})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, wt.WorktreePath, "work.txt", "good\n")
	if _, err := eng.Commit(ctx, CommitOptions{WorktreeDir: wt.WorktreePath, Files: []string{"work.txt"}, TaskKey: "PTM-31", TaskTitle: "Good work"}); err != nil {
		t.Fatal(err)
	}
	// The user creates work.txt in the main checkout just as the push lands.
	hook := filepath.Join(bareDir, "hooks", "post-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho mine > '"+filepath.Join(mainDir, "work.txt")+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	before := runGit(t, mainDir, "rev-parse", "main")

	turns := &fakeTurnClient{yourTurn: true}
	res, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", TurnClient: turns})
	if err != nil {
		t.Fatalf("the work is on the remote, so this is no error: %v", err)
	}
	if res.Status != MergeStatusMerged || !res.Pushed || runGit(t, bareDir, "rev-parse", "refs/heads/main") != res.CommitSHA {
		t.Fatalf("result: %+v", res)
	}
	if len(turns.dones) != 1 || turns.dones[0].GaveUp || turns.dones[0].Commit != res.CommitSHA {
		t.Fatalf("the merge turn was not finished: %+v", turns.dones)
	}
	if got := runGit(t, mainDir, "rev-parse", "main"); got != before {
		t.Fatalf("local main moved to %s", got)
	}
	want := "git -C \"" + mainDir + "\" merge --ff-only origin/main"
	if !strings.Contains(res.CleanupWarning, "behind") || !strings.Contains(res.CleanupWarning, want) {
		t.Fatalf("warning %q lacks %q", res.CleanupWarning, want)
	}
	if b, _ := os.ReadFile(filepath.Join(mainDir, "work.txt")); string(b) != "mine\n" {
		t.Fatalf("the user's file was changed: %q", b)
	}

	// The command works once the user's file is out of the way.
	if err := os.Remove(filepath.Join(mainDir, "work.txt")); err != nil {
		t.Fatal(err)
	}
	runGit(t, mainDir, "merge", "--ff-only", "origin/main")
	if got := runGit(t, mainDir, "rev-parse", "main"); got != res.CommitSHA {
		t.Fatalf("main after catching up: %s, want %s", got, res.CommitSHA)
	}
}

func TestMergeVerifyFailureHalt(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)
	origMain := runGit(t, mainDir, "rev-parse", "main")
	origRemote := runGit(t, bareDir, "rev-parse", "refs/heads/main")

	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-40",
		Fetch:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, wt.WorktreePath, "broken.go", "package broken\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wt.WorktreePath,
		Files:       []string{"broken.go"},
		TaskKey:     "PTM-40",
		TaskTitle:   "Broken change",
	}); err != nil {
		t.Fatal(err)
	}

	turns := &fakeTurnClient{yourTurn: true}
	res, err := eng.Merge(ctx, MergeOptions{
		WorktreeDir: wt.WorktreePath,
		Agent:       "amber",
		TurnClient:  turns,
		Verify: func(_ context.Context, _ string, _ string) (*VerifyOutcome, error) {
			return &VerifyOutcome{
				Status:    "failed",
				Passed:    false,
				FailedCmd: "go test ./...",
				Excerpt:   "--- FAIL: TestBroken (0.01s)\nexpected 1, got 2",
				Summary:   "PTM-40 verify: FAILED (0/1 commands passed)",
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("Merge verify failure: %v", err)
	}
	if res.Status != MergeStatusVerifyFailed || res.Pushed || res.Verify == nil || !strings.Contains(res.Verify.Excerpt, "TestBroken") {
		t.Fatalf("unexpected verify_failed result: %+v", res)
	}
	if runGit(t, mainDir, "rev-parse", "main") != origMain || runGit(t, bareDir, "rev-parse", "refs/heads/main") != origRemote {
		t.Fatal("verify failure must not move main or origin/main")
	}
	if !pathExists(wt.WorktreePath) {
		t.Fatal("worktree must be preserved on verify failure")
	}
	if len(turns.dones) != 1 || !turns.dones[0].GaveUp {
		t.Fatalf("expected GaveUp turn release on verify failure, got %+v", turns.dones)
	}
}

func TestMergeConflictPacketResumeAndAbort(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)
	writeRepoFile(t, mainDir, "shared.txt", "line1\nline2\nline3\n")
	runGit(t, mainDir, "add", "shared.txt")
	runGit(t, mainDir, "commit", "-m", "add shared.txt")
	runGit(t, mainDir, "push", "origin", "main")

	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-51",
		Fetch:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, wt.WorktreePath, "shared.txt", "line1\nour branch change\nline3\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wt.WorktreePath,
		Files:       []string{"shared.txt"},
		TaskKey:     "PTM-51",
		TaskTitle:   "Update shared on branch",
	}); err != nil {
		t.Fatal(err)
	}

	// Land a conflicting commit referencing PTM-50 on origin/main.
	other := filepath.Join(t.TempDir(), "other")
	runGit(t, "", "clone", bareDir, other)
	runGit(t, other, "config", "user.name", "Other")
	runGit(t, other, "config", "user.email", "other@example.com")
	writeRepoFile(t, other, "shared.txt", "line1\nother branch change TOKEN=sk-secretvalue123456\nline3\n")
	runGit(t, other, "add", "shared.txt")
	runGit(t, other, "commit", "-m", "PTM-50: update shared for token rotation")
	runGit(t, other, "push", "origin", "main")

	lookup := &fakeTaskLookup{
		results: map[string]TaskResolutionInfo{
			"PTM-50": {
				Key:        "PTM-50",
				Title:      "Token rotation support",
				Status:     "done",
				Resolution: "Added token rotation label in shared.txt",
			},
		},
	}
	turns := &fakeTurnClient{yourTurn: true}

	res, err := eng.Merge(ctx, MergeOptions{
		WorktreeDir: wt.WorktreePath,
		Agent:       "amber",
		TurnClient:  turns,
		TaskLookup:  lookup,
	})
	if err != nil {
		t.Fatalf("Merge conflict: %v", err)
	}
	if res.Status != MergeStatusConflict || res.Conflict == nil {
		t.Fatalf("expected conflict result, got %+v", res)
	}
	if len(res.Conflict.Files) != 1 || res.Conflict.Files[0].Path != "shared.txt" || len(res.Conflict.Files[0].Hunks) == 0 {
		t.Fatalf("unexpected conflict files: %+v", res.Conflict.Files)
	}
	hunk := res.Conflict.Files[0].Hunks[0].Content
	if !strings.Contains(hunk, "<<<<<<<") || !strings.Contains(hunk, ">>>>>>>") {
		t.Fatalf("missing conflict markers in hunk: %q", hunk)
	}
	if strings.Contains(hunk, "sk-secretvalue123456") || !strings.Contains(hunk, "[redacted]") {
		t.Fatalf("expected secret redacted in conflict hunk, got: %q", hunk)
	}
	if len(res.Conflict.LandedCommits) != 1 || res.Conflict.LandedCommits[0].TaskKey != "PTM-50" || res.Conflict.LandedCommits[0].Resolution == "" {
		t.Fatalf("expected PTM-50 resolution in landed commits, got %+v", res.Conflict.LandedCommits)
	}
	// Turn must remain held during conflict pause.
	if len(turns.dones) != 0 {
		t.Fatalf("turn should remain held during conflict, got dones=%+v", turns.dones)
	}
	ms, err := eng.GetMergeState(ctx, mainDir, wt.Branch)
	if err != nil || ms == nil || ms.ParentBranch != "main" {
		t.Fatalf("expected saved MergeState, got %+v err=%v", ms, err)
	}

	// Resuming while conflict markers are still present stays paused in conflict.
	still, err := eng.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: MergeOptions{
		WorktreeDir: wt.WorktreePath,
		TurnClient:  turns,
		TaskLookup:  lookup,
	}})
	if err != nil {
		t.Fatalf("ResumeMerge with markers: %v", err)
	}
	if still.Status != MergeStatusConflict || !strings.Contains(still.Conflict.Summary, "shared.txt") {
		t.Fatalf("expected unresolved marker refusal, got %+v", still)
	}

	// Resolving the file and calling ResumeMerge (without manual git add/commit) finishes cleanly.
	writeRepoFile(t, wt.WorktreePath, "shared.txt", "line1\ncombined change\nline3\n")
	resumed, err := eng.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: MergeOptions{
		WorktreeDir: wt.WorktreePath,
		TurnClient:  turns,
		Verify: func(ctx context.Context, dir, baseSHA string) (*VerifyOutcome, error) {
			ch, err := eng.ChangedSince(ctx, dir, baseSHA)
			if err != nil {
				return nil, err
			}
			if !slices.Equal(ch.Paths, []string{"shared.txt"}) {
				t.Fatalf("ChangedSince after conflict resolve = %v", ch.Paths)
			}
			return &VerifyOutcome{Status: "passed", Passed: true}, nil
		},
	}})
	if err != nil {
		t.Fatalf("ResumeMerge resolved: %v", err)
	}
	if resumed.Status != MergeStatusMerged || !resumed.Pushed || resumed.ParentBranch != "main" {
		t.Fatalf("unexpected resumed result: %+v", resumed)
	}
	if pathExists(wt.WorktreePath) {
		t.Fatalf("worktree %s not cleaned up after resume", wt.WorktreePath)
	}
	if ms2, err := eng.GetMergeState(ctx, mainDir, wt.Branch); err != nil || ms2 != nil {
		t.Fatalf("expected MergeState deleted after resume, got %+v err=%v", ms2, err)
	}
	if len(turns.dones) != 1 || turns.dones[0].GaveUp || turns.dones[0].Commit != resumed.CommitSHA {
		t.Fatalf("unexpected turns.dones after resume: %+v", turns.dones)
	}
	gotContent, _ := os.ReadFile(filepath.Join(mainDir, "shared.txt"))
	if string(gotContent) != "line1\ncombined change\nline3\n" {
		t.Fatalf("unexpected main shared.txt content: %q", string(gotContent))
	}

	// Also verify ResumeMerge{Abort: true} cleanly aborts merge and releases turn.
	wtAbort, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-52",
		Fetch:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, wtAbort.WorktreePath, "shared.txt", "line1\nabort side\nline3\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wtAbort.WorktreePath,
		Files:       []string{"shared.txt"},
		TaskKey:     "PTM-52",
		TaskTitle:   "Abort candidate",
	}); err != nil {
		t.Fatal(err)
	}
	runGit(t, other, "pull", "--ff-only", "origin", "main")
	writeRepoFile(t, other, "shared.txt", "line1\nmain moved again\nline3\n")
	runGit(t, other, "add", "shared.txt")
	runGit(t, other, "commit", "-m", "PTM-49: move main")
	runGit(t, other, "push", "origin", "main")

	turnsAbort := &fakeTurnClient{yourTurn: true}
	cRes, err := eng.Merge(ctx, MergeOptions{
		WorktreeDir: wtAbort.WorktreePath,
		Agent:       "amber",
		TurnClient:  turnsAbort,
	})
	if err != nil || cRes.Status != MergeStatusConflict {
		t.Fatalf("expected conflict before abort, got res=%+v err=%v", cRes, err)
	}
	aRes, err := eng.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: MergeOptions{
		WorktreeDir: wtAbort.WorktreePath,
		TurnClient:  turnsAbort,
	}, Abort: true})
	if err != nil || aRes.Status != MergeStatusAborted {
		t.Fatalf("expected aborted status, got res=%+v err=%v", aRes, err)
	}
	stAfter, err := eng.Status(ctx, wtAbort.WorktreePath)
	if err != nil || stAfter.MergeInProgress || stAfter.Dirty {
		t.Fatalf("expected clean worktree after abort, got %+v err=%v", stAfter, err)
	}
	if len(turnsAbort.dones) != 1 || !turnsAbort.dones[0].GaveUp {
		t.Fatalf("expected GaveUp turn release on abort, got %+v", turnsAbort.dones)
	}
}

func TestMergeQueuedTurnAndDivergedParent(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)

	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-60",
		Fetch:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, wt.WorktreePath, "q.txt", "queued\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wt.WorktreePath,
		Files:       []string{"q.txt"},
		TaskKey:     "PTM-60",
		TaskTitle:   "Queued test",
	}); err != nil {
		t.Fatal(err)
	}

	// Queued turn returns MergeStatusQueued without merging or releasing anything.
	turns := &fakeTurnClient{yourTurn: false, ahead: []string{"sage"}}
	qRes, err := eng.Merge(ctx, MergeOptions{
		WorktreeDir: wt.WorktreePath,
		Agent:       "amber",
		TurnClient:  turns,
	})
	if err != nil {
		t.Fatalf("Merge queued: %v", err)
	}
	if qRes.Status != MergeStatusQueued || !slices.Equal(qRes.AheadOfYou, []string{"sage"}) {
		t.Fatalf("unexpected queued result: %+v", qRes)
	}
	if len(turns.dones) != 0 {
		t.Fatalf("queued turn should not call MergeDone: %+v", turns.dones)
	}

	// Diverged local/remote parent returns ErrDivergedParent and releases turn.
	other := filepath.Join(t.TempDir(), "other")
	runGit(t, "", "clone", bareDir, other)
	runGit(t, other, "config", "user.name", "Other")
	runGit(t, other, "config", "user.email", "other@example.com")
	writeRepoFile(t, other, "rem.txt", "remote commit\n")
	runGit(t, other, "add", "rem.txt")
	runGit(t, other, "commit", "-m", "remote commit")
	runGit(t, other, "push", "origin", "main")

	writeRepoFile(t, mainDir, "loc.txt", "local commit\n")
	runGit(t, mainDir, "add", "loc.txt")
	runGit(t, mainDir, "commit", "-m", "local diverging commit")

	turnsDiv := &fakeTurnClient{yourTurn: true}
	_, err = eng.Merge(ctx, MergeOptions{
		WorktreeDir: wt.WorktreePath,
		Agent:       "amber",
		TurnClient:  turnsDiv,
	})
	if CodeOf(err) != ErrDivergedParent {
		t.Fatalf("expected ErrDivergedParent, got %v", err)
	}
	if len(turnsDiv.dones) != 1 || !turnsDiv.dones[0].GaveUp {
		t.Fatalf("expected turn released on diverged parent, got %+v", turnsDiv.dones)
	}
}

func TestConflictPacketTruncationAndDeleteConflict(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)

	// Prepare bigfile.txt and delete-target.txt.
	var baseLines strings.Builder
	for i := 0; i < 150; i++ {
		baseLines.WriteString("common line\n")
	}
	writeRepoFile(t, mainDir, "bigfile.txt", baseLines.String())
	writeRepoFile(t, mainDir, "del.txt", "original\n")
	runGit(t, mainDir, "add", "bigfile.txt", "del.txt")
	runGit(t, mainDir, "commit", "-m", "add conflict test files")
	runGit(t, mainDir, "push", "origin", "main")

	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-61",
		Fetch:   true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var oursBig strings.Builder
	for i := 0; i < 150; i++ {
		oursBig.WriteString("ours line with payload\n")
	}
	writeRepoFile(t, wt.WorktreePath, "bigfile.txt", oursBig.String())
	if err := os.Remove(filepath.Join(wt.WorktreePath, "del.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wt.WorktreePath,
		Files:       []string{"bigfile.txt", "del.txt"},
		TaskKey:     "PTM-61",
		TaskTitle:   "Modify bigfile and delete del",
	}); err != nil {
		t.Fatal(err)
	}

	other := filepath.Join(t.TempDir(), "other")
	runGit(t, "", "clone", bareDir, other)
	runGit(t, other, "config", "user.name", "Other")
	runGit(t, other, "config", "user.email", "other@example.com")
	var theirsBig strings.Builder
	for i := 0; i < 150; i++ {
		theirsBig.WriteString("theirs line with payload\n")
	}
	writeRepoFile(t, other, "bigfile.txt", theirsBig.String())
	writeRepoFile(t, other, "del.txt", "theirs modified del\n")
	runGit(t, other, "add", "bigfile.txt", "del.txt")
	runGit(t, other, "commit", "-m", "other side changes")
	runGit(t, other, "push", "origin", "main")

	res, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if res.Status != MergeStatusConflict || res.Conflict == nil {
		t.Fatalf("expected conflict, got %+v", res)
	}
	byPath := map[string]ConflictFile{}
	for _, f := range res.Conflict.Files {
		byPath[f.Path] = f
	}
	bigCF, ok := byPath["bigfile.txt"]
	if !ok || !bigCF.Truncated || len(bigCF.Hunks) == 0 {
		t.Fatalf("expected truncated bigfile conflict hunk, got %+v", bigCF)
	}
	if got := strings.Count(bigCF.Hunks[0].Content, "\n") + 1; got > maxConflictHunkLines {
		t.Fatalf("hunk lines = %d, want <= %d", got, maxConflictHunkLines)
	}
	if _, ok := byPath["del.txt"]; !ok {
		t.Fatalf("expected del.txt in conflicted files: %+v", byPath)
	}

	// Resolve bigfile.txt on disk and keep del.txt deleted; ResumeMerge should git add bigfile and git rm del.txt.
	writeRepoFile(t, wt.WorktreePath, "bigfile.txt", "resolved bigfile\n")
	if err := os.Remove(filepath.Join(wt.WorktreePath, "del.txt")); err != nil {
		t.Fatal(err)
	}
	resumed, err := eng.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: MergeOptions{WorktreeDir: wt.WorktreePath}})
	if err != nil {
		t.Fatalf("ResumeMerge after DU conflict: %v", err)
	}
	if resumed.Status != MergeStatusMerged || !resumed.Pushed {
		t.Fatalf("unexpected resumed result: %+v", resumed)
	}
	if _, err := os.Stat(filepath.Join(mainDir, "del.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected del.txt deleted in mainDir, stat err=%v", err)
	}
}

// Resuming works in a repository without a remote, but a remote named by the caller must exist.
func TestResumeWithoutARemote(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, false)
	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-11"})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt.WorktreePath, "PTM-11", "README.md", "task\n")
	writeRepoFile(t, mainDir, "README.md", "main\n")
	runGit(t, mainDir, "commit", "-am", "main")
	mo := MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber"}
	if res, err := eng.Merge(ctx, mo); err != nil || res.Status != MergeStatusConflict {
		t.Fatalf("want a conflict: %+v %v", res, err)
	}
	writeRepoFile(t, wt.WorktreePath, "README.md", "both\n")
	named := mo
	named.Remote = "upstream"
	if res, err := eng.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: named}); CodeOf(err) != ErrRemoteFailed {
		t.Fatalf("a missing remote was accepted: %+v %v", res, err)
	}
	if res, err := eng.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: mo}); err != nil || res.Status != MergeStatusMerged {
		t.Fatalf("want it merged: %+v %v", res, err)
	}
}
