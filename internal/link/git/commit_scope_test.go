package git

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// PTM-901: a commit that names no files must hand back the list to choose from, not just refuse.
func TestCommitWithoutFilesNamesTheChangedFiles(t *testing.T) {
	ctx := context.Background()
	eng := New()
	dir, _ := newTestRepo(t, false)
	opts := CommitOptions{WorktreeDir: dir, TaskKey: "PTM-901", TaskTitle: "scope"}

	if _, err := eng.Commit(ctx, opts); CodeOf(err) != ErrNothingToCommit {
		t.Fatalf("a clean worktree has nothing to commit, got %v", err)
	}

	writeRepoFile(t, dir, "src/b.go", "package p\n")
	writeRepoFile(t, dir, `a "quoted".txt`, "x\n")
	_, err := eng.Commit(ctx, opts)
	var ge *Error
	if !errors.As(err, &ge) || ge.Code != ErrValidation {
		t.Fatalf("want ErrValidation, got %v", err)
	}
	if want := `files: ["a \"quoted\".txt","src/b.go"]`; !strings.Contains(ge.Hint, want) {
		t.Errorf("hint does not give the list to copy (%s): %q", want, ge.Hint)
	}
	if strings.Contains(ge.Error(), "agent_files") {
		t.Errorf("the error names a parameter no agent has: %q", ge.Error())
	}

	for i := range maxNamedFiles + 3 {
		writeRepoFile(t, dir, fmt.Sprintf("many/f%03d.go", i), "package p\n")
	}
	_, err = eng.Commit(ctx, opts)
	if !errors.As(err, &ge) {
		t.Fatalf("want an *Error, got %v", err)
	}
	if n := strings.Count(ge.Hint, "many/f"); n != maxNamedFiles-1 {
		t.Errorf("hint names %d of the many files, want %d: %q", n, maxNamedFiles-1, ge.Hint)
	}
	if want := fmt.Sprintf("%d of %d", maxNamedFiles, maxNamedFiles+5); !strings.Contains(ge.Hint, want) {
		t.Errorf("hint does not say it is cut (%s): %q", want, ge.Hint)
	}
}
