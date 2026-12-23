package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ptm/internal/projpath"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || strippedGitEnv[k] || k == "GIT_CONFIG_GLOBAL" || k == "GIT_CONFIG_NOSYSTEM" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PAGER=cat",
		"GIT_EDITOR=false",
		"LC_ALL=C",
		"GIT_AUTHOR_NAME=Test Author",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test Author",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	cmd.Env = env
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s in %s: %v\nstderr: %s", strings.Join(args, " "), dir, err, stderr.String())
	}
	return strings.TrimSpace(out.String())
}

func writeRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newTestRepo(t *testing.T, withRemote bool) (mainDir, bareDir string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "")
	t.Setenv("GIT_AUTHOR_EMAIL", "")

	base := t.TempDir()
	mainDir = filepath.Join(base, "repo")
	runGit(t, "", "init", "-b", "main", mainDir)
	runGit(t, mainDir, "config", "user.name", "Test Author")
	runGit(t, mainDir, "config", "user.email", "test@example.com")
	writeRepoFile(t, mainDir, "README.md", "initial\n")
	runGit(t, mainDir, "add", "README.md")
	runGit(t, mainDir, "commit", "-m", "initial commit")

	if withRemote {
		bareDir = filepath.Join(base, "origin.git")
		runGit(t, "", "init", "--bare", bareDir)
		runGit(t, mainDir, "remote", "add", "origin", bareDir)
		runGit(t, mainDir, "push", "-u", "origin", "main")
		runGit(t, bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
		runGit(t, mainDir, "fetch", "origin")
		runGit(t, mainDir, "remote", "set-head", "origin", "-a")
	}
	return projpath.Resolve(mainDir), projpath.Resolve(bareDir)
}

func TestPrepareWorktreeFromMainAndNonMainParent(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)

	// Advance origin/main from another clone while local main stays 1 commit behind.
	otherClone := filepath.Join(t.TempDir(), "other")
	runGit(t, "", "clone", bareDir, otherClone)
	runGit(t, otherClone, "config", "user.name", "Other Dev")
	runGit(t, otherClone, "config", "user.email", "other@example.com")
	writeRepoFile(t, otherClone, "remote.txt", "from remote\n")
	runGit(t, otherClone, "add", "remote.txt")
	runGit(t, otherClone, "commit", "-m", "remote advance")
	runGit(t, otherClone, "push", "origin", "main")
	remoteMainSHA := runGit(t, otherClone, "rev-parse", "HEAD")

	res, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-271",
		Fetch:   true,
	})
	if err != nil {
		t.Fatalf("PrepareWorktree from main: %v", err)
	}
	if !res.Fetched || !res.ManagedWorktree || res.ReusedBranch || res.ReusedWorktree {
		t.Fatalf("unexpected flags: %+v", res)
	}
	if res.Branch != "ptm-271" || res.ParentBranch != "main" {
		t.Fatalf("got branch=%q parent=%q", res.Branch, res.ParentBranch)
	}
	if res.BaseCommit != remoteMainSHA || res.HeadCommit != remoteMainSHA {
		t.Fatalf("expected branch to start at remote main %s, got base=%s head=%s", remoteMainSHA, res.BaseCommit, res.HeadCommit)
	}

	// Persisted BranchRecord is readable from both main checkout and linked worktree.
	recFromMain, err := eng.GetBranchRecord(ctx, mainDir, "ptm-271")
	if err != nil || recFromMain == nil {
		t.Fatalf("GetBranchRecord from main: rec=%v err=%v", recFromMain, err)
	}
	recFromWt, err := eng.GetBranchRecord(ctx, res.WorktreePath, "ptm-271")
	if err != nil || recFromWt == nil {
		t.Fatalf("GetBranchRecord from worktree: rec=%v err=%v", recFromWt, err)
	}
	if recFromWt.ParentBranch != "main" || recFromWt.TaskKey != "PTM-271" || recFromWt.BaseCommit != remoteMainSHA {
		t.Fatalf("unexpected record: %+v", recFromWt)
	}
	byWt, err := eng.FindBranchRecordByWorktree(ctx, mainDir, res.WorktreePath)
	if err != nil || byWt == nil || byWt.Branch != "ptm-271" {
		t.Fatalf("FindBranchRecordByWorktree: rec=%v err=%v", byWt, err)
	}

	// Non-main parent branch: create feature/alpha and branch a task off it.
	runGit(t, mainDir, "checkout", "-b", "feature/alpha")
	writeRepoFile(t, mainDir, "feature.txt", "alpha work\n")
	runGit(t, mainDir, "add", "feature.txt")
	runGit(t, mainDir, "commit", "-m", "feature alpha commit")
	featureSHA := runGit(t, mainDir, "rev-parse", "HEAD")

	subRes, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-272",
		Branch:  "ptm-272-sub",
	})
	if err != nil {
		t.Fatalf("PrepareWorktree from feature/alpha: %v", err)
	}
	if subRes.ParentBranch != "feature/alpha" || subRes.BaseCommit != featureSHA {
		t.Fatalf("expected parent feature/alpha @ %s, got %+v", featureSHA, subRes)
	}

	allRecs, err := eng.ListBranchRecords(ctx, mainDir)
	if err != nil || len(allRecs) != 2 || allRecs[0].Branch != "ptm-271" || allRecs[1].Branch != "ptm-272-sub" {
		t.Fatalf("ListBranchRecords: recs=%+v err=%v", allRecs, err)
	}

	// Local-only repo without remote: Fetch: true during PrepareWorktree skips cleanly,
	// whereas direct Fetch with AllowMissingRemote=false returns ErrRemoteFailed.
	localOnly, _ := newTestRepo(t, false)
	localRes, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: localOnly,
		TaskKey: "PTM-900",
		Fetch:   true,
	})
	if err != nil {
		t.Fatalf("local-only PrepareWorktree: %v", err)
	}
	if localRes.Fetched {
		t.Fatalf("expected Fetched=false without remote, got true")
	}
	if _, err := eng.Fetch(ctx, localOnly, FetchOptions{}); CodeOf(err) != ErrRemoteFailed {
		t.Fatalf("expected ErrRemoteFailed for direct Fetch on missing remote, got %v", err)
	}
}

