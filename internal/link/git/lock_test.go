package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// PTM-867: worktrees, commits, fetches, merges and landings of one repository at the same time,
// each from its own Engine as ptm-link does, never trip over each other's git locks.
func TestConcurrentOperationsOnOneRepository(t *testing.T) {
	mainDir, _ := newTestRepo(t, true)
	const agents, commits = 6, 3
	// Six agents under two parent tasks.
	parentOf := func(i int) string { return fmt.Sprintf("PTM-%d", 100+i%2) }
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for i := range agents {
		wg.Go(func() {
			ctx := t.Context()
			key, chain := fmt.Sprintf("PTM-%d", 200+i), anc(parentOf(i))
			wt, err := New().PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: key, Fetch: true, Ancestors: chain})
			if err != nil {
				errs <- fmt.Errorf("%s worktree: %w", key, err)
				return
			}
			for c := range commits {
				name := fmt.Sprintf("f%d-%d.txt", i, c)
				if err := os.WriteFile(filepath.Join(wt.WorktreePath, name), []byte(name), 0o644); err != nil {
					errs <- err
					return
				}
				if _, err := New().Commit(ctx, CommitOptions{WorktreeDir: wt.WorktreePath, Files: []string{name}, Message: name}); err != nil {
					errs <- fmt.Errorf("%s commit: %w", key, err)
				}
				if _, err := New().Fetch(ctx, mainDir, FetchOptions{}); err != nil {
					errs <- fmt.Errorf("%s fetch: %w", key, err)
				}
			}
			r, err := New().Merge(ctx, MergeOptions{WorktreeDir: wt.WorktreePath, Ancestors: chain})
			if err != nil {
				errs <- fmt.Errorf("%s merge: %w", key, err)
			} else if r.Status != MergeStatusMerged || r.CleanupWarning != "" {
				errs <- fmt.Errorf("%s merge: %+v", key, r)
			}
		})
	}
	wg.Wait()
	for p := range 2 {
		wg.Go(func() {
			r, err := New().Land(t.Context(), LandOptions{RepoDir: mainDir, TaskKey: fmt.Sprintf("PTM-%d", 100+p)})
			if err != nil || r.Status != MergeStatusMerged {
				errs <- fmt.Errorf("land %d: %+v %w", p, r, err)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for i := range agents {
		for c := range commits {
			name := fmt.Sprintf("f%d-%d.txt", i, c)
			if got := runGit(t, mainDir, "show", "main:"+name); got != name {
				t.Errorf("main:%s = %q", name, got)
			}
		}
	}
	if wts := runGit(t, mainDir, "worktree", "list"); strings.Count(wts, "\n") != 0 {
		t.Errorf("worktrees left behind:\n%s", wts)
	}
}

func TestRepoLockIsSharedByNestedOperationsOnly(t *testing.T) {
	mainDir, _ := newTestRepo(t, false)
	eng := New()
	ctx, unlock, err := eng.lockRepo(t.Context(), mainDir)
	if err != nil {
		t.Fatal(err)
	}
	inner, innerUnlock, err := eng.lockRepo(ctx, mainDir)
	if err != nil {
		t.Fatalf("an operation must be able to call another: %v", err)
	}
	innerUnlock()

	other := func() error {
		short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, u, err := New().lockRepo(short, mainDir)
		u()
		return err
	}
	if err := other(); CodeOf(err) != ErrRepoBusy || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("another operation got the lock, or a wrong error: %v", err)
	}
	if err := withoutRepoLock(inner, func(context.Context) error { return other() }); err != nil {
		t.Fatalf("the lock must be free meanwhile: %v", err)
	}
	if err := other(); CodeOf(err) != ErrRepoBusy {
		t.Fatalf("the lock must be taken again afterwards: %v", err)
	}
	unlock()
	if err := other(); err != nil {
		t.Fatalf("after unlock: %v", err)
	}
}

// Another ptm-link process holds the file lock.
func TestRepoLockHoldsBetweenProcesses(t *testing.T) {
	mainDir, _ := newTestRepo(t, false)
	eng := New()
	_, unlock, err := eng.lockRepo(t.Context(), mainDir)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	// A second open file stands for the second process: flock treats them alike.
	f, err := os.OpenFile(filepath.Join(mainDir, ".git", "ptm", "repo.lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, func() { f.Close() })
	start := time.Now()
	writeRepoFile(t, mainDir, "a.txt", "a")
	if _, err := eng.Commit(t.Context(), CommitOptions{WorktreeDir: mainDir, Files: []string{"a.txt"}, Message: "a"}); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited < 150*time.Millisecond {
		t.Errorf("Commit did not wait for the other process (%s)", waited)
	}
}

// The checks of a merge can take minutes: other agents must be able to commit meanwhile, and
// what is committed on the task branch itself in that time was not checked, so it does not land.
func TestRepositoryIsFreeWhileAMergeIsChecked(t *testing.T) {
	mainDir, _ := newTestRepo(t, true)
	wt, err := New().PrepareWorktree(t.Context(), PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-1"})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, New(), wt.WorktreePath, "PTM-1", "a.txt", "a\n")
	r, err := New().Merge(t.Context(), MergeOptions{WorktreeDir: wt.WorktreePath, Verify: func(context.Context, string, string) (*VerifyOutcome, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		writeRepoFile(t, wt.WorktreePath, "late.txt", "late\n")
		_, err := New().Commit(ctx, CommitOptions{WorktreeDir: wt.WorktreePath, Files: []string{"late.txt"}, Message: "late"})
		return &VerifyOutcome{Status: "passed", Passed: true}, err
	}})
	if err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("merge: %+v %v", r, err)
	}
	for _, ref := range []string{"main", "origin/main"} {
		if files := runGit(t, mainDir, "ls-tree", "--name-only", ref); !strings.Contains(files, "a.txt") || strings.Contains(files, "late.txt") {
			t.Errorf("%s holds %q, want the checked commit only", ref, files)
		}
	}
	if files := runGit(t, mainDir, "ls-tree", "--name-only", "ptm-1"); !strings.Contains(files, "late.txt") {
		t.Errorf("the late commit is lost: ptm-1 holds %q", files)
	}
}

func waitGone(t *testing.T, pidFile string) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		// A container without an init may keep it as a zombie.
		if out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output(); strings.HasPrefix(strings.TrimSpace(string(out)), "Z") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Errorf("process %d of the hook is still running", pid)
}

// A hook that hangs, and even ignores being asked to stop, ends with the command that ran it.
func TestTimeoutEndsTheWholeProcessGroup(t *testing.T) {
	defer func(d time.Duration) { stopGrace = d }(stopGrace)
	stopGrace = 300 * time.Millisecond
	mainDir, _ := newTestRepo(t, false)
	pidFile := filepath.Join(t.TempDir(), "pid")
	hook := "#!/bin/sh\ntrap '' TERM\necho $$ > '" + pidFile + "'\nwhile :; do sleep 1; done\n"
	if err := os.WriteFile(filepath.Join(mainDir, ".git", "hooks", "pre-commit"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, mainDir, "a.txt", "a")
	eng := New()
	eng.CmdTimeout = time.Second
	start := time.Now()
	if _, err := eng.Commit(t.Context(), CommitOptions{WorktreeDir: mainDir, Files: []string{"a.txt"}, Message: "a"}); err == nil {
		t.Fatal("the commit should have timed out")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("it took %s to give up", took)
	}
	waitGone(t, pidFile)
	if _, err := os.Stat(filepath.Join(mainDir, ".git", "index.lock")); err == nil {
		t.Error("index.lock was left behind, so every later commit would fail")
	}
}

// A process that a hook leaves in the background with git's output open does not hold up the
// command, or make a commit that succeeded look failed.
func TestBackgroundProcessOfAHookDoesNotBlock(t *testing.T) {
	defer func(d time.Duration) { stopGrace = d }(stopGrace)
	stopGrace = 300 * time.Millisecond
	mainDir, _ := newTestRepo(t, false)
	pidFile := filepath.Join(t.TempDir(), "pid")
	hook := "#!/bin/sh\nsleep 30 &\necho $! > '" + pidFile + "'\n"
	if err := os.WriteFile(filepath.Join(mainDir, ".git", "hooks", "post-commit"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	writeRepoFile(t, mainDir, "a.txt", "a")
	start := time.Now()
	if _, err := New().Commit(t.Context(), CommitOptions{WorktreeDir: mainDir, Files: []string{"a.txt"}, Message: "a"}); err != nil {
		t.Fatalf("the commit succeeded: %v", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the commit waited %s for the background process", took)
	}
}
