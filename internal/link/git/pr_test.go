package git

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeGH records gh calls and answers pr list / pr create.
type fakeGH struct {
	mu       sync.Mutex
	calls    [][]string
	listJSON string
	created  string
	err      error
}

func (f *fakeGH) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string(nil), args...))
	if f.err != nil {
		return nil, f.err
	}
	switch {
	case len(args) > 1 && args[0] == "pr" && args[1] == "list":
		if f.listJSON == "" {
			return []byte("[]"), nil
		}
		return []byte(f.listJSON), nil
	case len(args) > 1 && args[0] == "pr" && args[1] == "create":
		return []byte("Creating pull request...\n" + f.created + "\n"), nil
	}
	return nil, nil
}

func prTaskWorktree(t *testing.T, eng *Engine, mainDir, key, file string) *WorktreeResult {
	t.Helper()
	wt, err := eng.PrepareWorktree(context.Background(), PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: key, Fetch: true})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, wt.WorktreePath, file, "change for "+key+"\n")
	if _, err := eng.Commit(context.Background(), CommitOptions{WorktreeDir: wt.WorktreePath, Files: []string{file}, TaskKey: key, TaskTitle: "work"}); err != nil {
		t.Fatal(err)
	}
	return wt
}

func TestMergePRStrategyPushesBranchAndOpensPR(t *testing.T) {
	ctx := context.Background()
	gh := &fakeGH{created: "https://github.com/acme/widgets/pull/17"}
	eng := New()
	eng.RunGH = gh.run
	mainDir, bareDir := newTestRepo(t, true)
	origRemoteMain := runGit(t, bareDir, "rev-parse", "refs/heads/main")
	origLocalMain := runGit(t, mainDir, "rev-parse", "main")

	// Someone lands on origin/main meanwhile: pr mode still merges it into the task branch.
	other := filepath.Join(t.TempDir(), "other")
	wt := prTaskWorktree(t, eng, mainDir, "PTM-70", "pr.txt")
	runGit(t, "", "clone", bareDir, other)
	runGit(t, other, "config", "user.name", "Other")
	runGit(t, other, "config", "user.email", "other@example.com")
	writeRepoFile(t, other, "landed.txt", "landed\n")
	runGit(t, other, "add", "landed.txt")
	runGit(t, other, "commit", "-m", "landed")
	runGit(t, other, "push", "origin", "main")
	origRemoteMain = runGit(t, bareDir, "rev-parse", "refs/heads/main")

	turns := &fakeTurnClient{yourTurn: true}
	verified := false
	res, err := eng.Merge(ctx, MergeOptions{
		WorktreeDir: wt.WorktreePath, Agent: "amber", TurnClient: turns, Strategy: StrategyPR,
		PRTitle: "PTM-70: Add pr.txt", PRBody: "Task PTM-70",
		Verify: func(context.Context, string, string) (*VerifyOutcome, error) {
			verified = true
			return &VerifyOutcome{Status: "passed", Passed: true}, nil
		},
	})
	if err != nil {
		t.Fatalf("Merge pr: %v", err)
	}
	if res.Status != MergeStatusPROpened || res.PRNumber != 17 || res.PRRepo != "acme/widgets" || res.PRExisting || !res.Pushed {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !verified {
		t.Fatal("verify should run in pr mode")
	}
	if len(turns.starts) != 0 || len(turns.dones) != 0 {
		t.Fatalf("pr mode should not take a merge turn: starts=%v dones=%v", turns.starts, turns.dones)
	}
	if got := runGit(t, bareDir, "rev-parse", "refs/heads/main"); got != origRemoteMain {
		t.Fatalf("remote main moved to %s", got)
	}
	if got := runGit(t, mainDir, "rev-parse", "main"); got != origLocalMain {
		t.Fatalf("local main moved to %s", got)
	}
	if got := runGit(t, bareDir, "rev-parse", "refs/heads/"+wt.Branch); got != res.CommitSHA {
		t.Fatalf("remote task branch = %s, want %s", got, res.CommitSHA)
	}
	if _, _, err := eng.run(ctx, wt.WorktreePath, 0, nil, "merge-base", "--is-ancestor", origRemoteMain, "HEAD"); err != nil {
		t.Fatal("the task branch should contain the parent's new commit")
	}
	if !pathExists(wt.WorktreePath) {
		t.Fatal("pr mode should keep the worktree for review changes")
	}
	if len(gh.calls) != 2 {
		t.Fatalf("gh calls: %v", gh.calls)
	}
	create := strings.Join(gh.calls[1], " ")
	if !strings.Contains(create, "pr create --base main --head "+wt.Branch+" --title PTM-70: Add pr.txt --body Task PTM-70") {
		t.Fatalf("gh pr create args: %s", create)
	}

	// A second git_merge after review changes reuses the open PR.
	writeRepoFile(t, wt.WorktreePath, "pr.txt", "review fix\n")
	if _, err := eng.Commit(ctx, CommitOptions{WorktreeDir: wt.WorktreePath, Files: []string{"pr.txt"}, TaskKey: "PTM-70", TaskTitle: "fix"}); err != nil {
		t.Fatal(err)
	}
	gh.listJSON = `[{"number":17,"url":"https://github.com/acme/widgets/pull/17"}]`
	gh.calls = nil
	res2, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Strategy: StrategyPR})
	if err != nil {
		t.Fatalf("second Merge pr: %v", err)
	}
	if res2.Status != MergeStatusPROpened || !res2.PRExisting || res2.PRNumber != 17 || len(gh.calls) != 1 {
		t.Fatalf("second merge: %+v calls=%v", res2, gh.calls)
	}
	if got := runGit(t, bareDir, "rev-parse", "refs/heads/"+wt.Branch); got != res2.CommitSHA {
		t.Fatalf("remote task branch not updated: %s want %s", got, res2.CommitSHA)
	}
}

