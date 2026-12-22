package link

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"ptm/internal/dispatch"
	"ptm/internal/link/runner"
	"ptm/internal/model"
	"ptm/internal/orchstore"
	"ptm/internal/store"
)

// editRunner is a T3 stand-in: like T3, it makes the task worktree itself (git worktree add
// from the start point, on the task branch), and its "worker" writes a file there.
type editRunner struct {
	mu    sync.Mutex
	specs []runner.LaunchSpec
}

func (r *editRunner) Capabilities(context.Context) runner.Capabilities {
	return runner.Capabilities{Adapter: runner.AdapterT3, Available: true, SupportsLaunch: true, SupportsCancel: true,
		CancelMode: runner.CancelSoftHookStop, SupportsWorktree: true, LiveUI: true,
		Providers: []runner.ProviderOffering{{Provider: "claude"}, {Provider: "antigravity"}}}
}

func (r *editRunner) Launch(_ context.Context, spec runner.LaunchSpec) (runner.Handle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.specs = append(r.specs, spec)
	if spec.WorktreePath != "" {
		return runner.Handle{}, errors.New("T3 cannot start a thread in an existing worktree")
	}
	start := spec.StartPoint
	if start == "" {
		start = spec.ParentBranch
	}
	spec.WorktreePath = filepath.Join(filepath.Dir(spec.RepoPath), "t3-worktrees", spec.TaskBranch)
	if out, err := exec.Command("git", "-C", spec.RepoPath, "worktree", "add", "-b", spec.TaskBranch, spec.WorktreePath, start).CombinedOutput(); err != nil {
		return runner.Handle{}, fmt.Errorf("git worktree add: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(spec.WorktreePath, "work-"+strings.ToLower(spec.TaskKey)+".txt"), []byte("done by "+spec.Model+"\n"), 0o644); err != nil {
		return runner.Handle{}, err
	}
	id := "th-" + strings.ToLower(spec.TaskKey)
	return runner.Handle{Adapter: runner.AdapterT3, ExternalID: id, SessionKey: "t3:" + id, WorktreePath: spec.WorktreePath,
		Branch: spec.TaskBranch, CancelMode: runner.CancelSoftHookStop}, nil
}

func (r *editRunner) Inspect(context.Context, runner.Handle) (runner.RunStatus, error) {
	return runner.RunStatus{State: runner.StateIdle}, nil
}
func (r *editRunner) Deliver(context.Context, runner.Handle, string) error { return nil }
func (r *editRunner) Cancel(context.Context, runner.Handle, string) error  { return nil }

// TestOrchestratorMergesThroughRealLink drives dispatch runs end to end: the Pi app's command
// channel, a real ptm-link daemon, real git worktrees, verify and merge into a temporary bare
// remote, for main and for a non-main parent branch.
func TestOrchestratorMergesThroughRealLink(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=Orch Test", "GIT_AUTHOR_EMAIL=orch@example.com",
			"GIT_COMMITTER_NAME=Orch Test", "GIT_COMMITTER_EMAIL=orch@example.com")
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
		}
		return strings.TrimSpace(out.String())
	}

	fake := &editRunner{}
	w := newWorld(t, func(d *Daemon) { d.Runners = map[string]runner.Runner{runner.AdapterT3: fake} })
	ctx := context.Background()
	if err := os.RemoveAll(filepath.Join(w.repo, ".git")); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(t.TempDir(), "origin.git")
	git(t.TempDir(), "init", "--bare", bare)
	git(w.repo, "init", "-b", "main")
	git(w.repo, "config", "user.name", "Orch Test")
	git(w.repo, "config", "user.email", "orch@example.com")
	if err := os.WriteFile(filepath.Join(w.repo, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(w.repo, "add", "README.md")
	git(w.repo, "commit", "-m", "init")
	git(w.repo, "remote", "add", "origin", bare)
	git(w.repo, "push", "-u", "origin", "main")
	git(w.repo, "branch", "release")
	git(w.repo, "push", "origin", "release")
	git(bare, "symbolic-ref", "HEAD", "refs/heads/main")
	git(w.repo, "fetch", "origin")

	root := canonicalRoot(w.repo)
	if _, err := w.st.UpdateProject(ctx, "TM", store.UpdateProjectInput{RootPath: &root}); err != nil {
		t.Fatal(err)
	}
	// This test is about merging: keep every task at its starting band (no PTM-407 exploration).
	noExplore := 0.0
	if _, err := w.st.UpdateDispatchSettings(ctx, "TM", model.DispatchSettingsPatch{ExploreRate: &noExplore}); err != nil {
		t.Fatal(err)
	}
	// ptm-link reports the project's checkout once it knows the project's root.
	w.until("capabilities are reported", func() bool { _, ok := w.machine(); return ok })
	if res := w.cmd(model.LinkCmdRunnerProbe, "", 0, struct{}{}, nil); !res.OK {
		t.Fatalf("probe: %+v", res)
	}

	o := &dispatch.Orchestrator{
		Store: orchstore.Store{S: w.st},
		Link: dispatch.LinkFunc(func(ctx context.Context, machine string, cmd model.LinkCommand) (model.LinkCommandResult, error) {
			return w.app.RunLinkCommand(ctx, w.userID, machine, cmd)
		}),
		Packet: func(_ context.Context, _, task string) (string, error) { return "work on " + task, nil },
	}

	for _, parent := range []string{"main", "release"} {
		tk, err := w.st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "Write the file for " + parent,
			Difficulty: model.DifficultyMedium, FileScopePolicy: model.FileScopeStrict,
			VerifyCmds: []string{"test -f work-*.txt"}, FileRefs: []string{"work-*.txt"}})
		if err != nil {
			t.Fatal(err)
		}
		run, err := o.Dispatch(ctx, dispatch.Request{Project: "TM", Task: tk.Key, ParentBranch: parent})
		if err != nil {
			t.Fatalf("dispatch onto %s: %v", parent, err)
		}
		if run.State != model.RunRunning || run.ParentBranch != parent || run.WorktreePath == "" || run.WorktreePath == root {
			t.Fatalf("launched run: %+v", run)
		}
		run, err = o.WorkerFinished(ctx, run.ID, model.WorkerReport{Summary: "Wrote the file."})
		if err != nil {
			t.Fatal(err)
		}
		if run.State != model.RunSucceeded {
			t.Fatalf("run onto %s: %+v", parent, run)
		}
		d, _ := w.st.GetTask(ctx, "TM", tk.Key)
		if d.Status != model.StatusDone || !strings.Contains(d.Resolution, "into "+parent) {
			t.Fatalf("task: %s %q", d.Status, d.Resolution)
		}
		file := "work-" + strings.ToLower(tk.Key) + ".txt"
		if got := git(bare, "ls-tree", "--name-only", parent); !strings.Contains(got, file) {
			t.Fatalf("%s on the remote lacks %s:\n%s", parent, file, got)
		}
		if _, err := os.Stat(run.WorktreePath); !os.IsNotExist(err) {
			t.Fatalf("worktree %s was not cleaned up (%v)", run.WorktreePath, err)
		}
	}
	if got := git(bare, "ls-tree", "--name-only", "main"); strings.Count(got, "work-") != 1 {
		t.Fatalf("main got the release work too:\n%s", got)
	}
}
