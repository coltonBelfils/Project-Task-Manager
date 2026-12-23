package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const leak = "s3cr3tleak"

func write(t *testing.T, path, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// tokenRepo is a linked worktree whose repository keeps credentials in its config, in every
// form git reads, with one changed file.
func tokenRepo(t *testing.T) (wt, common string) {
	t.Helper()
	wt = linkedWorktree(t)
	common = git(t, wt, "rev-parse", "--path-format=absolute", "--git-common-dir")
	write(t, filepath.Join(wt, "a.txt"), "one\n")
	git(t, wt, "add", "a.txt")
	git(t, wt, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "add a")
	write(t, filepath.Join(wt, "a.txt"), "two\n")
	git(t, wt, "remote", "add", "origin", "https://user:"+leak+"@example.com/r.git")
	git(t, wt, "config", "http.https://example.com/.extraheader", "AUTHORIZATION: basic "+leak)
	git(t, wt, "config", "alias.lol", "log --oneline")
	git(t, wt, "config", "extensions.worktreeConfig", "true")
	git(t, wt, "config", "--worktree", "github.token", leak)
	write(t, filepath.Join(common, "modules", "lib", "sub", "config"), "[remote \"origin\"]\n\turl = https://"+leak+"@example.com/sub.git\n")
	return wt, common
}

func TestSandboxHidesCredentials(t *testing.T) {
	sb := testSandbox(t)
	wt, common := tokenRepo(t)
	plain := t.TempDir()
	git(t, plain, "init", "-q")
	git(t, plain, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
	git(t, plain, "remote", "add", "origin", "https://"+leak+"@example.com/r.git")
	cargo := t.TempDir()
	write(t, filepath.Join(cargo, "credentials.toml"), "[registry]\ntoken = \""+leak+"\"\n")
	write(t, filepath.Join(cargo, "credentials"), leak)
	write(t, filepath.Join(cargo, "config.toml"), "[net]\noffline = true\n[registries.x]\nindex = \"https://u:"+leak+"@example.com/i\"\ntoken = \""+leak+"\"\n")
	write(t, filepath.Join(cargo, "registry", "kept"), "crate")
	link := filepath.Join(t.TempDir(), "cargo")
	if err := os.Symlink(cargo, link); err != nil {
		t.Fatal(err)
	}

	for _, home := range []string{cargo, link} {
		t.Setenv("CARGO_HOME", home)
		for _, dir := range []string{wt, plain} {
			run := func(script string) string {
				t.Helper()
				res := RunScript(t.Context(), ScriptSpec{Shell: script, Dir: dir, CleanEnv: true, Sandbox: sb})
				return res.Output
			}
			for _, d := range []string{cargo, home, "$CARGO_HOME", "$HOME", common, filepath.Join(dir, ".git"), "$(git rev-parse --git-dir)"} {
				if out := run(`grep -r ` + leak + ` "` + d + `"/ 2>/dev/null; grep -rh ` + leak + ` "` + d + `" 2>/dev/null; true`); strings.Contains(out, leak) {
					t.Errorf("%s shows a credential in %s:\n%s", dir, d, out)
				}
			}
			if out := run("git config --list; git remote -v"); strings.Contains(out, leak) || !strings.Contains(out, "example.com/r.git") {
				t.Errorf("git config in %s:\n%s", dir, out)
			}
			if out := run("cat $CARGO_HOME/registry/kept $CARGO_HOME/config.toml"); !strings.Contains(out, "crate") || !strings.Contains(out, "offline = true") {
				t.Errorf("CARGO_HOME lacks what a build needs: %s", out)
			}
		}
	}
	run := func(script string) string {
		return RunScript(t.Context(), ScriptSpec{Shell: script, Dir: wt, CleanEnv: true, Sandbox: sb}).Output
	}
	if out := run("mkdir -p d && cd d && git status --short && git diff && git lol"); !strings.Contains(out, "M ../a.txt") ||
		!strings.Contains(out, "+two") || !strings.Contains(out, "add a") {
		t.Errorf("git in the worktree:\n%s", out)
	}
	// Repositories a test makes are not this checkout.
	if out := run("git init -q $TMPDIR/new && cd $TMPDIR/new && git remote add o https://example.com/new && git remote -v; cd " + wt +
		" && git init -q nested && git -C nested remote add o https://example.com/nested && git -C nested remote -v"); !strings.Contains(out, "example.com/new") ||
		!strings.Contains(out, "example.com/nested") || strings.Contains(out, "r.git") {
		t.Errorf("a new repository:\n%s", out)
	}
	if got := git(t, wt, "config", "remote.origin.url"); !strings.Contains(got, leak) {
		t.Errorf("the real config was changed: %s", got)
	}
}

func TestSandboxOfflineCargoBuild(t *testing.T) {
	sb := testSandbox(t)
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo not installed")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "Cargo.toml"), "[package]\nname = \"x\"\nversion = \"0.1.0\"\nedition = \"2021\"\n")
	write(t, filepath.Join(dir, "src", "main.rs"), "fn main() { println!(\"built\"); }\n")
	home := t.TempDir()
	t.Setenv("CARGO_HOME", home)
	write(t, filepath.Join(home, "credentials.toml"), "[registry]\ntoken = \""+leak+"\"\n")
	write(t, filepath.Join(home, "config.toml"), "[registries.x]\nindex = \"sparse+https://u:"+leak+"@example.com/i/\"\ntoken = \""+leak+"\"\n")
	res := RunScript(t.Context(), ScriptSpec{Shell: "cargo run --offline", Dir: dir, CleanEnv: true, Sandbox: sb})
	if !res.OK() || !strings.Contains(res.Output, "built") {
		t.Fatalf("cargo: %s %s", res.Err, res.Output)
	}
}

func TestSeatbeltHidesCredentials(t *testing.T) {
	wt, common := tokenRepo(t)
	home := t.TempDir()
	cargo := filepath.Join(home, ".cargo")
	write(t, filepath.Join(cargo, "credentials.toml"), leak)
	write(t, filepath.Join(cargo, "config.toml"), "token = \""+leak+"\"\n")
	write(t, filepath.Join(cargo, "registry", "kept"), "crate")
	goenv := write(t, filepath.Join(home, "goenv"), "GOFLAGS=-mod=mod\nGOPROXY=https://u:"+leak+"@example.com\n")
	tmpHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Sandbox{Seatbelt: "/usr/bin/sandbox-exec", home: home}
	argv, env, err := s.wrap([]string{"true"}, wt, tmpHome, []string{"PATH=" + os.Getenv("PATH"), "CARGO_HOME=" + cargo, "GOENV=" + goenv})
	if err != nil {
		t.Fatal(err)
	}
	profile, real := argv[2], func(p string) string {
		p, err := filepath.EvalSymlinks(p)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	lastAllow := strings.LastIndex(profile, "(allow file-read*")
	for _, p := range []string{filepath.Join(common, "config"), filepath.Join(cargo, "credentials.toml"), filepath.Join(cargo, "config.toml"), goenv,
		filepath.Join(common, "modules", "lib", "sub", "config"), git(t, wt, "rev-parse", "--path-format=absolute", "--git-dir") + "/config.worktree"} {
		if rule(profile, "(deny file-read-data", "literal", real(p)) < lastAllow {
			t.Errorf("%s is readable", p)
		}
	}
	if rule(profile, "(allow file-read*", "subpath", cargo) >= 0 {
		t.Error("the whole CARGO_HOME is readable")
	}
	_ = filepath.WalkDir(tmpHome, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), leak) {
				t.Errorf("%s holds a credential", p)
			}
		}
		return err
	})

	// What the command gets instead works with the real files unreadable (only checked here by
	// what it says: this runs unconfined).
	run := func(script string) string {
		cmd := exec.Command("sh", "-c", script)
		cmd.Dir, cmd.Env = wt, append(slices.Clone(env), "HOME="+tmpHome)
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	out := run("git config --list; git status --short; git diff; git lol; mkdir -p d; cd d; git status --short; cd ..; git -C d status --short; git rev-parse --show-toplevel")
	if strings.Contains(out, leak) || !strings.Contains(out, "+two") || !strings.Contains(out, "add a") || strings.Count(out, "a.txt\n") < 3 ||
		!strings.Contains(out, "remote.origin.url=https://example.com/r.git") || !strings.Contains(out, "\n"+wt+"\n") {
		t.Errorf("git through the shadow directory:\n%s", out)
	}
	if out := run("git init -q nested && git -C nested config --list && git -C nested rev-parse --show-toplevel"); strings.Contains(out, "example.com") || !strings.Contains(out, wt+"/nested") {
		t.Errorf("a nested repository:\n%s", out)
	}
	if out := run(`cat "$CARGO_HOME/registry/kept" "$CARGO_HOME/config.toml" "$GOENV"; ls "$CARGO_HOME"`); strings.Contains(out, leak) || strings.Contains(out, "credentials") ||
		!strings.Contains(out, "crate") || !strings.Contains(out, "GOFLAGS=-mod=mod") {
		t.Errorf("toolchain files:\n%s", out)
	}
}