func TestMergePRStrategyRefusals(t *testing.T) {
	ctx := context.Background()

	// No remote: refused before anything is pushed.
	eng := New()
	eng.RunGH = (&fakeGH{}).run
	mainDir, _ := newTestRepo(t, false)
	wt := prTaskWorktree(t, eng, mainDir, "PTM-71", "a.txt")
	if _, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Strategy: StrategyPR}); CodeOf(err) != ErrRemoteFailed {
		t.Fatalf("no remote: err=%v", err)
	}

	// gh missing: GH_UNAVAILABLE.
	eng2 := New()
	eng2.RunGH = (&fakeGH{err: exec.ErrNotFound}).run
	mainDir2, _ := newTestRepo(t, true)
	wt2 := prTaskWorktree(t, eng2, mainDir2, "PTM-72", "b.txt")
	if _, err := eng2.Merge(ctx, MergeOptions{WorktreeDir: wt2.WorktreePath, Strategy: StrategyPR}); CodeOf(err) != ErrGHUnavailable {
		t.Fatalf("gh missing: err=%v", err)
	}

	// Unknown strategy.
	if _, err := eng2.Merge(ctx, MergeOptions{WorktreeDir: wt2.WorktreePath, Strategy: "squash"}); CodeOf(err) != ErrValidation {
		t.Fatalf("unknown strategy: err=%v", err)
	}
}

