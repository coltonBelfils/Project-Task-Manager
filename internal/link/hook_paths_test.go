package link

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// On macOS the temp dir is /var/..., a symlink to /private/var/.... A linked worktree's .git
// file can name the repository through the symlink while the agent's cwd resolves to the real
// path; an edit there is still an edit of the same repository (PTM-482).
func TestEditedFilesAcrossSymlinkedWorktree(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir()) // already a symlink on macOS
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(real, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git", "worktrees", "wt"), 0o755); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(real, "wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	// The worktree names the repository through the symlink.
	gitdir := "gitdir: " + filepath.Join(link, "repo", ".git", "worktrees", "wt") + "\n"
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte(gitdir), 0o644); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]string{"file_path": filepath.Join(wt, "src", "a.go")})
	got := editedFiles(repo, args)
	if len(got) != 1 || got[0].Path != "src/a.go" || got[0].Root != wt {
		t.Fatalf("editedFiles = %+v, want src/a.go in %s", got, wt)
	}
}
