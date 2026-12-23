package link

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	linkgit "ptm/internal/link/git"
	"ptm/internal/model"
	"ptm/internal/projpath"
)

// PTM-958: after a restart ptm-link knows only the worktree each agent works in. Work for the
// project must not be sent there.
func TestKnownReposNameTheMainCheckout(t *testing.T) {
	ctx := context.Background()
	main := filepath.Join(projpath.Resolve(t.TempDir()), "Repo")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "--allow-empty", "-m", "first"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = main
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	wt, err := linkgit.New().PrepareWorktree(ctx, linkgit.PrepareWorktreeOptions{RepoDir: main, TaskKey: "TM-1"})
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{Machine: "pi", Logf: t.Logf, sessions: map[string]*session{}, capsKick: make(chan struct{}, 1)}
	d.handleLine(ctx, model.StreamLine{Type: "agents", Agents: []model.Agent{{Name: "amber", Machine: "pi", SessionKey: "claude:1",
		Provider: "claude", ProjectKey: "TM", Worktree: wt.WorktreePath, State: model.AgentBusy}}})
	for _, projects := range [][]model.LinkProject{nil, {{Key: "TM", RootPath: main}}} {
		d.projects = projects
		if got := d.knownRepos(); len(got) != 1 || got[0].RootPath != main {
			t.Errorf("projects %v: known repos %+v, want only %s", projects, got, main)
		}
		if got := d.projectRepo("TM"); got != main {
			t.Errorf("projects %v: project repo %s, want %s", projects, got, main)
		}
	}
}
