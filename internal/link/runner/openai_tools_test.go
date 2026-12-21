package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gitWorktree is a worktree whose .git is a directory, with a nested repository in sub.
func gitWorktree(t *testing.T) (*worktreeTools, string) {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{".git/hooks", "sub/.git", "src"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for f, s := range map[string]string{".git/config": "token\n", "sub/.git/config": "token\n", "src/a.txt": "one\n"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w, err := newWorktreeTools(dir, &OpenAICompatRunner{})
	if err != nil {
		t.Fatal(err)
	}
	return w, dir
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// run_command may create links in the worktree, and these tools run outside the sandbox: a
// link must not open .git to them (PTM-825).
func TestWorktreeToolsRefuseGitThroughSymlinks(t *testing.T) {
	w, dir := gitWorktree(t)
	symlink(t, ".git", filepath.Join(dir, "dotgit"))
	symlink(t, "dotgit", filepath.Join(dir, "chain"))
	symlink(t, ".git/config", filepath.Join(dir, "cfg"))
	symlink(t, ".git/hooks", filepath.Join(dir, "hooks"))
	symlink(t, "sub/.git", filepath.Join(dir, "nested"))

	for _, p := range []string{
		"dotgit/config", "chain/config", "cfg", "hooks/pre-commit", "nested/config", "dotgit/new/file",
		"sub/.git/config", ".GIT/config", "sub/.Git/config", filepath.Join(dir, "dotgit", "config"),
	} {
		_, readErr := w.readFile(p, 0, 0)
		_, writeErr := w.writeFile(p, "evil")
		_, editErr := w.editFile(p, "token", "evil", false)
		for op, err := range map[string]error{"read": readErr, "write": writeErr, "edit": editErr} {
			if err == nil || !strings.Contains(err.Error(), ".git is off limits") {
				t.Errorf("%s %s: %v, want .git is off limits", op, p, err)
			}
		}
	}
	for _, p := range []string{"dotgit", "chain", "nested"} {
		if out, err := w.listFiles(p); err == nil {
			t.Errorf("list %s: %q", p, out)
		}
		if out, err := w.search("token", p); err == nil {
			t.Errorf("search %s: %q", p, out)
		}
	}
	for _, f := range []string{".git/config", "sub/.git/config"} {
		if b, err := os.ReadFile(filepath.Join(dir, f)); err != nil || string(b) != "token\n" {
			t.Errorf("%s changed: %q %v", f, b, err)
		}
	}
	if len(w.changed) != 0 {
		t.Errorf("changed: %v", w.changedFiles())
	}
}

// In a linked worktree .git is a file naming the git directory: rewriting it redirects the host's git.
func TestWorktreeToolsRefuseGitFileThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	gitFile := filepath.Join(dir, ".git")
	if err := os.WriteFile(gitFile, []byte("gitdir: good\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlink(t, ".git", filepath.Join(dir, "x"))
	w, err := newWorktreeTools(dir, &OpenAICompatRunner{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.writeFile("x", "gitdir: evil\n"); err == nil {
		t.Error("write_file through a link to .git succeeded")
	}
	if b, _ := os.ReadFile(gitFile); string(b) != "gitdir: good\n" {
		t.Errorf(".git is now %q", b)
	}
}

func TestWorktreeToolsWriteAndEditRefuseSymlinks(t *testing.T) {
	w, dir := gitWorktree(t)
	symlink(t, "src/a.txt", filepath.Join(dir, "link.txt"))
	symlink(t, "src", filepath.Join(dir, "srclink"))

	if out, err := w.readFile("link.txt", 0, 0); err != nil || out != "one\n" {
		t.Errorf("read through a link inside the worktree: %q %v", out, err)
	}
	if _, err := w.writeFile("link.txt", "two\n"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("write to a link: %v", err)
	}
	if _, err := w.editFile("link.txt", "one", "two", false); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("edit of a link: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "src/a.txt")); string(b) != "one\n" {
		t.Errorf("src/a.txt changed: %q", b)
	}

	// Through a linked directory the real file is written, and reported under its real name.
	if _, err := w.writeFile("srclink/new/b.txt", "b\n"); err != nil {
		t.Fatal(err)
	}
	if got := w.changedFiles(); len(got) != 1 || got[0] != "src/new/b.txt" {
		t.Errorf("changed files: %v", got)
	}
	// Names that only start with .git are ordinary files.
	if _, err := w.writeFile(".github/workflows/ci.yml", "on: push\n"); err != nil {
		t.Errorf(".github: %v", err)
	}
}