func TestPrepareWorktreeReuseAndT3Binding(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, true)

	// Start task from feature/parent, then switch mainDir to main and reuse the task worktree.
	runGit(t, mainDir, "checkout", "-b", "feature/parent")
	writeRepoFile(t, mainDir, "p.txt", "parent\n")
	runGit(t, mainDir, "add", "p.txt")
	runGit(t, mainDir, "commit", "-m", "parent commit")

	first, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-101",
	})
	if err != nil {
		t.Fatalf("first PrepareWorktree: %v", err)
	}
	writeRepoFile(t, first.WorktreePath, "task.txt", "checkpoint 1\n")
	runGit(t, first.WorktreePath, "add", "task.txt")
	runGit(t, first.WorktreePath, "commit", "-m", "checkpoint 1")
	taskTip := runGit(t, first.WorktreePath, "rev-parse", "HEAD")

	runGit(t, mainDir, "checkout", "main")
	reused, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-101",
	})
	if err != nil {
		t.Fatalf("reuse PrepareWorktree: %v", err)
	}
	if !reused.ReusedBranch || !reused.ReusedWorktree || reused.WorktreePath != first.WorktreePath {
		t.Fatalf("expected reused worktree+branch, got %+v", reused)
	}
	if reused.ParentBranch != "feature/parent" {
		t.Fatalf("expected preserved parent feature/parent, got %q", reused.ParentBranch)
	}

	// Simulate manually deleted worktree directory: PrepareWorktree prunes stale ref and re-attaches branch.
	if err := os.RemoveAll(first.WorktreePath); err != nil {
		t.Fatal(err)
	}
	reattached, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-101",
	})
	if err != nil {
		t.Fatalf("reattach after manual deletion: %v", err)
	}
	if !reattached.ReusedBranch || reattached.ReusedWorktree {
		t.Fatalf("expected ReusedBranch=true, ReusedWorktree=false, got %+v", reattached)
	}
	if reattached.HeadCommit != taskTip || reattached.ParentBranch != "feature/parent" {
		t.Fatalf("lost branch tip or parent: tip=%s got=%+v", taskTip, reattached)
	}

	// Pre-existing T3-style linked worktree binding.
	t3Path := filepath.Join(t.TempDir(), "t3-wt")
	runGit(t, mainDir, "worktree", "add", "-b", "t3-feature", t3Path, "main")
	bound, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir:      t3Path,
		TaskKey:      "PTM-102",
		BindExisting: true,
	})
	if err != nil {
		t.Fatalf("BindExisting T3 worktree: %v", err)
	}
	if bound.ManagedWorktree || !bound.ReusedWorktree || !bound.ReusedBranch {
		t.Fatalf("expected ManagedWorktree=false, ReusedWorktree=true, ReusedBranch=true: %+v", bound)
	}
	if bound.Branch != "t3-feature" || bound.ParentBranch != "main" {
		t.Fatalf("unexpected bound branch/parent: %+v", bound)
	}

	// Detached T3 worktree: dirty fails branch switch, clean creates task branch.
	detPath := filepath.Join(t.TempDir(), "t3-detached")
	runGit(t, mainDir, "worktree", "add", "--detach", detPath, "main")
	writeRepoFile(t, detPath, "dirty.txt", "dirty\n")
	if _, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir:      detPath,
		Branch:       "ptm-103",
		BindExisting: true,
	}); CodeOf(err) != ErrDirtyTree {
		t.Fatalf("expected ErrDirtyTree switching detached dirty worktree, got %v", err)
	}
	_ = os.Remove(filepath.Join(detPath, "dirty.txt"))
	boundDet, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir:      detPath,
		TaskKey:      "PTM-103",
		BindExisting: true,
	})
	if err != nil {
		t.Fatalf("BindExisting clean detached worktree: %v", err)
	}
	if boundDet.ManagedWorktree || boundDet.Branch != "ptm-103" || boundDet.ReusedBranch {
		t.Fatalf("unexpected detached bind result: %+v", boundDet)
	}

	// Error checks: branch checked out in main, invalid branch, detached main HEAD, unborn, non-git.
	if _, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, Branch: "main"}); CodeOf(err) != ErrBranchInUse {
		t.Fatalf("expected ErrBranchInUse for main, got %v", err)
	}
	for _, bad := range []string{"-bad", "bad..name"} {
		if _, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, Branch: bad}); CodeOf(err) != ErrInvalidRef {
			t.Fatalf("expected ErrInvalidRef for %q, got %v", bad, err)
		}
	}
	runGit(t, mainDir, "checkout", "--detach", "HEAD")
	if _, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, Branch: "ptm-det"}); CodeOf(err) != ErrDetachedHead {
		t.Fatalf("expected ErrDetachedHead, got %v", err)
	}

	unbornDir := filepath.Join(t.TempDir(), "unborn")
	runGit(t, "", "init", "-b", "main", unbornDir)
	if _, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: unbornDir, Branch: "ptm-1"}); CodeOf(err) != ErrUnbornRepo {
		t.Fatalf("expected ErrUnbornRepo, got %v", err)
	}
	if _, err := eng.InspectRepo(ctx, t.TempDir()); CodeOf(err) != ErrNotGitRepo {
		t.Fatalf("expected ErrNotGitRepo, got %v", err)
	}
}

