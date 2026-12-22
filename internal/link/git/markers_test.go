package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const conflictText = "<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> abc123\n"

// pausedMerge is a task worktree whose merge stopped on a conflict in README.md.
func pausedMerge(t *testing.T, eng *Engine) (mainDir, wt string) {
	t.Helper()
	ctx := context.Background()
	mainDir, _ = newTestRepo(t, true)
	w, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-20", Fetch: true})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, eng, w.WorktreePath, "PTM-20", "README.md", "task\n")
	commitOnMain(t, mainDir, "README.md", "main\n")
	r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: w.WorktreePath, Agent: "amber"})
	if err != nil || r.Status != MergeStatusConflict {
		t.Fatalf("merge: %+v %v", r, err)
	}
	return mainDir, w.WorktreePath
}

// pausedSync is the task worktree of PTM-13 whose merge stopped on a conflict in shared.txt
// between its parent branch ptm-10 and main, which is to be resolved in syncDir.
func pausedSync(t *testing.T, eng *Engine) (mainDir, wt, syncDir string) {
	t.Helper()
	ctx := context.Background()
	mainDir, _ = newTestRepo(t, true)
	chain := anc("PTM-10")
	prepare := func(key string) string {
		w, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: key, Fetch: true, Ancestors: chain})
		if err != nil {
			t.Fatal(err)
		}
		return w.WorktreePath
	}
	first, wt := prepare("PTM-14"), prepare("PTM-13")
	commitFile(t, eng, first, "PTM-14", "shared.txt", "epic side\n")
	if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: first, Agent: "amber", Ancestors: chain}); err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("first merge: %+v %v", r, err)
	}
	commitFile(t, eng, wt, "PTM-13", "b.txt", "b\n")
	commitOnMain(t, mainDir, "shared.txt", "main side\n")
	r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt, Agent: "amber", Ancestors: chain})
	if err != nil || r.Status != MergeStatusConflict {
		t.Fatalf("merge: %+v %v", r, err)
	}
	return mainDir, wt, r.Conflict.WorktreePath
}

// PTM-956: git no longer lists a staged file as conflicted, but its markers must not land.
func TestResumeRefusesStagedMarkers(t *testing.T) {
	ctx := context.Background()
	for name, commit := range map[string]bool{"staged": false, "committed": true} {
		t.Run("task "+name, func(t *testing.T) {
			eng := New()
			mainDir, wt := pausedMerge(t, eng)
			before := runGit(t, mainDir, "rev-parse", "origin/main")
			runGit(t, wt, "add", "README.md")
			if commit {
				runGit(t, wt, "commit", "--no-edit")
			}
			r, err := eng.ResumeMerge(ctx, ResumeMergeOptions{WorktreeDir: wt, Agent: "amber"})
			if err != nil || r.Status != MergeStatusConflict || len(r.Conflict.Files) != 1 || len(r.Conflict.Files[0].Hunks) != 1 ||
				!strings.Contains(r.Conflict.Summary, "README.md") {
				t.Fatalf("resume: %+v %v", r, err)
			}
			if commit {
				if r, err := eng.Merge(ctx, MergeOptions{WorktreeDir: wt, Agent: "amber"}); err == nil {
					t.Fatalf("merge landed markers: %+v", r)
				}
			}
			if got := runGit(t, mainDir, "ls-remote", "origin", "main"); !strings.HasPrefix(got, before) {
				t.Fatalf("something was pushed: %s, want %s", got, before)
			}
			writeRepoFile(t, wt, "README.md", "both\n")
			runGit(t, wt, "add", "README.md")
			if commit {
				runGit(t, wt, "commit", "-m", "resolve")
			}
			if r, err = eng.ResumeMerge(ctx, ResumeMergeOptions{WorktreeDir: wt, Agent: "amber"}); err != nil || r.Status != MergeStatusMerged {
				t.Fatalf("resume when resolved: %+v %v", r, err)
			}
			if got := runGit(t, mainDir, "show", "main:README.md"); got != "both" {
				t.Fatalf("README.md = %q", got)
			}
		})
	}
	t.Run("sync", func(t *testing.T) {
		eng := New()
		mainDir, wt, syncDir := pausedSync(t, eng)
		before := runGit(t, mainDir, "rev-parse", "ptm-10")
		runGit(t, syncDir, "add", "shared.txt")
		opts := ResumeMergeOptions{WorktreeDir: wt, Agent: "amber", Ancestors: anc("PTM-10")}
		r, err := eng.ResumeMerge(ctx, opts)
		if err != nil || r.Status != MergeStatusConflict || !strings.Contains(r.Conflict.Summary, "shared.txt") {
			t.Fatalf("resume: %+v %v", r, err)
		}
		if got := runGit(t, mainDir, "rev-parse", "ptm-10"); got != before {
			t.Fatalf("ptm-10 moved to %s", got)
		}
		writeRepoFile(t, syncDir, "shared.txt", "both\n")
		runGit(t, syncDir, "add", "shared.txt")
		if r, err = eng.ResumeMerge(ctx, opts); err != nil || r.Status != MergeStatusMerged {
			t.Fatalf("resume when resolved: %+v %v", r, err)
		}
	})
}