// Without credentials nothing is replaced, on either system.
func TestCleanConfigIsUsedAsItIs(t *testing.T) {
	wt := linkedWorktree(t)
	git(t, wt, "remote", "add", "origin", "git@github.com:o/r.git")
	git(t, wt, "remote", "add", "two", "ssh://git@github.com/o/r.git")
	for _, s := range []*Sandbox{{Bwrap: "bwrap"}, {Seatbelt: "/usr/bin/sandbox-exec"}} {
		home := t.TempDir()
		path := "PATH=" + os.Getenv("PATH")
		_, env, err := s.wrap([]string{"true"}, wt, home, []string{path})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(home, shadowName)); err == nil || !slices.Contains(env, path) {
			t.Errorf("%+v replaced a file without credentials: %q", s, env)
		}
	}
}

func TestRedactConfigs(t *testing.T) {
	keep := "[core]\n\tbare = false\n# note \\\n[remote \"origin\"]\n\turl = git@github.com:o/r.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[user]\n\tsigningkey = ABC\n"
	if got := redactGitConfig(keep); got != keep {
		t.Errorf("changed a config without credentials:\n%s", got)
	}
	for _, line := range []string{
		"[remote \"o\"]\n\turl = https://user:X@h/r", "[remote \"o\"]\n\turl = https://X@h/r", "[remote \"o\"]\n\turl = \"https://user:p@X@h/r\"",
		"[remote \"o\"]\n\turl = https://user:s3cr\\\n3tleak@h/r", "[url \"https://t:X@h/\"]\n\tinsteadOf = https://h/", "[http] extraHeader = Authorization: X",
		"[http]\n\tproxy = u:X@p:80", "[http]\n\tproxy = \"u:X@p:80\" # mine", "[remote \"o\"]\n\tproxy=u:\"X\"@p:80", "[http] proxy = X@p:80", "# proxy = u:X@p:80",
		"[http]\n\tproxy = u:p/X@p:80", "[http]\n\tproxy = http://u:p/X@p:80", "[http]\n\tproxy = http://u:X@p:80", "[remote \"o\"]\n\tpushurl = ssh://u:X@h/r", "[github]\n\toauth-token = X", "[sendemail]\n\tsmtpPass = X",
		"[credential]\n\thelper = \"!f() { echo password=X; }; f\"", "[remote \"o\"]\n\turl = https://h/r?private_token=X", "#\turl = https://u:X@h/r", "; token = X",
	} {
		in := keep + strings.ReplaceAll(line, "X", leak) + "\n[alias]\n\tst = status\n"
		out := redactGitConfig(in)
		if strings.Contains(strings.ReplaceAll(out, "\\\n", ""), leak) || !strings.Contains(out, "st = status") || !strings.Contains(out, "bare = false") {
			t.Errorf("%q became:\n%s", line, out)
		}
	}
	for _, line := range []string{`token = "X"`, `"token" = 'X'`, `x = { index = "https://h/i", token = "X" }`, "secret-key = \"\"\"\nX\"\"\"",
		`registry.token="X"`, `MY_API_KEY = { value = "X", force = true }`, `proxy = "u:X@h:80"`, `index = "sparse+https://u:X@h/i"`} {
		out := redactCargoConfig("[net]\noffline = true\n" + strings.ReplaceAll(line, "X", leak) + "\n[build]\njobs = 2\n")
		if strings.Contains(out, leak) || !strings.Contains(out, "offline = true") || !strings.Contains(out, "jobs = 2") {
			t.Errorf("%q became:\n%s", line, out)
		}
	}
}