func TestStatusAndDirtyTreeDetection(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, false)

	writeRepoFile(t, mainDir, "staged.txt", "base\n")
	writeRepoFile(t, mainDir, "unstaged.txt", "base\n")
	writeRepoFile(t, mainDir, "deleted.txt", "gone\n")
	writeRepoFile(t, mainDir, "old name.txt", "rename me\n")
	writeRepoFile(t, mainDir, "conflict.txt", "base\n")
	runGit(t, mainDir, "add", ".")
	runGit(t, mainDir, "commit", "-m", "fixture files")

	st, err := eng.Status(ctx, mainDir)
	if err != nil {
		t.Fatalf("clean Status: %v", err)
	}
	if st.Dirty || len(st.ChangedPaths()) != 0 {
		t.Fatalf("expected clean tree, got %+v", st)
	}

	// Create staged, unstaged, deleted, renamed (with spaces), and nested untracked changes.
	writeRepoFile(t, mainDir, "staged.txt", "staged edit\n")
	runGit(t, mainDir, "add", "staged.txt")
	runGit(t, mainDir, "mv", "old name.txt", "new name.txt")
	writeRepoFile(t, mainDir, "unstaged.txt", "unstaged edit\n")
	if err := os.Remove(filepath.Join(mainDir, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, mainDir, "sub/dir/new.txt", "untracked\n")

	st, err = eng.Status(ctx, mainDir)
	if err != nil {
		t.Fatalf("dirty Status: %v", err)
	}
	if !st.Dirty {
		t.Fatal("expected Dirty=true")
	}
	if !slices.ContainsFunc(st.Staged, func(c FileChange) bool { return c.Path == "new name.txt" && c.OrigPath == "old name.txt" }) {
		t.Fatalf("expected staged rename with spaces in %+v", st.Staged)
	}
	if !slices.ContainsFunc(st.Staged, func(c FileChange) bool { return c.Path == "staged.txt" }) {
		t.Fatalf("expected staged.txt in %+v", st.Staged)
	}
	if !slices.ContainsFunc(st.Unstaged, func(c FileChange) bool { return c.Path == "unstaged.txt" }) ||
		!slices.ContainsFunc(st.Unstaged, func(c FileChange) bool { return c.Path == "deleted.txt" }) {
		t.Fatalf("expected unstaged.txt and deleted.txt in %+v", st.Unstaged)
	}
	if !slices.Contains(st.Untracked, "sub/dir/new.txt") {
		t.Fatalf("expected nested untracked file in %+v", st.Untracked)
	}

	// Test merge conflict detection in a separate clean repo.
	cDir, _ := newTestRepo(t, false)
	writeRepoFile(t, cDir, "conflict.txt", "base\n")
	runGit(t, cDir, "add", "conflict.txt")
	runGit(t, cDir, "commit", "-m", "base conflict file")
	runGit(t, cDir, "checkout", "-b", "side")
	writeRepoFile(t, cDir, "conflict.txt", "side change\n")
	runGit(t, cDir, "commit", "-am", "side edit")
	runGit(t, cDir, "checkout", "main")
	writeRepoFile(t, cDir, "conflict.txt", "main change\n")
	runGit(t, cDir, "commit", "-am", "main edit")

	mergeCmd := exec.Command("git", "-C", cDir, "merge", "side")
	_ = mergeCmd.Run() // expected non-zero due to conflict
	cst, err := eng.Status(ctx, cDir)
	if err != nil {
		t.Fatalf("conflict Status: %v", err)
	}
	if !cst.Dirty || !cst.MergeInProgress || !slices.Contains(cst.Conflicted, "conflict.txt") {
		t.Fatalf("expected MergeInProgress and Conflicted conflict.txt, got %+v", cst)
	}
}

