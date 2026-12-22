package link

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	linkgit "ptm/internal/link/git"
	"ptm/internal/model"
	"ptm/internal/store"
)

// PTM-962: an agent that holds one task and merges another task's branch without naming a task
// must get the checks of the task the branch was recorded for.
func TestMergeWithoutTaskUsesTheBranchsTask(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx := context.Background()
	w := newWorld(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = w.repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.RemoveAll(filepath.Join(w.repo, ".git")); err != nil {
		t.Fatal(err)
	}
	git("init", "-b", "main")
	git("config", "user.name", "T")
	git("config", "user.email", "t@example.com")
	git("commit", "--allow-empty", "-m", "first")

	branchs, err := w.st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "The branch's task", VerifyCmds: []string{"test -f ready.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	held, err := w.st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "The task in hand"})
	if err != nil {
		t.Fatal(err)
	}
	w.claude("one", "SessionStart", "")
	a := w.name("one")
	if _, err := w.st.StartTask(store.WithAgent(ctx, a), "TM", held.Key, false, model.OwnerAgent, a); err != nil {
		t.Fatal(err)
	}
	w.until("ptm-link knows the held task", func() bool {
		w.d.mu.Lock()
		defer w.d.mu.Unlock()
		for _, ag := range w.d.agents {
			if ag.Name == a && len(ag.Tasks) == 1 {
				return true
			}
		}
		return false
	})
	wt, err := w.d.GitPrepareWorktree(ctx, a, linkgit.PrepareWorktreeOptions{RepoDir: w.repo, TaskKey: branchs.Key})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.WorktreePath, "work.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := w.d.GitCommit(ctx, a, linkgit.CommitOptions{WorktreeDir: wt.WorktreePath, TaskKey: branchs.Key, Files: []string{"work.txt"}, Message: "work"}); err != nil {
		t.Fatal(err)
	}

	// As ptm_team sends it: the held task as a guess, with that task's branch chain.
	merge := func(p model.GitMergePayload) (*linkgit.MergeResult, error) {
		t.Helper()
		p.Agent = a
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		out, err := w.d.runGitMergeCmd(ctx, model.LinkCommand{Kind: model.LinkCmdGitMerge, ProjectKey: "TM", TaskKey: p.TaskKey, Payload: raw})
		res, _ := out.(*linkgit.MergeResult)
		return res, err
	}
	chain := []model.BranchAncestor{{TaskKey: "TM-90", Branch: "tm-90"}}
	for name, p := range map[string]model.GitMergePayload{
		"by worktree":       {WorktreeDir: wt.WorktreePath, TaskKey: held.Key, TaskGuessed: true, Ancestors: chain},
		"by branch":         {WorktreeDir: w.repo, Branch: wt.Branch, TaskKey: held.Key, TaskGuessed: true, Ancestors: chain},
		"without any guess": {WorktreeDir: wt.WorktreePath},
	} {
		res, err := merge(p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Status != linkgit.MergeStatusVerifyFailed {
			t.Errorf("%s: status %s, want verify_failed from %s's verify command", name, res.Status, branchs.Key)
		}
	}

	// A pull request would carry the held task's text, and that task would wait on it.
	_, err = merge(model.GitMergePayload{WorktreeDir: wt.WorktreePath, TaskKey: held.Key, TaskGuessed: true, Strategy: model.MergePR})
	if got := buildCommandErrorResult("", err, nil, 0); err == nil || got.ErrorCode != model.ErrCodeValidation {
		t.Errorf("pull request for the wrong task: %v (%s), want %s", err, got.ErrorCode, model.ErrCodeValidation)
	}

	// With no record the held task is still used, and a named task always is.
	if got := w.d.resolveTaskKeyForMerge(ctx, a, w.repo, "", ""); got != held.Key {
		t.Errorf("no record: %q, want %s", got, held.Key)
	}
	if got := w.d.resolveTaskKeyForMerge(ctx, a, wt.WorktreePath, "", held.Key); got != held.Key {
		t.Errorf("named task: %q, want %s", got, held.Key)
	}
}