// PTM-964: git accepts a proxy without a scheme, and the clean copy must still be valid.
func TestRedactedProxyStillWorks(t *testing.T) {
	for in, want := range map[string]string{
		"u:p@h:80":                 "h:80",
		`"u:p@h:80" # ask me@work`: "h:80",
		"http://u:p@h:80 ; note":   "http://h:80",
		"h:80 # me@work":           "h:80",
		`socks5://u:"a b"@h:80`:    "socks5://h:80",
	} {
		f := write(t, filepath.Join(t.TempDir(), "config"), redactGitConfig("[http]\n\tproxy = "+in+"\n"))
		if got := git(t, t.TempDir(), "config", "--file", f, "http.proxy"); strings.TrimSpace(got) != want {
			t.Errorf("proxy = %s: git reads %q, want %q", in, got, want)
		}
	}
}

// PTM-964: gitConfigs must look for an included file under the name git reads.
func TestIncludedConfigsAreFound(t *testing.T) {
	wt, common := tokenRepo(t)
	config := filepath.Join(common, "config")
	for _, line := range []string{"extra.inc", "extra.inc # comment", "extra.inc ; comment", "extra.inc\t#comment", `"extra.inc"`, `"extra.inc" # comment`, `ex"tra".inc`, "extra\\\n.inc"} {
		write(t, config, "[core]\n\tbare = false\n[include]\n\tpath = "+line+"\n")
		extra := write(t, filepath.Join(common, "extra.inc"), "[http]\n\tproxy = u:"+leak+"@h:80\n")
		if got := git(t, wt, "config", "--file", config, "--includes", "http.proxy"); !strings.Contains(got, leak) {
			t.Fatalf("path = %s: git does not read the file: %q", line, got)
		}
		if !slices.Contains(gitConfigs(wt), extra) {
			t.Errorf("path = %s: the included file is not masked", line)
		}
	}
}