func TestCommitScopedStagingMultipleCheckpoints(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, false)

	writeRepoFile(t, mainDir, ".gitignore", "*.ignored\n")
	writeRepoFile(t, mainDir, "a.go", "package p\n")
	writeRepoFile(t, mainDir, "b.go", "package p\n")
	writeRepoFile(t, mainDir, "mod.go", "package p\n")
	writeRepoFile(t, mainDir, "del.go", "package p\n")
	writeRepoFile(t, mainDir, "staged_del.go", "package p\n")
	writeRepoFile(t, mainDir, "unrelated.go", "package p\n")
	runGit(t, mainDir, "add", ".")
	runGit(t, mainDir, "commit", "-m", "seed repo")

	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-271",
	})
	if err != nil {
		t.Fatalf("PrepareWorktree: %v", err)
	}
	dir := wt.WorktreePath

	// Refuse empty Files and AgentFiles (no blind git add -A).
	writeRepoFile(t, dir, "a.go", "package p // cp1\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: dir,
		TaskKey:     "PTM-271",
		TaskTitle:   "checkpoint one",
	}); CodeOf(err) != ErrValidation {
		t.Fatalf("expected ErrValidation when no scope provided, got %v", err)
	}

	// Checkpoint 1 with default message '<KEY>: <title>' leaving b.go and stray.txt dirty.
	writeRepoFile(t, dir, "b.go", "package p // cp2\n")
	writeRepoFile(t, dir, "stray.txt", "do not commit\n")
	res1, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: dir,
		Files:       []string{"a.go"},
		TaskKey:     "PTM-271",
		TaskTitle:   "checkpoint one",
	})
	if err != nil {
		t.Fatalf("checkpoint 1: %v", err)
	}
	if res1.Message != "PTM-271: checkpoint one" {
		t.Fatalf("unexpected default message: %q", res1.Message)
	}
	if !slices.Equal(res1.Files, []string{"a.go"}) {
		t.Fatalf("expected only a.go committed, got %v", res1.Files)
	}
	if !slices.Equal(res1.Remaining, []string{"b.go", "stray.txt"}) {
		t.Fatalf("expected b.go and stray.txt remaining, got %v", res1.Remaining)
	}

	// Checkpoint 2 via AgentFiles containing already-committed a.go + dirty b.go.
	res2, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: dir,
		AgentFiles:  []string{"a.go", "b.go"},
		Message:     "PTM-271: checkpoint two",
	})
	if err != nil {
		t.Fatalf("checkpoint 2: %v", err)
	}
	if !slices.Equal(res2.Files, []string{"b.go"}) || !slices.Equal(res2.Remaining, []string{"stray.txt"}) {
		t.Fatalf("unexpected checkpoint 2 result: %+v", res2)
	}

	// Re-committing clean AgentFiles returns ErrNothingToCommit even with stray.txt present.
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: dir,
		AgentFiles:  []string{"a.go", "b.go"},
		Message:     "PTM-271: empty",
	}); CodeOf(err) != ErrNothingToCommit {
		t.Fatalf("expected ErrNothingToCommit, got %v", err)
	}

	// Scoped commit with modified + untracked + deleted files while unrelated.go is ALREADY staged.
	writeRepoFile(t, dir, "unrelated.go", "package p // staged elsewhere\n")
	runGit(t, dir, "add", "unrelated.go")
	writeRepoFile(t, dir, "mod.go", "package p // modified\n")
	writeRepoFile(t, dir, "new.go", "package p // new\n")
	if err := os.Remove(filepath.Join(dir, "del.go")); err != nil {
		t.Fatal(err)
	}

	res3, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: dir,
		Files:       []string{"mod.go", "new.go", "del.go"},
		Message:     "PTM-271: scoped with unrelated staged",
	})
	if err != nil {
		t.Fatalf("scoped commit with unrelated staged: %v", err)
	}
	if !slices.Equal(res3.Files, []string{"del.go", "mod.go", "new.go"}) {
		t.Fatalf("unexpected committed files: %v", res3.Files)
	}
	if !slices.Equal(res3.Remaining, []string{"stray.txt", "unrelated.go"}) {
		t.Fatalf("unexpected remaining files: %v", res3.Remaining)
	}
	postSt, err := eng.Status(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(postSt.Staged, func(c FileChange) bool { return c.Path == "unrelated.go" }) {
		t.Fatalf("expected unrelated.go to remain staged in index, got %+v", postSt.Staged)
	}

	// Already-staged deletion (`D `) commits cleanly without git add failing.
	runGit(t, dir, "rm", "staged_del.go")
	res4, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: dir,
		Files:       []string{"staged_del.go"},
		Message:     "PTM-271: commit staged deletion",
	})
	if err != nil {
		t.Fatalf("staged deletion commit: %v", err)
	}
	if !slices.Equal(res4.Files, []string{"staged_del.go"}) {
		t.Fatalf("expected staged_del.go committed, got %v", res4.Files)
	}

	// Invalid paths and ignored files.
	writeRepoFile(t, dir, "skip.ignored", "ignored\n")
	for _, badPath := range []string{"../outside.txt", ".git/config", "does_not_exist.go", "skip.ignored", "*.go"} {
		if _, err := eng.Commit(ctx, CommitOptions{
			WorktreeDir: dir,
			Files:       []string{badPath},
			Message:     "bad path",
		}); CodeOf(err) != ErrInvalidPath {
			t.Fatalf("expected ErrInvalidPath for %q, got %v", badPath, err)
		}
	}
}

