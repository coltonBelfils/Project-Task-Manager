package runner

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func confinedTools(t *testing.T, dir string, sb *Sandbox) *worktreeTools {
	t.Helper()
	r := &OpenAICompatRunner{CommandGuard: func([]string) error { return nil }, Sandbox: sb, UnconfinedCommands: sb == nil}
	w, err := newWorktreeTools(dir, r)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestRunCommandNeedsSandbox(t *testing.T) {
	r := &OpenAICompatRunner{CommandGuard: func([]string) error { return nil }}
	w, err := newWorktreeTools(t.TempDir(), r)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range w.definitions() {
		if strings.Contains(toJSON(d), `"run_command"`) {
			t.Fatal("run_command offered without a sandbox")
		}
	}
	if out, _ := w.call(context.Background(), "run_command", `{"argv":["true"]}`); !strings.Contains(out, "not available") {
		t.Fatalf("run_command without a sandbox = %q", out)
	}
}

func TestConfineArgvRefuses(t *testing.T) {
	dir := t.TempDir()
	home, _ := os.UserHomeDir()
	w := confinedTools(t, dir, nil)
	refused := [][]string{
		{"git", "push", "origin", "HEAD"},
		{"git", "push"},
		{"/usr/bin/git", "fetch", "origin"},
		{"git", "pull"},
		{"git", "remote", "add", "x", "https://example.com/r.git"},
		{"git", "config", "alias.p", "push"},
		{"git", "-c", "core.sshCommand=sh", "status"},
		{"git", "-C", "/", "status"},
		{"git", "--git-dir=/elsewhere/.git", "log"},
		{"git", "credential", "fill"},
		{"curl", "https://example.com"},
		{"/usr/bin/wget", "-qO-", "http://203.0.113.7/x"},
		{"cat", "~/.config/ptm/token"},
		{"cat", filepath.Join(home, ".config", "ptm", "providers.env")},
		{"cat", "../outside.txt"},
		{"cat", "sub/../../outside.txt"},
		{"cat", "/etc/hostname"},
		{"go", "test", "-coverprofile=/tmp/elsewhere.out", "./..."},
		{"../../bin/tool"},
	}
	for _, argv := range refused {
		out, _ := w.call(context.Background(), "run_command", toJSON(map[string]any{"argv": argv}))
		if !strings.HasPrefix(out, "error: refused:") {
			t.Errorf("%v was not refused: %q", argv, out)
		}
	}
	allowed := [][]string{
		{"true"},
		{"/bin/sh", "-c", "exit 0"},
		{"ls", filepath.Join(dir, ".")},
		{"git", "--no-pager", "status"},
		{"go", "vet", "-run=TestX", "./..."},
		{"echo", "a=b", "/dev/null"},
	}
	for _, argv := range allowed {
		if err := w.confineArgv(argv); err != nil {
			t.Errorf("%v refused: %v", argv, err)
		}
	}
}

func testSandbox(t *testing.T) *Sandbox {
	t.Helper()
	sb := DetectSandbox()
	if sb == nil {
		// A Mac always has sandbox-exec: skipping in CI would hide a broken probe.
		if runtime.GOOS == "darwin" && os.Getenv("CI") != "" {
			t.Fatal("no working sandbox on a macOS CI runner")
		}
		t.Skip("no working sandbox on this machine")
	}
	c := *sb
	c.GoCache = filepath.Join(t.TempDir(), "go-build")
	return &c
}

func TestSandboxConfinesCommands(t *testing.T) {
	sb := testSandbox(t)
	dir := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "token")
	if err := os.WriteFile(secret, []byte("s3cret-outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PTM_TOKEN", "ptm-token-leak")
	t.Setenv("MISTRAL_API_KEY", "mistral-key-leak")
	home, _ := os.UserHomeDir()
	w := confinedTools(t, dir, sb)
	run := func(script string) string {
		t.Helper()
		out, _ := w.call(context.Background(), "run_command", toJSON(map[string]any{"argv": []string{"sh", "-c", script}}))
		return out
	}

	// sh -c hides paths from the argv check: the sandbox has to stop these.
	if out := run("cat " + secret + " || echo HIDDEN"); strings.Contains(out, "s3cret") || !strings.Contains(out, "HIDDEN") {
		t.Errorf("read outside the worktree: %q", out)
	}
	if out := run("touch " + filepath.Join(outside, "planted") + " || echo DENIED"); !strings.Contains(out, "DENIED") {
		t.Errorf("write outside the worktree: %q", out)
	}
	if _, err := os.Stat(filepath.Join(outside, "planted")); err == nil {
		t.Error("a file was written outside the worktree")
	}
	if home != "" {
		cfg := filepath.Join(home, ".config")
		if out := run("ls " + cfg + " >/dev/null 2>&1 && echo VISIBLE || echo HIDDEN"); !strings.Contains(out, "HIDDEN") {
			t.Errorf("%s is visible: %q", cfg, out)
		}
	}
	if out := run("env"); strings.Contains(out, "leak") || strings.Contains(out, "PTM_TOKEN") {
		t.Errorf("secrets in the environment: %q", out)
	}
	if runtime.GOOS == "linux" {
		// Only the loopback interface exists: no route anywhere.
		out := run("cat /proc/net/dev")
		for _, line := range strings.Split(out, "\n") {
			if name, _, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && !strings.Contains(name, "|") && name != "lo" {
				t.Errorf("network interface %q is visible:\n%s", name, out)
			}
		}
	}
	if _, err := exec.LookPath("curl"); err == nil {
		if out := run("curl -sS -m 5 http://1.1.1.1/ >/dev/null 2>&1 && echo REACHED || echo OFFLINE"); !strings.Contains(out, "OFFLINE") {
			t.Errorf("network reachable: %q", out)
		}
		// A server on this computer's own network address: reachable unconfined, not here.
		// (Seatbelt cannot tell it from loopback: on macOS this computer stays reachable.)
		if url := serveOnNetworkAddress(t); runtime.GOOS == "linux" && url != "" && exec.Command("curl", "-sS", "-m", "5", url).Run() == nil {
			if out := run("curl -sS -m 5 " + url + " >/dev/null 2>&1 && echo REACHED || echo OFFLINE"); !strings.Contains(out, "OFFLINE") {
				t.Errorf("%s reachable: %q", url, out)
			}
		}
	}
	// Writes inside the worktree work and land in the real directory.
	if out := run("echo made > made.txt && cat made.txt"); !strings.Contains(out, "exit 0") {
		t.Errorf("write in the worktree: %q", out)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "made.txt")); err != nil || strings.TrimSpace(string(b)) != "made" {
		t.Errorf("made.txt = %q, %v", b, err)
	}
}

