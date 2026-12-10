package git

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func TestChangedSince(t *testing.T) {
	ctx := context.Background()
	eng := New()
	mainDir, bareDir := newTestRepo(t, true)
	writeRepoFile(t, mainDir, "old.txt", "old\n")
	writeRepoFile(t, mainDir, "gone.txt", "gone\n")
	runGit(t, mainDir, "add", ".")
	runGit(t, mainDir, "commit", "-m", "more files")
	runGit(t, mainDir, "push", "origin", "main")

	// On the default branch with a clean tree nothing changed.
	ch, err := eng.ChangedSince(ctx, mainDir, "")
	if err != nil || len(ch.Paths) != 0 || ch.Base != "" {
		t.Fatalf("clean main: %+v %v", ch, err)
	}

	res, err := eng.PrepareWorktree(ctx, PrepareWorktreeOptions{RepoDir: mainDir, TaskKey: "PTM-9"})
	if err != nil {
		t.Fatal(err)
	}
	wt := res.WorktreePath

	// Someone else advances origin/main; local main stays behind. Their file must not count.
	other := filepath.Join(t.TempDir(), "other")
	runGit(t, "", "clone", bareDir, other)
	writeRepoFile(t, other, "theirs.txt", "x\n")
	runGit(t, other, "add", ".")
	runGit(t, other, "-c", "user.name=O", "-c", "user.email=o@example.com", "commit", "-m", "theirs")
	runGit(t, other, "push", "origin", "main")
	runGit(t, wt, "fetch", "origin")
	runGit(t, wt, "merge", "--ff-only", "origin/main") // the task branch picks up their commit

	// Committed work: a new file, a deletion and a rename.
	writeRepoFile(t, wt, "src/new.go", "package src\n")
	runGit(t, wt, "rm", "-q", "gone.txt")
	runGit(t, wt, "mv", "old.txt", "renamed.txt")
	runGit(t, wt, "add", ".")
	runGit(t, wt, "commit", "-m", "work")
	// Uncommitted work: staged, unstaged and untracked.
	writeRepoFile(t, wt, "README.md", "changed\n")
	writeRepoFile(t, wt, "notes/untracked.md", "u\n")

	ch, err = eng.ChangedSince(ctx, wt, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"README.md", "gone.txt", "notes/untracked.md", "old.txt", "renamed.txt", "src/new.go"}
	if !reflect.DeepEqual(ch.Paths, want) || ch.From != "parent_branch" {
		t.Fatalf("paths = %v (from %q), want %v", ch.Paths, ch.From, want)
	}

	// An explicit base diffs against it.
	ch, err = eng.ChangedSince(ctx, wt, "HEAD")
	if err != nil || !reflect.DeepEqual(ch.Paths, []string{"README.md", "notes/untracked.md"}) || ch.From != "explicit" {
		t.Fatalf("base HEAD: %+v %v", ch, err)
	}
	if _, err := eng.ChangedSince(ctx, wt, "no-such-ref"); CodeOf(err) != ErrInvalidRef {
		t.Fatalf("bad base: %v", err)
	}

	// A branch made by hand (no record) diffs against the default branch.
	runGit(t, mainDir, "checkout", "-q", "-b", "manual")
	writeRepoFile(t, mainDir, "manual.txt", "m\n")
	runGit(t, mainDir, "add", ".")
	runGit(t, mainDir, "commit", "-m", "manual")
	ch, err = eng.ChangedSince(ctx, mainDir, "")
	if err != nil || !reflect.DeepEqual(ch.Paths, []string{"manual.txt"}) || ch.From != "default_branch" {
		t.Fatalf("manual branch: %+v %v", ch, err)
	}
}