func TestCommitAuthorValidation(t *testing.T) {
	ctx := context.Background()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "")
	t.Setenv("GIT_AUTHOR_EMAIL", "")

	repoDir := projpath.Resolve(filepath.Join(t.TempDir(), "no-author"))
	runGit(t, "", "init", "-b", "main", repoDir)
	writeRepoFile(t, repoDir, "README.md", "hello\n")
	runGit(t, repoDir, "add", "README.md")
	// Use runGit for seed commit (passes env author), leaving git config user.name/email unset.
	runGit(t, repoDir, "commit", "-m", "init")

	eng := New()
	eng.Getenv = func(string) string { return "" }

	writeRepoFile(t, repoDir, "work.txt", "new work\n")

	// Missing author fails before staging anything.
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: repoDir,
		Files:       []string{"work.txt"},
		Message:     "should fail missing author",
	}); CodeOf(err) != ErrMissingAuthor {
		t.Fatalf("expected ErrMissingAuthor, got %v", err)
	}
	st, err := eng.Status(ctx, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Staged) != 0 {
		t.Fatalf("index should stay clean after ErrMissingAuthor, got %+v", st.Staged)
	}

	// Reject malformed and auto-detected .(none) emails.
	for _, bad := range []Author{
		{Name: "Bot", Email: "LiveAtBushHall@music-pi.(none)"},
		{Name: "Bot", Email: "not-an-email"},
		{Name: "Bot\nEvil", Email: "bot@example.com"},
	} {
		if _, err := eng.Commit(ctx, CommitOptions{
			WorktreeDir: repoDir,
			Files:       []string{"work.txt"},
			Message:     "bad author",
			Author:      bad,
		}); CodeOf(err) != ErrMissingAuthor {
			t.Fatalf("expected ErrMissingAuthor for %+v, got %v", bad, err)
		}
	}

	// Explicit validated Author succeeds and writes exact git author.
	res, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: repoDir,
		Files:       []string{"work.txt"},
		Message:     "PTM-271: explicit author",
		Author:      Author{Name: "Explicit Bot", Email: "bot@example.com"},
	})
	if err != nil {
		t.Fatalf("commit with explicit Author: %v", err)
	}
	if res.Author.Name != "Explicit Bot" || res.Author.Email != "bot@example.com" {
		t.Fatalf("unexpected result author: %+v", res.Author)
	}
	gotIdent := runGit(t, repoDir, "log", "-1", "--format=%an <%ae>")
	if gotIdent != "Explicit Bot <bot@example.com>" {
		t.Fatalf("git log author = %q", gotIdent)
	}
}

