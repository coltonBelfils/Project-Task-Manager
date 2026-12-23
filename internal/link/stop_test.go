package link

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	linkgit "ptm/internal/link/git"
	"ptm/internal/link/runner"
	"ptm/internal/model"
	"ptm/internal/store"
)

// realRepo makes the world's repository a real one with a first commit on main.
func (w *world) realRepo() func(args ...string) string {
	w.t.Helper()
	w.t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	w.t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	git := func(args ...string) string {
		w.t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = w.repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			w.t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.RemoveAll(filepath.Join(w.repo, ".git")); err != nil {
		w.t.Fatal(err)
	}
	git("init", "-b", "main")
	git("config", "user.name", "T")
	git("config", "user.email", "t@example.com")
	git("commit", "--allow-empty", "-m", "first")
	return git
}

// committedTask makes a task with one commit on its own branch and returns its merge payload.
func (w *world) committedTask(verify ...string) (model.Task, model.GitMergePayload) {
	w.t.Helper()
	ctx := context.Background()
	tk, err := w.st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "Work", VerifyCmds: verify})
	if err != nil {
		w.t.Fatal(err)
	}
	w.claude("one", "SessionStart", "")
	a := w.name("one")
	wt, err := w.d.GitPrepareWorktree(ctx, a, linkgit.PrepareWorktreeOptions{RepoDir: w.repo, TaskKey: tk.Key})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.WorktreePath, "work.txt"), []byte("work\n"), 0o644); err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.d.GitCommit(ctx, a, linkgit.CommitOptions{WorktreeDir: wt.WorktreePath, TaskKey: tk.Key, Files: []string{"work.txt"}, Message: "work"}); err != nil {
		w.t.Fatal(err)
	}
	return tk, model.GitMergePayload{Agent: a, WorktreeDir: wt.WorktreePath, TaskKey: tk.Key}
}

// run sends one command and returns the channel its error arrives on.
func (w *world) run(ctx context.Context, cmd model.LinkCommand, payload any) <-chan error {
	w.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		w.t.Fatal(err)
	}
	cmd.ProjectKey, cmd.Payload = "TM", raw
	out := make(chan error, 1)
	go func() {
		_, err := w.app.RunLinkCommand(ctx, w.userID, "pi", cmd)
		out <- err
	}()
	return out
}

func (w *world) idle() bool {
	w.d.cmdMu.Lock()
	defer w.d.cmdMu.Unlock()
	return len(w.d.inflight) == 0
}

func fileThere(path string) bool { _, err := os.Stat(path); return err == nil }

// PTM-918: a merge reported as timed out while it waited for a free slot must not land later.
func TestTimedOutMergeNeverLands(t *testing.T) {
	w := newWorld(t)
	git := w.realRepo()
	tk, merge := w.committedTask()
	before := git("rev-parse", "main")

	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	defer func() { _ = os.WriteFile(release, nil, 0o600) }()
	for i := range maxLinkCommandWorkers {
		w.run(context.Background(), model.LinkCommand{Kind: model.LinkCmdVerifyRun}, model.VerifyRunPayload{Dir: dir, NoReport: true,
			Commands: []string{fmt.Sprintf("touch started-%d; until [ -e release ]; do sleep 0.05; done", i)}})
	}
	w.until("every slot is taken", func() bool {
		m, _ := filepath.Glob(filepath.Join(dir, "started-*"))
		return len(m) == maxLinkCommandWorkers
	})
	err := <-w.run(context.Background(), model.LinkCommand{Kind: model.LinkCmdGitMerge, TaskKey: tk.Key, TimeoutSec: 1}, merge)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("the merge did not time out: %v", err)
	}
	w.until("ptm-link drops the merge", func() bool {
		w.d.cmdMu.Lock()
		defer w.d.cmdMu.Unlock()
		return len(w.d.inflight) == maxLinkCommandWorkers
	})
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.until("ptm-link is idle", w.idle)
	if got := git("rev-parse", "main"); got != before {
		t.Fatalf("the timed out merge landed: %s", git("log", "--oneline", "main"))
	}
}

// A check whose caller went away is stopped; nobody reads its result.
func TestCancelledCheckIsStopped(t *testing.T) {
	w := newWorld(t)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := w.run(ctx, model.LinkCommand{Kind: model.LinkCmdVerifyRun}, model.VerifyRunPayload{Dir: dir, NoReport: true,
		Commands: []string{"touch started; sleep 100"}})
	w.until("the check runs", func() bool { return fileThere(filepath.Join(dir, "started")) })
	cancel()
	<-done
	w.until("ptm-link stops the check", w.idle)
}

// A merge whose caller went away (an MCP client gives up long before ptm does) goes on, and the
// task says how it ended.
func TestLateMergeResultIsRecorded(t *testing.T) {
	w := newWorld(t)
	git := w.realRepo()
	tk, merge := w.committedTask("touch started; until [ -e release ]; do sleep 0.05; done") // in the worktree
	merge.KeepWorktree = true
	started, release := filepath.Join(merge.WorktreeDir, "started"), filepath.Join(merge.WorktreeDir, "release")
	before := git("rev-parse", "main")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := w.run(ctx, model.LinkCommand{ID: "cmd_late", Kind: model.LinkCmdGitMerge, TaskKey: tk.Key}, merge)
	w.until("the checks run", func() bool { return fileThere(started) })
	cancel()
	<-done
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	comments := func() []model.Comment {
		d, err := w.st.GetTask(context.Background(), "TM", tk.Key)
		if err != nil {
			t.Fatal(err)
		}
		return d.Comments
	}
	w.until("the result is on the task", func() bool { return len(comments()) > 0 })
	head := git("rev-parse", "main")
	if head == before {
		t.Fatal("the merge did not land")
	}
	c := comments()
	if len(c) != 1 || c[0].AuthorName != "ptm-link" || !strings.Contains(c[0].Body, "git.merge") || !strings.Contains(c[0].Body, "main at "+head[:7]) {
		t.Errorf("comments: %+v", c)
	}
	cmd, err := w.st.GetLinkCommand(context.Background(), "cmd_late")
	if err != nil || cmd.Status != model.CommandCancelled || !strings.Contains(string(cmd.Result), head) {
		t.Errorf("stored command: %+v %v", cmd, err)
	}
	w.d.cmdMu.Lock()
	res := w.d.cmdCache["cmd_late"].result
	w.d.cmdMu.Unlock()
	w.d.postCommandResult(context.Background(), res) // sent twice
	if c := comments(); len(c) != 1 {
		t.Errorf("a repeated result made %d comments", len(c))
	}
}

