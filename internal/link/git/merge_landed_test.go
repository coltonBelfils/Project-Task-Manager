package git

import (
	"context"
	"testing"
)

// A merge landed and removed its worktree, but its result was lost: asked again, the engine
// says merged instead of failing on the missing worktree (PTM-911).
func TestMergeAgainAfterItLanded(t *testing.T) {
	ctx := context.Background()
	for name, withRemote := range map[string]bool{"pushed": true, "local only": false} {
		t.Run(name, func(t *testing.T) {
			eng := New()
			mainDir, _ := newTestRepo(t, withRemote)
			prepare := func(key, file string) (*WorktreeResult, string) {
				t.Helper()
				wt, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: key, Fetch: withRemote})
				if err != nil {
					t.Fatal(err)
				}
				writeRepoFile(t, wt.WorktreePath, file, "x\n")
				c, err := eng.Commit(ctx, CommitOptions{WorktreeDir: wt.WorktreePath, Files: []string{file}, TaskKey: key, TaskTitle: "Add " + file})
				if err != nil {
					t.Fatal(err)
				}
				return wt, c.CommitSHA
			}
			wt, head := prepare("PTM-10", "a.txt")
			opts := MergeOptions{WorktreeDir: wt.WorktreePath, Branch: wt.Branch, ParentBranch: "main", RepoDir: mainDir, Head: head, Agent: "amber"}
			if res, err := eng.Merge(ctx, opts); err != nil || res.Status != MergeStatusMerged || pathExists(wt.WorktreePath) {
				t.Fatalf("first merge: %+v %v", res, err)
			}
			before := runGit(t, mainDir, "rev-parse", "main")

			res, err := eng.Merge(ctx, opts)
			if err != nil || res.Status != MergeStatusMerged || res.CommitSHA != head || res.Pushed != withRemote {
				t.Fatalf("second merge: %+v %v", res, err)
			}
			res, err = eng.ResumeMerge(ctx, ResumeMergeOptions{MergeOptions: MergeOptions{WorktreeDir: opts.WorktreeDir, Branch: opts.Branch, ParentBranch: "main",
				RepoDir: mainDir, Head: head, Agent: "amber"}})
			if err != nil || res.Status != MergeStatusMerged {
				t.Fatalf("resume: %+v %v", res, err)
			}
			if after := runGit(t, mainDir, "rev-parse", "main"); after != before {
				t.Fatalf("main moved from %s to %s", before, after)
			}

			// Work that never landed is still an error, whatever happened to its worktree.
			wt2, head2 := prepare("PTM-11", "b.txt")
			runGit(t, mainDir, "worktree", "remove", "--force", wt2.WorktreePath)
			for what, h := range map[string]string{"unlanded head": head2, "no head": "", "a ref, not a commit": "main"} {
				if res, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt2.WorktreePath, Branch: wt2.Branch, ParentBranch: "main",
					RepoDir: mainDir, Head: h, Agent: "amber"}); err == nil {
					t.Fatalf("%s: %+v", what, res)
				}
			}
			if !eng.refExists(ctx, mainDir, "refs/heads/"+wt2.Branch) {
				t.Fatal("the unlanded branch was deleted")
			}
		})
	}
}
