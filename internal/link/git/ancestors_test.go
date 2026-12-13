package git

import (
	"context"
	"testing"

	"ptm/internal/model"
)

func anc(keys ...string) []model.BranchAncestor {
	var out []model.BranchAncestor
	for _, k := range keys {
		out = append(out, model.BranchAncestor{TaskKey: k, Branch: model.TaskBranchName(k)})
	}
	return out
}

// Hierarchical task branches (PTM-531): a child's branch is cut from its parent task's
// integration branch, which is created from its own parent first.
func TestPrepareWorktreeCreatesAncestorBranches(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, _ := newTestRepo(t, true)
	mainSHA := runGit(t, mainDir, "rev-parse", "HEAD")

	// (a) leaf under epic under main.
	res, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-11", Ancestors: anc("PTM-10")})
	if err != nil {
		t.Fatal(err)
	}
	if res.Branch != "ptm-11" || res.ParentBranch != "ptm-10" || res.BaseCommit != mainSHA {
		t.Fatalf("leaf: %+v", res)
	}
	if len(res.Ancestors) != 1 || !res.Ancestors[0].Created || res.Ancestors[0].ParentBranch != "main" {
		t.Fatalf("leaf ancestors: %+v", res.Ancestors)
	}
	if got := runGit(t, mainDir, "rev-parse", "ptm-10"); got != mainSHA {
		t.Fatalf("ptm-10 at %s, want %s", got, mainSHA)
	}
	if rec, _ := eng.GetBranchRecord(ctx, mainDir, "ptm-10"); rec == nil || rec.ParentBranch != "main" || rec.TaskKey != "PTM-10" || rec.ManagedWorktree {
		t.Fatalf("ptm-10 record: %+v", rec)
	}
	if rec, _ := eng.GetBranchRecord(ctx, mainDir, "ptm-11"); rec == nil || rec.ParentBranch != "ptm-10" {
		t.Fatalf("ptm-11 record: %+v", rec)
	}
	if cur := runGit(t, mainDir, "rev-parse", "--abbrev-ref", "HEAD"); cur != "main" {
		t.Fatalf("main checkout moved to %s", cur)
	}

	// (b) a sibling reuses ptm-10 unchanged, even after main and ptm-10 diverge.
	runGit(t, res.WorktreePath, "commit", "--allow-empty", "-m", "leaf work")
	runGit(t, mainDir, "update-ref", "refs/heads/ptm-10", runGit(t, res.WorktreePath, "rev-parse", "HEAD"))
	epicSHA := runGit(t, mainDir, "rev-parse", "ptm-10")
	writeRepoFile(t, mainDir, "x.txt", "main moved\n")
	runGit(t, mainDir, "add", "x.txt")
	runGit(t, mainDir, "commit", "-m", "main moved")
	sib, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-12", Ancestors: anc("PTM-10")})
	if err != nil {
		t.Fatal(err)
	}
	if sib.ParentBranch != "ptm-10" || sib.BaseCommit != epicSHA || len(sib.Ancestors) != 1 || sib.Ancestors[0].Created {
		t.Fatalf("sibling: %+v", sib)
	}
	if got := runGit(t, mainDir, "rev-parse", "ptm-10"); got != epicSHA {
		t.Fatalf("ptm-10 moved to %s", got)
	}

	// (c) a three-level chain creates every missing level in order, and an explicit base
	// is where the outermost one forks from.
	runGit(t, mainDir, "branch", "develop", mainSHA)
	deep, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-23", Ancestors: anc("PTM-22", "PTM-21", "PTM-20"), BaseBranch: "develop"})
	if err != nil {
		t.Fatal(err)
	}
	if deep.ParentBranch != "ptm-22" || len(deep.Ancestors) != 3 {
		t.Fatalf("deep: %+v", deep)
	}
	wantParents := map[string]string{"ptm-20": "develop", "ptm-21": "ptm-20", "ptm-22": "ptm-21"}
	for i, a := range deep.Ancestors {
		if !a.Created || wantParents[a.Branch] != a.ParentBranch {
			t.Fatalf("deep ancestor %d: %+v", i, a)
		}
		if got := runGit(t, mainDir, "rev-parse", a.Branch); got != mainSHA {
			t.Fatalf("%s at %s, want develop %s", a.Branch, got, mainSHA)
		}
	}
	if deep.Ancestors[0].Branch != "ptm-20" {
		t.Fatalf("ancestors not outermost first: %+v", deep.Ancestors)
	}

	// (d) a top-level task behaves as before.
	top, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-30"})
	if err != nil {
		t.Fatal(err)
	}
	if top.ParentBranch != "main" || len(top.Ancestors) != 0 {
		t.Fatalf("top-level: %+v", top)
	}

	// A branch cut before its parent had a branch keeps its recorded parent.
	if _, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-41"}); err != nil {
		t.Fatal(err)
	}
	again, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-41", Ancestors: anc("PTM-40")})
	if err != nil {
		t.Fatal(err)
	}
	if again.ParentBranch != "main" {
		t.Fatalf("in-flight branch re-targeted: %+v", again)
	}
}