// launchCommand is a runner.launch as the stream delivers it.
func launchCommand(id string) model.LinkCommand {
	return model.LinkCommand{ID: id, Kind: model.LinkCmdRunnerLaunch, ProjectKey: "TM", RunID: 7,
		Payload: json.RawMessage(`{"adapter":"t3","run_id":7,"repo_path":"/r","prompt":"p"}`)}
}

// deliver hands cmd to a new ptm-link process that keeps its files in dir, and returns its answer.
func deliver(t *testing.T, r runner.Runner, dir string, draining bool, cmd model.LinkCommand) model.LinkCommandResult {
	t.Helper()
	d, posted := resultServer(t)
	d.Runners, d.RunStateDir, d.draining = map[string]runner.Runner{runner.AdapterT3: r}, dir, draining
	d.mu.Lock()
	d.dispatchCommandLocked(context.Background(), cmd)
	d.mu.Unlock()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if res, _ := posted(); len(res) > 0 {
			return res[0]
		}
	}
	t.Fatal("no answer")
	return model.LinkCommandResult{}
}

// PTM-918: ptm-link was killed after it started a worker and before it reported, so the server
// sends the launch again.
func TestRedeliveredLaunchReturnsTheFirstHandle(t *testing.T) {
	dir := t.TempDir()
	fake := &fakeRunner{next: "th-1"}
	first := deliver(t, fake, dir, false, launchCommand("cmd_a"))
	fake.next = "th-2"
	for _, draining := range []bool{false, true} {
		again := deliver(t, fake, dir, draining, launchCommand("cmd_a"))
		if !again.OK || string(again.Result) != string(first.Result) || !strings.Contains(string(again.Result), "th-1") {
			t.Errorf("draining %v: first %s, again %+v", draining, first.Result, again)
		}
	}
	if len(fake.launched) != 1 {
		t.Fatalf("%d workers were started", len(fake.launched))
	}
	if other := deliver(t, fake, dir, false, launchCommand("cmd_b")); !strings.Contains(string(other.Result), "th-2") {
		t.Errorf("another launch: %+v", other)
	}
}

// crashRunner never comes back from Launch, as if ptm-link was killed in the middle of it.
type crashRunner struct {
	fakeRunner
	entered chan struct{}
}

func (c *crashRunner) Launch(ctx context.Context, _ runner.LaunchSpec) (runner.Handle, error) {
	close(c.entered)
	<-ctx.Done()
	select {} // the process is gone
}

func TestLaunchCutShortIsNotStartedAgain(t *testing.T) {
	dir := t.TempDir()
	crash := &crashRunner{entered: make(chan struct{})}
	d, _ := resultServer(t)
	d.Runners, d.RunStateDir = map[string]runner.Runner{runner.AdapterT3: crash}, dir
	d.mu.Lock()
	d.dispatchCommandLocked(context.Background(), launchCommand("cmd_a"))
	d.mu.Unlock()
	<-crash.entered

	fake := &fakeRunner{next: "th-2"}
	res := deliver(t, fake, dir, false, launchCommand("cmd_a"))
	if res.OK || res.ErrorCode != ErrCodeLaunchInterrupted || len(fake.launched) != 0 {
		t.Fatalf("result %+v, %d workers started", res, len(fake.launched))
	}
}

// A launch that failed started nothing, so it may be tried again.
type refusingRunner struct{ fakeRunner }

func (r *refusingRunner) Launch(context.Context, runner.LaunchSpec) (runner.Handle, error) {
	return runner.Handle{}, fmt.Errorf("no capacity")
}

func TestFailedLaunchIsForgotten(t *testing.T) {
	dir := t.TempDir()
	if res := deliver(t, &refusingRunner{}, dir, false, launchCommand("cmd_a")); res.OK {
		t.Fatalf("%+v", res)
	}
	fake := &fakeRunner{next: "th-2"}
	if res := deliver(t, fake, dir, false, launchCommand("cmd_a")); !res.OK || len(fake.launched) != 1 {
		t.Fatalf("result %+v, %d workers started", res, len(fake.launched))
	}
}

// A stop leaves a launch that has begun alone: the worker may exist already, and only its handle
// lets the server stop it.
func TestStopLeavesAStartedLaunch(t *testing.T) {
	crash := &crashRunner{entered: make(chan struct{})}
	d, _ := resultServer(t)
	d.Runners = map[string]runner.Runner{runner.AdapterT3: crash}
	cancelled := false
	d.mu.Lock()
	d.dispatchCommandLocked(context.Background(), launchCommand("cmd_a"))
	d.mu.Unlock()
	<-crash.entered
	d.cmdMu.Lock()
	c := d.inflight["cmd_a"]
	c.cancel = func() { cancelled = true }
	d.inflight["cmd_a"] = c
	d.cmdMu.Unlock()
	d.stopCommand("cmd_a")
	if cancelled {
		t.Error("a started launch was cancelled")
	}
}