// PTM-922: a heading underline is no conflict marker, and markers count wherever they are.
func TestHasConflictMarkers(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]struct {
		text string
		want bool
	}{
		"underline": {"Heading\n=======\n\ntext\n", false},
		"two-way":   {"a\n" + conflictText, true},
		"crlf":      {strings.ReplaceAll(conflictText, "\n", "\r\n"), true},
		"diff3":     {"<<<<<<< HEAD\na\n||||||| base\nb\n=======\nc\n>>>>>>> x\n", true},
		"left end":  {"ours\n>>>>>>> abc123\n", true},
		"late":      {strings.Repeat("line\n", 1<<19) + conflictText, true},
		"long line": {strings.Repeat("x", 3<<20) + "\n" + conflictText, true},
		"no end":    {"a <<<<<<< b\n>>>>>>>>\n", false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte(c.text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := hasConflictMarkers(dir, "f"); err != nil || got != c.want {
			t.Errorf("%s: got %v %v, want %v", name, got, err, c.want)
		}
	}
	if got, err := hasConflictMarkers(dir, "."); err != nil || got {
		t.Errorf("a folder (submodule): %v %v", got, err)
	}
	if got, err := hasConflictMarkers(dir, "gone"); err != nil || got {
		t.Errorf("a deleted file: %v %v", got, err)
	}
}

// PTM-966: a symbolic link whose target does not exist is a file, not a deletion.
func TestResumeKeepsDanglingSymlink(t *testing.T) {
	ctx := context.Background()
	link := func(dir, name string) {
		_ = os.Remove(filepath.Join(dir, name))
		if err := os.Symlink("generated/"+name, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	eng := New()
	mainDir, wt := pausedMerge(t, eng)
	link(wt, "README.md")
	if r, err := eng.ResumeMerge(ctx, ResumeMergeOptions{WorktreeDir: wt, Agent: "amber"}); err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("resume: %+v %v", r, err)
	}
	if got := runGit(t, mainDir, "show", "main:README.md"); got != "generated/README.md" {
		t.Errorf("README.md = %q", got)
	}
	mainDir, wt, syncDir := pausedSync(t, eng)
	link(syncDir, "shared.txt")
	if r, err := eng.ResumeMerge(ctx, ResumeMergeOptions{WorktreeDir: wt, Agent: "amber", Ancestors: anc("PTM-10")}); err != nil || r.Status != MergeStatusMerged {
		t.Fatalf("resume of a sync: %+v %v", r, err)
	}
	if got := runGit(t, mainDir, "show", "ptm-10:shared.txt"); got != "generated/shared.txt" {
		t.Errorf("shared.txt = %q", got)
	}
}