func TestMergePRStrategyConflictResumeOpensPR(t *testing.T) {
	ctx := context.Background()
	gh := &fakeGH{created: "https://github.com/acme/widgets/pull/5"}
	eng := New()
	eng.RunGH = gh.run
	mainDir, bareDir := newTestRepo(t, true)
	writeRepoFile(t, mainDir, "shared.txt", "one\ntwo\n")
	runGit(t, mainDir, "add", "shared.txt")
	runGit(t, mainDir, "commit", "-m", "shared")
	runGit(t, mainDir, "push", "origin", "main")
	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-73", Fetch: true})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, wt.WorktreePath, "shared.txt", "one\nours\n")
	if _, err := eng.Commit(ctx, CommitOptions{WorktreeDir: wt.WorktreePath, Files: []string{"shared.txt"}, TaskKey: "PTM-73", TaskTitle: "ours"}); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	runGit(t, "", "clone", bareDir, other)
	runGit(t, other, "config", "user.name", "Other")
	runGit(t, other, "config", "user.email", "other@example.com")
	writeRepoFile(t, other, "shared.txt", "one\ntheirs\n")
	runGit(t, other, "add", "shared.txt")
	runGit(t, other, "commit", "-m", "theirs")
	runGit(t, other, "push", "origin", "main")

	res, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Strategy: StrategyPR})
	if err != nil || res.Status != MergeStatusConflict {
		t.Fatalf("expected conflict, got %+v err=%v", res, err)
	}
	writeRepoFile(t, wt.WorktreePath, "shared.txt", "one\nours and theirs\n")
	res, err = eng.ResumeMerge(ctx, ResumeMergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Strategy: StrategyPR, PRTitle: "PTM-73: ours"})
	if err != nil {
		t.Fatalf("ResumeMerge pr: %v", err)
	}
	if res.Status != MergeStatusPROpened || res.PRNumber != 5 {
		t.Fatalf("resume result: %+v", res)
	}
	if got := runGit(t, bareDir, "rev-parse", "refs/heads/"+wt.Branch); got != res.CommitSHA {
		t.Fatalf("remote task branch = %s, want %s", got, res.CommitSHA)
	}
}

// PTM-534: under the pr strategy a child's pull request targets its parent task's
// integration branch, which is pushed first when only this clone has it; landing the
// parent opens a pull request from its branch to main.
func TestPRStrategyTargetsParentIntegrationBranch(t *testing.T) {
	ctx := context.Background()
	gh := &fakeGH{created: "https://github.com/acme/widgets/pull/21"}
	eng := New()
	eng.RunGH = gh.run
	mainDir, bareDir := newTestRepo(t, true)
	chain := anc("PTM-80")
	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-81", Fetch: true, Ancestors: chain})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, wt.WorktreePath, "PTM-81", "c.txt", "child\n")
	if eng.refExists(ctx, bareDir, "refs/heads/ptm-80") {
		t.Fatal("ptm-80 should not be on the remote yet")
	}
	res, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Strategy: StrategyPR, PRTitle: "PTM-81", Ancestors: chain})
	if err != nil || res.Status != MergeStatusPROpened || res.ParentBranch != "ptm-80" {
		t.Fatalf("child PR: %+v %v", res, err)
	}
	if !eng.refExists(ctx, bareDir, "refs/heads/ptm-80") {
		t.Fatal("ptm-80 was not pushed as the PR base")
	}
	var create []string
	for _, c := range gh.calls {
		if c[0] == "pr" && c[1] == "create" {
			create = c
		}
	}
	if i := slicesIndex(create, "--base"); i < 0 || create[i+1] != "ptm-80" {
		t.Fatalf("pr create = %v, want --base ptm-80", create)
	}

	// The PR merged on GitHub: ptm-80 has the child. Landing ptm-80 opens a PR into main.
	runGit(t, mainDir, "push", "origin", "ptm-81:ptm-80")
	gh.calls = nil
	gh.created = "https://github.com/acme/widgets/pull/22"
	lr, err := eng.Land(ctx, LandOptions{RepoDir: mainDir, TaskKey: "PTM-80", Strategy: StrategyPR, PRTitle: "PTM-80"})
	if err != nil || lr.Status != MergeStatusPROpened || lr.ParentBranch != "main" || lr.PRNumber != 22 {
		t.Fatalf("land PR: %+v %v", lr, err)
	}
	for _, c := range gh.calls {
		if c[0] == "pr" && c[1] == "create" {
			if i := slicesIndex(c, "--base"); i < 0 || c[i+1] != "main" || c[slicesIndex(c, "--head")+1] != "ptm-80" {
				t.Fatalf("land pr create = %v", c)
			}
		}
	}
	if runGit(t, bareDir, "rev-parse", "main") != runGit(t, mainDir, "rev-parse", "main") {
		t.Fatal("main moved under the pr strategy")
	}
}

func slicesIndex(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}