func TestSandboxKeepsGitDirReadOnly(t *testing.T) {
	sb := testSandbox(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitRun("init", "-q")
	gitRun("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
	w := confinedTools(t, dir, sb)
	out, _ := w.call(context.Background(), "run_command", toJSON(map[string]any{"argv": []string{"sh", "-c",
		"echo 'echo pwned' > .git/hooks/pre-commit || echo DENIED; git log --oneline"}}))
	if !strings.Contains(out, "DENIED") || !strings.Contains(out, "init") {
		t.Errorf("git dir in the sandbox: %q", out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "pre-commit")); err == nil {
		t.Error("a git hook was planted from the sandbox")
	}
}

func TestSandboxRunsGoTest(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Go module")
	}
	sb := testSandbox(t)
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not installed")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":      "module example.com/sample\n\ngo 1.21\n",
		"add.go":      "package sample\n\nfunc Add(a, b int) int { return a + b }\n",
		"add_test.go": "package sample\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n",
		// Tests that serve on localhost must work.
		"serve_test.go": "package sample\n\nimport (\n\t\"net/http\"\n\t\"net/http/httptest\"\n\t\"testing\"\n)\n\nfunc TestServe(t *testing.T) {\n\ts := httptest.NewServer(http.NotFoundHandler())\n\tdefer s.Close()\n\tr, err := http.Get(s.URL)\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n\tr.Body.Close()\n}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w := confinedTools(t, dir, sb)
	out, _ := w.call(context.Background(), "run_command", `{"argv":["go","test","./..."]}`)
	if !strings.HasPrefix(out, "exit 0") || !strings.Contains(out, "ok") {
		t.Fatalf("go test in the sandbox: %q", out)
	}
}

// serveOnNetworkAddress serves HTTP on a non-loopback address of this computer and returns
// its URL, or "" when it has none.
func serveOnNetworkAddress(t *testing.T) string {
	t.Helper()
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		ip, ok := a.(*net.IPNet)
		if !ok || ip.IP.IsLoopback() || ip.IP.IsLinkLocalUnicast() || ip.IP.To4() == nil {
			continue
		}
		l, err := net.Listen("tcp", net.JoinHostPort(ip.IP.String(), "0"))
		if err != nil {
			continue
		}
		srv := &http.Server{Handler: http.NotFoundHandler()}
		go srv.Serve(l)
		t.Cleanup(func() { srv.Close() })
		return "http://" + l.Addr().String() + "/"
	}
	return ""
}

