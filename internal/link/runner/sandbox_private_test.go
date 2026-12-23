package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// privateLayout is a home (reached through a link, as /home is on some systems) with private
// folders, one of them a link to elsewhere, and a worktree outside it.
type privateLayout struct {
	root, home, realHome, work, tmpHome string
}

func newPrivateLayout(t *testing.T) privateLayout {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := privateLayout{root: root, home: filepath.Join(root, "home", "u"), realHome: filepath.Join(root, "disk", "u"),
		work: filepath.Join(root, "work"), tmpHome: filepath.Join(root, "tmphome")}
	for _, d := range []string{l.realHome, l.work, l.tmpHome, filepath.Join(root, "dotfiles", "claude", "bin"), filepath.Join(root, "tools")} {
		mkdirAll(t, d)
	}
	linkTo(t, filepath.Join(root, "disk"), filepath.Join(root, "home"))
	for _, d := range []string{".local/state/ptm/runs", ".local/share/x", ".local/bin", ".local/go", ".t3/bin", ".codex/bin", ".cursor/bin", ".ssh", "go/bin"} {
		mkdirAll(t, filepath.Join(l.realHome, d))
	}
	write(t, filepath.Join(l.realHome, ".claude.json"), "{}")
	linkTo(t, filepath.Join(root, "dotfiles", "claude"), filepath.Join(l.realHome, ".claude"))
	linkTo(t, filepath.Join(l.realHome, ".codex"), filepath.Join(root, "tools", "codex"))
	linkTo(t, filepath.Join(l.realHome, ".local"), filepath.Join(root, "tools", "local"))
	linkTo(t, l.realHome, filepath.Join(root, "tools", "home"))
	return l
}

func mkdirAll(t *testing.T, d string) {
	t.Helper()
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
}

func linkTo(t *testing.T, to, at string) {
	t.Helper()
	if err := os.Symlink(to, at); err != nil {
		t.Fatal(err)
	}
}

// PTM-837: whatever PATH or a toolchain variable names, neither sandbox shows a private folder:
// not by its own path, not through a folder that contains it, a link, or the home's real path.
func TestSandboxNeverShowsPrivateFolders(t *testing.T) {
	l := newPrivateLayout(t)
	private := []string{
		".local/state/ptm", ".t3/bin", ".codex/bin", ".cursor/bin", ".claude.json", ".ssh", // inside
		".local", "", "..", // above
		".claude/bin", // through a link
	}
	var hidden []string
	for _, h := range []string{l.home, l.realHome} {
		for _, p := range private {
			hidden = append(hidden, filepath.Join(h, p))
		}
	}
	tools := filepath.Join(l.root, "tools")
	hidden = append(hidden, filepath.Join(l.root, "dotfiles"), filepath.Join(l.root, "dotfiles", "claude", "bin"),
		filepath.Join(tools, "codex"), filepath.Join(tools, "codex", "bin"), filepath.Join(tools, "local"), filepath.Join(tools, "home"))
	shown := []string{filepath.Join(l.home, ".local", "bin"), filepath.Join(l.home, ".local", "go"), filepath.Join(l.realHome, "go", "bin"), filepath.Join(tools, "local", "bin")}
	env := []string{"PATH=" + strings.Join(append(slices.Clone(hidden), shown...), string(os.PathListSeparator)),
		"GOPATH=" + filepath.Join(l.home, ".local"), "GOROOT=" + filepath.Join(tools, "local")}

	bwrap, _, err := (&Sandbox{Bwrap: "bwrap", home: l.home}).wrap([]string{"true"}, l.work, l.tmpHome, env)
	if err != nil {
		t.Fatal(err)
	}
	seatbelt, _, err := (&Sandbox{Seatbelt: sandboxExec, home: l.home}).wrap([]string{"true"}, l.work, l.tmpHome, env)
	if err != nil {
		t.Fatal(err)
	}
	binds := roBinds(bwrap)
	allowed := func(p string) bool { return rule(seatbelt[2], "(allow file-read*", "subpath", p) >= 0 }
	for _, p := range hidden {
		if binds[p] {
			t.Errorf("bwrap shows %s", p)
		}
		if allowed(p) {
			t.Errorf("seatbelt shows %s", p)
		}
	}
	for _, p := range shown {
		if !binds[p] {
			t.Errorf("bwrap hides %s", p)
		}
		if !allowed(p) {
			t.Errorf("seatbelt hides %s", p)
		}
	}
	// A private folder that is a link is denied where it really is, too.
	if rule(seatbelt[2], "(deny file-read*", "subpath", filepath.Join(l.root, "dotfiles", "claude")) < 0 {
		t.Error("seatbelt does not deny the target of a linked private folder")
	}
	// The system's own folders stay, wherever a private one links to.
	if err := os.Remove(filepath.Join(l.realHome, ".claude")); err != nil {
		t.Fatal(err)
	}
	linkTo(t, "/usr/share", filepath.Join(l.realHome, ".claude"))
	if bwrap, _, err = (&Sandbox{Bwrap: "bwrap", home: l.home}).wrap([]string{"true"}, l.work, l.tmpHome, env); err != nil || !roBinds(bwrap)["/usr"] {
		t.Errorf("a private folder linked into /usr took /usr away: %v", err)
	}
}