func TestCommitSecretRejection(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, false)

	// Commit a leaked .env file using SkipSecretCheck first so we can verify deleting it is allowed.
	writeRepoFile(t, mainDir, "leaked.env", "FOO=bar\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir:     mainDir,
		Files:           []string{"leaked.env"},
		Message:         "seed leaked env",
		SkipSecretCheck: true,
	}); err != nil {
		t.Fatalf("seed leaked.env: %v", err)
	}

	// Secret filenames must be rejected without touching the index.
	for _, fname := range []string{".env", ".env.production", "server.key", "cert.pem", "id_rsa", "credentials.json"} {
		writeRepoFile(t, mainDir, fname, "dummy=1\n")
		_, err := eng.Commit(ctx, CommitOptions{
			WorktreeDir: mainDir,
			Files:       []string{fname},
			Message:     "try secret file",
		})
		if CodeOf(err) != ErrSecretDetected {
			t.Fatalf("expected ErrSecretDetected for %s, got %v", fname, err)
		}
		st, _ := eng.Status(ctx, mainDir)
		if len(st.Staged) != 0 {
			t.Fatalf("index modified on rejected secret file %s: %+v", fname, st.Staged)
		}
		_ = os.Remove(filepath.Join(mainDir, fname))
	}

	// Secret content patterns (constructed dynamically so source has no raw secret literals).
	secretSamples := []struct {
		name  string
		value string
		rule  string
	}{
		{"pem.txt", "-----BEGIN " + "PRIVATE KEY-----\nABC\n", "private_key"},
		{"ptm.txt", "token = \"" + "ptm_" + strings.Repeat("a", 64) + "\"\n", "ptm_token"},
		{"ptmw.txt", "token = \"" + "ptm_" + "w_" + strings.Repeat("a", 64) + "\"\n", "ptm_token"},
		{"aws.txt", "key=" + "AKIA" + "IOSFODNN7EXAMPLE\n", "aws_access_key"},
		{"gh.txt", "tok=" + "ghp_" + strings.Repeat("A1b2", 9) + "\n", "github_token"},
		{"ant.txt", "key=" + "sk-" + "ant-" + strings.Repeat("x9", 12) + "\n", "anthropic_key"},
	}
	for _, s := range secretSamples {
		writeRepoFile(t, mainDir, s.name, s.value)
		_, err := eng.Commit(ctx, CommitOptions{
			WorktreeDir: mainDir,
			Files:       []string{s.name},
			Message:     "try secret content",
		})
		if CodeOf(err) != ErrSecretDetected {
			t.Fatalf("expected ErrSecretDetected for %s, got %v", s.name, err)
		}
		var ge *Error
		if !errors.As(err, &ge) || len(ge.Findings) == 0 || ge.Findings[0].Rule != s.rule {
			t.Fatalf("expected rule %s in findings, got %+v", s.rule, err)
		}
		if strings.Contains(err.Error(), strings.TrimSpace(s.value)) {
			t.Fatalf("error message leaked secret value for %s: %q", s.name, err.Error())
		}
		st, _ := eng.Status(ctx, mainDir)
		if len(st.Staged) != 0 {
			t.Fatalf("index modified on rejected secret content %s", s.name)
		}
		_ = os.Remove(filepath.Join(mainDir, s.name))
	}

	// .env.example and deleting a previously committed secret file are both allowed.
	writeRepoFile(t, mainDir, ".env.example", "PORT=8080\n")
	if err := os.Remove(filepath.Join(mainDir, "leaked.env")); err != nil {
		t.Fatal(err)
	}
	res, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: mainDir,
		Files:       []string{".env.example", "leaked.env"},
		Message:     "allow example and delete leaked env",
	})
	if err != nil {
		t.Fatalf("expected .env.example + deleted secret commit to succeed, got %v", err)
	}
	if !slices.Equal(res.Files, []string{".env.example", "leaked.env"}) {
		t.Fatalf("unexpected committed files: %v", res.Files)
	}
}