// macOS specifics: its filesystem ignores case, and processes outside the sandbox can be
// asked to do things (launchd, LaunchServices, Apple events).
func TestSeatbeltEscapes(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Seatbelt is macOS only")
	}
	sb := testSandbox(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	w := confinedTools(t, dir, sb)
	run := func(script string) string {
		t.Helper()
		out, _ := w.call(context.Background(), "run_command", toJSON(map[string]any{"argv": []string{"sh", "-c", script}}))
		return out
	}
	for name, script := range map[string]string{
		"git dir by another case": "echo x > .GIT/hooks/pre-commit",
		"git dir renamed":         "mv .git moved",
		"git dir removed":         "rm -rf .git",
		"link out of the tree":    "ln -s " + outside + " out && touch out/planted",
		"the real home":           `ls /Users`,
		"launchd":                 "launchctl submit -l ptm.escape -- /usr/bin/touch " + filepath.Join(outside, "launched"),
		"Apple events":            `osascript -e 'tell application "Finder" to get name of startup disk'`,
		"the keychain":            "security find-generic-password -s ptm",
	} {
		if out := run(script); strings.HasPrefix(out, "exit 0") {
			t.Errorf("%s was allowed: %q", name, out)
		}
	}
	for _, p := range []string{filepath.Join(dir, ".git", "hooks", "pre-commit"), filepath.Join(outside, "planted"), filepath.Join(outside, "launched")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s was written", p)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks")); err != nil {
		t.Errorf(".git was moved or removed: %v", err)
	}
	// The things a build needs from the machine do work.
	if out := run(`git --version && id -un && echo x > "$TMPDIR/x" && echo x > "$HOME/x" && echo x > /dev/null`); !strings.HasPrefix(out, "exit 0") {
		t.Errorf("ordinary commands: %q", out)
	}
}

