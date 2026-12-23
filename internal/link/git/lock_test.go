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
	eng.HookTimeout = time.Second
	start := time.Now()
	_, err := eng.Commit(t.Context(), CommitOptions{WorktreeDir: mainDir, Files: []string{"a.txt"}, Message: "a"})
	if err == nil {
		t.Fatal("the commit should have timed out")
	}
	for _, want := range []string{"git commit", "1s", "hook"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, err)
		}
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

// writeHook installs an executable git hook in the repository at mainDir.
func writeHook(t *testing.T, mainDir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(mainDir, ".git", "hooks", name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// The limit for ordinary git commands does not cut short a commit whose hook runs a while.
func TestHooksHaveTheirOwnLimit(t *testing.T) {
	mainDir, _ := newTestRepo(t, false)
	writeHook(t, mainDir, "pre-commit", "sleep 2")
	writeRepoFile(t, mainDir, "a.txt", "a")
	eng := New()
	eng.CmdTimeout = time.Second
	if _, err := eng.Commit(t.Context(), CommitOptions{WorktreeDir: mainDir, Files: []string{"a.txt"}, Message: "a"}); err != nil {
		t.Fatal(err)
	}
}

// A merge stopped because its hook took too long is reported as that, not as a conflict without
// any conflicted file, and leaves no merge behind.
func TestMergeHookTimeoutIsNotAConflict(t *testing.T) {
	defer func(d time.Duration) { stopGrace = d }(stopGrace)
	stopGrace = 300 * time.Millisecond
	for _, name := range []string{"merge", "sync", "sync in a checkout"} {
		t.Run(name, func(t *testing.T) {
			inSync := name != "merge"
			mainDir, _ := newTestRepo(t, false)
			eng := New()
			opts := PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-11"}
			if inSync {
				opts.Ancestors = anc("PTM-10")
			}
			wt, err := eng.PrepareWorktree(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			commitFile(t, eng, wt.WorktreePath, "PTM-11", "a.txt", "a\n")
			if inSync {
				if _, err := eng.Merge(t.Context(), MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Ancestors: opts.Ancestors, KeepWorktree: true}); err != nil {
					t.Fatal(err)
				}
			}
			writeRepoFile(t, mainDir, "m.txt", "m\n")
			runGit(t, mainDir, "add", "m.txt")
			runGit(t, mainDir, "commit", "-m", "main moves")
			checkouts := []string{wt.WorktreePath}
			if name == "sync in a checkout" { // ptm-10 is then merged where the user has it open
				dir := filepath.Join(t.TempDir(), "ptm-10")
				runGit(t, mainDir, "worktree", "add", dir, "ptm-10")
				checkouts = append(checkouts, dir)
			}
			writeHook(t, mainDir, "pre-merge-commit", "sleep 20")
			eng.HookTimeout = time.Second

			turn := &fakeTurnClient{yourTurn: true}
			res, err := eng.Merge(t.Context(), MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", TurnClient: turn, Ancestors: opts.Ancestors})
			if err == nil {
				t.Fatalf("the merge should have failed: %+v", res)
			}
			for _, want := range []string{"git merge", "1s", "hook"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error does not say %q: %v", want, err)
				}
			}
			if len(turn.dones) != 1 || !turn.dones[0].GaveUp {
				t.Errorf("the merge turn was not given up: %+v", turn.dones)
			}
			for _, dir := range checkouts {
				st, err := eng.Status(t.Context(), dir)
				if err != nil || st.MergeInProgress || st.Dirty {
					t.Errorf("%s was not left clean: %+v %v", dir, st, err)
				}
			}
			if dir := eng.syncWorktreePath(&RepoInfo{MainRoot: mainDir}, "ptm-10"); pathExists(dir) {
				t.Errorf("the sync worktree %s was left behind", dir)
			}
			if err := os.Remove(filepath.Join(mainDir, ".git", "hooks", "pre-merge-commit")); err != nil {
				t.Fatal(err)
			}
			if res, err := eng.Merge(t.Context(), MergeOptions{WorktreeDir: wt.WorktreePath, Agent: "amber", Ancestors: opts.Ancestors}); err != nil || res.Status != MergeStatusMerged {
				t.Errorf("the next merge: %+v %v", res, err)
			}
		})
	}
}

// The request's own deadline is named too, since raising the hook limit would not help.
func TestRequestDeadlineIsNamed(t *testing.T) {
	defer func(d time.Duration) { stopGrace = d }(stopGrace)
	stopGrace = 300 * time.Millisecond
	mainDir, _ := newTestRepo(t, false)
	writeHook(t, mainDir, "pre-commit", "sleep 20")
	writeRepoFile(t, mainDir, "a.txt", "a")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err := New().Commit(ctx, CommitOptions{WorktreeDir: mainDir, Files: []string{"a.txt"}, Message: "a"})
	if err == nil || !strings.Contains(err.Error(), "git commit") || !strings.Contains(err.Error(), "time") {
		t.Fatalf("the error does not say that time ran out: %v", err)
	}
}

// Only a push that runs a hook gets the longer limit: a server that does not answer does not.
func TestPushLimit(t *testing.T) {
	mainDir, _ := newTestRepo(t, false)
	eng := New()
	push := []string{"push", "origin", "main"}
	check := func(want time.Duration) {
		t.Helper()
		if got, _ := eng.limitFor(t.Context(), mainDir, eng.fetchTimeout(), push); got != want {
			t.Errorf("a push may take %s, want %s", got, want)
		}
	}
	check(defaultFetchTimeout)
	writeHook(t, mainDir, "pre-push", "true")
	check(defaultHookTimeout)
	if err := os.Chmod(filepath.Join(mainDir, ".git", "hooks", "pre-push"), 0o644); err != nil {
		t.Fatal(err)
	}
	check(defaultFetchTimeout) // git ignores a hook that is not executable
}