// A worktree whose repository lives in a private folder (agent apps keep clones and worktrees in
// theirs) still has its git directories, and nothing else of that folder.
func TestSandboxShowsGitDirsInPrivateFolder(t *testing.T) {
	l := newPrivateLayout(t)
	t3 := filepath.Join(l.realHome, ".t3")
	repo, wt := filepath.Join(t3, "repo"), filepath.Join(t3, "worktrees", "wt")
	mkdirAll(t, repo)
	git(t, repo, "init", "-q")
	git(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
	git(t, repo, "worktree", "add", "-q", wt)
	common := filepath.Join(repo, ".git")

	bwrap, _, err := (&Sandbox{Bwrap: "bwrap", home: l.home}).wrap([]string{"true"}, wt, l.tmpHome, nil)
	if err != nil {
		t.Fatal(err)
	}
	if binds := roBinds(bwrap); !binds[common] || binds[repo] || binds[t3] {
		t.Errorf("bwrap binds %v", binds)
	}
	seatbelt, _, err := (&Sandbox{Seatbelt: sandboxExec, home: l.home}).wrap([]string{"true"}, wt, l.tmpHome, nil)
	if err != nil {
		t.Fatal(err)
	}
	if deny, allow := rule(seatbelt[2], "(deny file-read*", "subpath", t3), rule(seatbelt[2], "(allow file-read*", "subpath", common); deny < 0 || allow < deny {
		t.Errorf("seatbelt: .t3 denied at %d, its git directory allowed at %d", deny, allow)
	}

	// A "gitdir:" that names a private folder which is no git directory shows nothing.
	fake := filepath.Join(l.root, "fake")
	mkdirAll(t, fake)
	ssh := filepath.Join(l.realHome, ".ssh")
	write(t, filepath.Join(fake, ".git"), "gitdir: "+ssh+"\n")
	if bwrap, _, err = (&Sandbox{Bwrap: "bwrap", home: l.home}).wrap([]string{"true"}, fake, l.tmpHome, nil); err != nil || roBinds(bwrap)[ssh] {
		t.Errorf("bwrap shows .ssh as a git directory (%v)", err)
	}
	if seatbelt, _, err = (&Sandbox{Seatbelt: sandboxExec, home: l.home}).wrap([]string{"true"}, fake, l.tmpHome, nil); err != nil || rule(seatbelt[2], "(allow file-read*", "subpath", ssh) >= 0 {
		t.Errorf("seatbelt shows .ssh as a git directory (%v)", err)
	}
}

// Seatbelt matches resolved paths: a git directory reached through a link is denied where it is.
func TestSeatbeltDeniesWritesToResolvedGitDirs(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	store := filepath.Join(work, "store") // a git directory inside the writable worktree
	mkdirAll(t, store)
	write(t, filepath.Join(store, "HEAD"), "ref: refs/heads/main\n")
	linkTo(t, store, filepath.Join(root, "link"))
	write(t, filepath.Join(work, ".git"), "gitdir: "+filepath.Join(root, "link")+"\n")
	argv, _, err := (&Sandbox{Seatbelt: sandboxExec}).wrap([]string{"true"}, work, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if rule(argv[2], "(deny file-write*", "subpath", store) < rule(argv[2], "(allow file-read* file-write*", "subpath", work) {
		t.Errorf("%s can be written:\n%s", store, argv[2])
	}
	if argv, _, err = (&Sandbox{Bwrap: "bwrap"}).wrap([]string{"true"}, work, t.TempDir(), nil); err != nil || !roBinds(argv)[store] {
		t.Errorf("bwrap leaves %s writable (%v): %v", store, err, argv)
	}
}

func TestSeatbeltRefusesSymlinkedGit(t *testing.T) {
	dir := t.TempDir()
	linkTo(t, t.TempDir(), filepath.Join(dir, ".git"))
	if _, _, err := (&Sandbox{Seatbelt: sandboxExec}).wrap([]string{"true"}, dir, t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("wrap accepted a .git that is a symbolic link: %v", err)
	}
}

// T3 Code's folder holds agents' MCP settings wherever $T3CODE_HOME puts it.
func TestMovedT3HomeIsPrivate(t *testing.T) {
	home := t.TempDir()
	t3 := filepath.Join(home, "apps", "t3")
	t.Setenv("T3CODE_HOME", t3)
	priv := privatePathsOf(home)
	for _, p := range []string{t3, filepath.Join(home, ".t3"), filepath.Join(home, ".claude.json"), filepath.Join(home, ".ssh")} {
		if !slices.Contains(priv.dirs, p) {
			t.Errorf("%s is not private", p)
		}
	}
}