func TestTeardownCleanDirtyUnmergedAndUnmanaged(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, false)

	// Refuses tearing down MainRoot.
	if _, err := eng.Teardown(ctx, TeardownOptions{
		RepoDir:      mainDir,
		WorktreePath: mainDir,
	}); CodeOf(err) != ErrWorktreeMismatch {
		t.Fatalf("expected ErrWorktreeMismatch on MainRoot, got %v", err)
	}

	// Case 1: Dirty worktree and unmerged branch checks, then clean merged teardown into main.
	wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-401",
	})
	if err != nil {
		t.Fatalf("PrepareWorktree PTM-401: %v", err)
	}
	writeRepoFile(t, wt.WorktreePath, "feat.go", "package p\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: wt.WorktreePath,
		Files:       []string{"feat.go"},
		Message:     "PTM-401: feat",
	}); err != nil {
		t.Fatal(err)
	}

	// Dirty worktree refused.
	writeRepoFile(t, wt.WorktreePath, "untracked.txt", "wip\n")
	if _, err := eng.Teardown(ctx, TeardownOptions{
		RepoDir: mainDir,
		Branch:  "ptm-401",
	}); CodeOf(err) != ErrWorktreeDirty {
		t.Fatalf("expected ErrWorktreeDirty, got %v", err)
	}
	_ = os.Remove(filepath.Join(wt.WorktreePath, "untracked.txt"))

	// Clean worktree with unmerged branch refused without removing worktree.
	if _, err := eng.Teardown(ctx, TeardownOptions{
		RepoDir: mainDir,
		Branch:  "ptm-401",
	}); CodeOf(err) != ErrUnmergedBranch {
		t.Fatalf("expected ErrUnmergedBranch, got %v", err)
	}
	if _, err := os.Stat(wt.WorktreePath); err != nil {
		t.Fatalf("worktree should still exist after ErrUnmergedBranch: %v", err)
	}

	// Merge into main, then teardown cleanly and verify idempotency.
	runGit(t, mainDir, "merge", "--ff-only", "ptm-401")
	td, err := eng.Teardown(ctx, TeardownOptions{
		RepoDir: mainDir,
		Branch:  "ptm-401",
	})
	if err != nil {
		t.Fatalf("clean Teardown: %v", err)
	}
	if !td.WorktreeRemoved || !td.BranchDeleted || !td.RecordRemoved || td.UnmanagedSkipped {
		t.Fatalf("unexpected TeardownResult: %+v", td)
	}
	if _, err := os.Stat(wt.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected worktree dir removed, got err=%v", err)
	}
	if eng.refExists(ctx, mainDir, "refs/heads/ptm-401") {
		t.Fatal("expected branch ptm-401 deleted")
	}
	rec, err := eng.GetBranchRecord(ctx, mainDir, "ptm-401")
	if err != nil || rec != nil {
		t.Fatalf("expected nil record after teardown, got rec=%v err=%v", rec, err)
	}
	// Second call is idempotent.
	tdAgain, err := eng.Teardown(ctx, TeardownOptions{
		RepoDir:      mainDir,
		Branch:       "ptm-401",
		WorktreePath: wt.WorktreePath,
	})
	if err != nil {
		t.Fatalf("idempotent Teardown: %v", err)
	}
	if tdAgain.WorktreeRemoved || tdAgain.BranchDeleted || tdAgain.RecordRemoved {
		t.Fatalf("expected all false on idempotent second teardown, got %+v", tdAgain)
	}

	// Case 2: Non-main parent branch (feature/alpha) while MainRoot stays on main.
	runGit(t, mainDir, "checkout", "-b", "feature/alpha")
	writeRepoFile(t, mainDir, "alpha.txt", "alpha\n")
	runGit(t, mainDir, "add", "alpha.txt")
	runGit(t, mainDir, "commit", "-m", "alpha base")

	subWt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-402",
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, subWt.WorktreePath, "sub.txt", "sub\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: subWt.WorktreePath,
		Files:       []string{"sub.txt"},
		Message:     "PTM-402: sub",
	}); err != nil {
		t.Fatal(err)
	}
	// Merge ptm-402 into feature/alpha (in a temp worktree or by fast-forwarding feature/alpha),
	// then switch mainDir back to main (which does NOT contain ptm-402).
	runGit(t, mainDir, "merge", "--ff-only", "ptm-402")
	runGit(t, mainDir, "checkout", "main")
	tdSub, err := eng.Teardown(ctx, TeardownOptions{
		RepoDir: mainDir,
		Branch:  "ptm-402",
	})
	if err != nil {
		t.Fatalf("Teardown merged into non-main parent branch: %v", err)
	}
	if !tdSub.WorktreeRemoved || !tdSub.BranchDeleted || tdSub.ParentBranch != "feature/alpha" {
		t.Fatalf("unexpected non-main parent teardown result: %+v", tdSub)
	}

	// Case 3: Force=true removes dirty worktree and unmerged branch.
	forceWt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir: mainDir,
		TaskKey: "PTM-403",
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, forceWt.WorktreePath, "u.txt", "unmerged\n")
	if _, err := eng.Commit(ctx, CommitOptions{
		WorktreeDir: forceWt.WorktreePath,
		Files:       []string{"u.txt"},
		Message:     "PTM-403: unmerged",
	}); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, forceWt.WorktreePath, "dirty.txt", "dirty\n")
	tdForce, err := eng.Teardown(ctx, TeardownOptions{
		RepoDir: mainDir,
		Branch:  "ptm-403",
		Force:   true,
	})
	if err != nil {
		t.Fatalf("Force teardown: %v", err)
	}
	if !tdForce.WorktreeRemoved || !tdForce.BranchDeleted {
		t.Fatalf("expected Force teardown to remove worktree and branch: %+v", tdForce)
	}

	// Case 4: Unmanaged T3 worktree leaves worktree & branch untouched unless RemoveUnmanaged=true.
	t3Path := projpath.Resolve(filepath.Join(t.TempDir(), "t3-ext"))
	runGit(t, mainDir, "worktree", "add", "-b", "t3-ext-branch", t3Path, "main")
	if _, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{
		RepoDir:      t3Path,
		TaskKey:      "PTM-404",
		BindExisting: true,
	}); err != nil {
		t.Fatal(err)
	}
	tdSkip, err := eng.Teardown(ctx, TeardownOptions{
		RepoDir:      mainDir,
		WorktreePath: t3Path,
	})
	if err != nil {
		t.Fatalf("Teardown unmanaged skip: %v", err)
	}
	if !tdSkip.UnmanagedSkipped || tdSkip.RecordRemoved || tdSkip.WorktreeRemoved || tdSkip.BranchDeleted {
		t.Fatalf("unexpected unmanaged skip result: %+v", tdSkip)
	}
	if _, err := os.Stat(t3Path); err != nil {
		t.Fatalf("unmanaged worktree should remain on disk: %v", err)
	}
	if !eng.refExists(ctx, mainDir, "refs/heads/t3-ext-branch") {
		t.Fatal("unmanaged branch should remain")
	}

	tdRemoveUnmanaged, err := eng.Teardown(ctx, TeardownOptions{
		RepoDir:         mainDir,
		WorktreePath:    t3Path,
		Branch:          "t3-ext-branch",
		RemoveUnmanaged: true,
	})
	if err != nil {
		t.Fatalf("Teardown RemoveUnmanaged=true: %v", err)
	}
	if !tdRemoveUnmanaged.WorktreeRemoved || !tdRemoveUnmanaged.BranchDeleted {
		t.Fatalf("expected RemoveUnmanaged=true to remove worktree & branch: %+v", tdRemoveUnmanaged)
	}
}