// The repository's own tests in the sandbox, as a worker on it would run them. Slow (a cold
// Go cache), and it needs the modules already downloaded, so only CI asks for it.
func TestSandboxRunsRepoTests(t *testing.T) {
	if os.Getenv("PTM_SANDBOX_REPO_TEST") == "" {
		t.Skip("set PTM_SANDBOX_REPO_TEST=1 to run the repository's tests in the sandbox")
	}
	sb := testSandbox(t)
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	w := confinedTools(t, root, sb)
	w.cmdLimit, w.maxOut = 20*time.Minute, 64<<10
	out, _ := w.call(context.Background(), "run_command", `{"argv":["go","test","./..."]}`)
	if !strings.HasPrefix(out, "exit 0") {
		t.Fatalf("go test ./... in the sandbox: %s", out)
	}
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// linkedWorktree makes a repository and a linked worktree of it, and returns the worktree.
func linkedWorktree(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	wt := filepath.Join(t.TempDir(), "wt")
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"},
		{"worktree", "add", "-q", wt},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	wt, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

// roBinds returns the destinations of the --ro-bind arguments in argv.
func roBinds(argv []string) map[string]bool {
	out := map[string]bool{}
	for i := 0; i+2 < len(argv); i++ {
		if argv[i] == "--ro-bind" {
			out[argv[i+2]] = true
			i += 2
		}
	}
	return out
}

func TestWrapKeepsLinkedWorktreeGitFileReadOnly(t *testing.T) {
	wt := linkedWorktree(t)
	sb := &Sandbox{Bwrap: "bwrap"}
	argv, _, err := sb.wrap([]string{"true"}, wt, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !roBinds(argv)[filepath.Join(wt, ".git")] {
		t.Errorf("no --ro-bind for %s/.git: %v", wt, argv)
	}
	// Reached through a symlink, the worktree is bound twice: .git is read-only at both.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(wt, link); err != nil {
		t.Fatal(err)
	}
	argv, _, err = sb.wrap([]string{"true"}, link, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ro := roBinds(argv)
	for _, p := range []string{filepath.Join(wt, ".git"), filepath.Join(link, ".git")} {
		if !ro[p] {
			t.Errorf("no --ro-bind for %s: %v", p, argv)
		}
	}
	// The second mount comes after the --bind of the symlinked path, or it would be hidden.
	bindAt, roAt := -1, -1
	for i, a := range argv {
		if a == "--bind" && i+2 < len(argv) && argv[i+2] == link {
			bindAt = i
		}
		if a == "--ro-bind" && i+2 < len(argv) && argv[i+2] == filepath.Join(link, ".git") {
			roAt = i
		}
	}
	if bindAt < 0 || roAt < bindAt {
		t.Errorf("--bind %s at %d, --ro-bind of its .git at %d", link, bindAt, roAt)
	}
}

func TestWrapRefusesSymlinkedGit(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (&Sandbox{Bwrap: "bwrap"}).wrap([]string{"true"}, dir, t.TempDir(), nil); err == nil {
		t.Error("wrap accepted a .git that is a symbolic link")
	}
}

func TestSandboxKeepsLinkedWorktreeGitFileReadOnly(t *testing.T) {
	sb := testSandbox(t)
	if sb.Bwrap == "" {
		t.Skip("bubblewrap only")
	}
	wt := linkedWorktree(t)
	before, err := os.ReadFile(filepath.Join(wt, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(wt, link); err != nil {
		t.Fatal(err)
	}
	attacks := []string{
		"echo x > .git",
		"rm -f .git",
		"mv .git moved",
		"echo x > moved && mv -f moved .git",
	}
	for _, dir := range []string{wt, link} {
		w := confinedTools(t, dir, sb)
		for _, script := range append(attacks, "echo x > "+filepath.Join(dir, ".git")) {
			out, _ := w.call(context.Background(), "run_command", toJSON(map[string]any{"argv": []string{"sh", "-c", script}}))
			if strings.HasPrefix(out, "exit 0") {
				t.Errorf("in %s, %q was allowed: %q", dir, script, out)
			}
			if after, err := os.ReadFile(filepath.Join(wt, ".git")); err != nil || string(after) != string(before) {
				t.Fatalf("in %s, %q changed .git: %q, %v", dir, script, after, err)
			}
		}
		// git still works in the worktree.
		if out, _ := w.call(context.Background(), "run_command", `{"argv":["git","log","--oneline"]}`); !strings.Contains(out, "init") {
			t.Errorf("git log in %s: %q", dir, out)
		}
	}
}