// File names are paths, not patterns, to every command the engine gives them to (PTM-906).
func TestCommitTakesFileNamesLiterally(t *testing.T) {
	ctx := context.Background()
	eng := New()
	dir, _ := newTestRepo(t, false)
	files := []string{"app/[id]/page.tsx", "app/i/page.tsx", "app/d/page.tsx", ":x.txt", "x.txt", "staged.txt"}
	for _, f := range files {
		writeRepoFile(t, dir, f, "one\n")
	}
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-m", "files")
	// The user's own hooks see an ordinary git environment.
	hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\n[ -z \"$GIT_LITERAL_PATHSPECS\" ]\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	for round, stageOther := range []bool{false, true} {
		for _, f := range files {
			writeRepoFile(t, dir, f, fmt.Sprintf("round %d\n", round))
		}
		if stageOther { // makes the engine use git commit --only
			runGit(t, dir, "add", "staged.txt")
		}
		for _, f := range []string{"app/[id]/page.tsx", ":x.txt"} {
			res, err := eng.Commit(ctx, CommitOptions{WorktreeDir: dir, Files: []string{f}, Message: "commit " + f})
			if err != nil {
				t.Fatalf("commit %s: %v", f, err)
			}
			if len(res.Files) != 1 || res.Files[0] != f {
				t.Fatalf("commit of %s (other staged: %v) took %q", f, stageOther, res.Files)
			}
		}
		runGit(t, dir, "add", "-A")
		runGit(t, dir, "commit", "-m", "the rest")
	}

	// A new file and an ignored one, both with names git would read as pathspec magic.
	writeRepoFile(t, dir, ":new.txt", "new\n")
	writeRepoFile(t, dir, "new.txt", "new\n")
	if res, err := eng.Commit(ctx, CommitOptions{WorktreeDir: dir, Files: []string{":new.txt"}, Message: "new"}); err != nil || len(res.Files) != 1 || res.Files[0] != ":new.txt" {
		t.Fatalf("new file: %+v %v", res, err)
	}
	writeRepoFile(t, dir, ".git/info/exclude", ":ignored.txt\n")
	writeRepoFile(t, dir, ":ignored.txt", "x\n")
	var gitErr *Error
	if _, err := eng.Commit(ctx, CommitOptions{WorktreeDir: dir, Files: []string{":ignored.txt"}, Message: "ignored"}); !errors.As(err, &gitErr) || gitErr.Code != ErrInvalidPath {
		t.Fatalf("ignored file: %v", err)
	}
}
