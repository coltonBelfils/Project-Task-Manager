package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"ptm/internal/harness"
)

// Sandbox confines a command a model chose: with bubblewrap (bwrap) on Linux, and with
// sandbox-exec on macOS (see seatbelt.go). On Linux it has no network, no view of
// the user's home or of ptm's configuration, and nothing writable but the command's
// working directory, a fresh HOME, /tmp and a Go build cache kept apart from the user's.
// The filesystem it sees is built from an allowlist:
//
//   - read-only: /usr, /bin, /sbin, /lib*, /opt, a short list of /etc entries (users,
//     certificates, linker cache, alternatives), every directory on PATH that neither is in
//     nor holds one of the home's private folders, the Go and Rust toolchains and module caches (GOPATH,
//     GOROOT, RUSTUP_HOME, the parts of CARGO_HOME a build needs) and the repository's git
//     directories, with credentials taken out of their config files (sandbox_secrets.go);
//   - writable: the working directory, HOME (the temporary one CleanEnv sets) and the
//     sandbox's own GOCACHE under the user cache directory (ptm/sandbox/go-build);
//   - fresh: /tmp, /proc and /dev.
//
// Every namespace is unshared (network included), the command gets a new session and dies
// with its parent. GOPROXY=off makes a module download fail at once instead of hanging.
type Sandbox struct {
	// Bwrap is the bubblewrap executable.
	Bwrap string
	// Seatbelt is the sandbox-exec executable, set instead of Bwrap on macOS.
	Seatbelt string
	// GoCache is the writable Go build cache inside the sandbox ("" = no Go cache).
	GoCache string
	// home is the real home directory, whose private folders are never bound.
	home string
}

var (
	sandboxOnce sync.Once
	sandboxVal  *Sandbox
)

// DetectSandbox returns a working Sandbox, or nil when this machine cannot confine a command
// (Linux without bwrap or user namespaces, macOS where sandbox-exec cannot apply a profile,
// as inside another sandbox, or another OS). The probe runs once.
func DetectSandbox() *Sandbox {
	sandboxOnce.Do(func() { sandboxVal = detectSandbox() })
	return sandboxVal
}

func detectSandbox() *Sandbox {
	var s Sandbox
	var probe []string
	switch runtime.GOOS {
	case "linux":
		bwrap, err := exec.LookPath("bwrap")
		if err != nil {
			return nil
		}
		s.Bwrap = bwrap
		probe = []string{bwrap, "--unshare-all", "--die-with-parent", "--ro-bind", "/", "/", "true"}
	case "darwin":
		s.Seatbelt = sandboxExec
		probe = []string{sandboxExec, "-p", "(version 1)(allow default)", "/usr/bin/true"}
	default:
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, probe[0], probe[1:]...).Run(); err != nil {
		return nil
	}
	s.home, _ = os.UserHomeDir()
	if dir, err := os.UserCacheDir(); err == nil {
		s.GoCache = filepath.Join(dir, "ptm", "sandbox", "go-build")
	}
	return &s
}

// envValues indexes an environment in os.Environ() form.
func envValues(env []string) map[string]string {
	vals := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			vals[k] = v
		}
	}
	return vals
}

// readPaths are the toolchain directories a command may read.
func readPaths(env []string) []string {
	vals := envValues(env)
	ro := filepath.SplitList(vals["PATH"])
	ro = append(ro, filepath.SplitList(vals["GOPATH"])...)
	for _, k := range []string{"GOROOT", "GOMODCACHE", "RUSTUP_HOME", "GOENV"} {
		ro = append(ro, vals[k])
	}
	if c := vals["CARGO_HOME"]; c != "" {
		for _, p := range cargoParts {
			ro = append(ro, filepath.Join(c, p))
		}
	}
	return ro
}

// sandboxSystemDirs are bound read-only when they exist.
var sandboxSystemDirs = []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/opt", "/nix/store"}

// sandboxEtc are the /etc entries a build or test needs; the rest of /etc stays hidden.
var sandboxEtc = []string{
	"passwd", "group", "hosts", "host.conf", "nsswitch.conf", "resolv.conf", "gai.conf",
	"localtime", "timezone", "ssl", "ca-certificates", "ca-certificates.conf", "pki",
	"alternatives", "ld.so.cache", "ld.so.conf", "ld.so.conf.d", "gitconfig", "mime.types",
	"os-release", "debian_version", "protocols", "services", "terminfo", "inputrc", "perl",
}

// sandboxPrivateHome are home folders never bound, even when PATH or a toolchain variable
// points into them: credentials, ptm's own configuration and state, and those of the agent
// harnesses (harness.PrivatePaths, whose MCP settings hold ptm tokens) live there.
var sandboxPrivateHome = []string{".config", ".ssh", ".gnupg", ".aws", ".docker", ".kube", ".netrc", ".local/share", ".local/state"}

type sandboxMount struct {
	flag, path string
}

// wrap returns the argv that runs inner under the sandbox in dir, and the environment to run
// it with. home is the writable HOME; env is the (already cleaned) environment.
func (s *Sandbox) wrap(inner []string, dir, home string, env []string) ([]string, []string, error) {
	if len(inner) == 0 {
		return nil, nil, errors.New("no command to run")
	}
	// Binds and --chdir need absolute paths; a relative dir is the caller's working directory's.
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, err
	}
	if s.Seatbelt != "" {
		return s.wrapSeatbelt(inner, dir, home, env)
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, nil, err
	}
	system := append([]string(nil), sandboxSystemDirs...)
	for _, e := range sandboxEtc {
		system = append(system, filepath.Join("/etc", e))
	}
	priv := privatePathsOf(s.home)

	args := []string{"--unshare-all", "--die-with-parent", "--new-session",
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp"}
	seen := map[string]bool{}
	var mounts []sandboxMount
	add := func(p string, hidden func(string) bool) {
		if p == "" || !filepath.IsAbs(p) {
			return
		}
		p = filepath.Clean(p)
		if seen[p] || hidden(p) {
			return
		}
		if _, err := os.Stat(p); err != nil {
			return
		}
		seen[p] = true
		mounts = append(mounts, sandboxMount{"--ro-bind", p})
	}
	for _, p := range system {
		add(p, priv.holdsHome)
	}
	for _, p := range readPaths(env) {
		add(p, priv.hides)
	}
	for _, p := range gitDirs(realDir) {
		add(p, priv.hidesGitDir)
	}
	// Bind parents before children, so a writable directory inside a read-only one (or the
	// reverse) ends up with the right mode.
	sort.SliceStable(mounts, func(i, j int) bool { return depth(mounts[i].path) < depth(mounts[j].path) })

	cache := ""
	if s.GoCache != "" {
		if err := os.MkdirAll(s.GoCache, 0o700); err == nil {
			cache = s.GoCache
		}
	}
	var rw []string
	rw = append(rw, home, cache, realDir)
	for _, p := range rw {
		if p != "" {
			mounts = append(mounts, sandboxMount{"--bind", filepath.Clean(p)})
		}
	}
	protect, err := gitProtected(realDir)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range protect {
		mounts = append(mounts, sandboxMount{"--ro-bind", p})
	}
	for _, m := range mounts {
		args = append(args, m.flag, m.path, m.path)
	}
	if dir != realDir {
		// The worktree is mounted a second time at the symlinked path the caller used: the
		// git paths must be read-only there too, or they could be rewritten through it.
		args = append(args, "--bind", realDir, dir)
		for _, p := range protect {
			rel, _ := filepath.Rel(realDir, p)
			args = append(args, "--ro-bind", p, filepath.Join(dir, rel))
		}
		mounts = append(mounts, sandboxMount{"--bind", dir})
	}
	masks, err := maskArgs(maskedFiles(env, realDir), mounts, home)
	if err != nil {
		return nil, nil, err
	}
	args = append(args, masks...)
	args = append(args, "--chdir", realDir, "--")
	args = append(append([]string{s.Bwrap}, args...), inner...)

	out := make([]string, 0, len(env)+4)
	for _, kv := range env {
		switch k, _, _ := strings.Cut(kv, "="); k {
		case "TMPDIR", "GOCACHE", "GOPROXY", "XDG_CACHE_HOME", "PWD":
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "TMPDIR=/tmp", "GOPROXY=off", "PWD="+realDir)
	if cache != "" {
		out = append(out, "GOCACHE="+cache)
	}
	return args, out, nil
}

// privatePaths are what the sandbox never shows of the user's home, by the paths the user knows
// and by those they resolve to.
type privatePaths struct {
	homes []string // the home
	dirs  []string // its sandboxPrivateHome entries
}

func privatePathsOf(home string) privatePaths {
	var pp privatePaths
	if home == "" {
		return pp
	}
	pp.homes = withResolved(filepath.Clean(home))
	for _, h := range pp.homes {
		private := harness.PrivatePaths(h)
		for _, f := range sandboxPrivateHome {
			private = append(private, filepath.Join(h, f))
		}
		for _, p := range private {
			for _, d := range withResolved(p) {
				if !slices.Contains(pp.dirs, d) {
					pp.dirs = append(pp.dirs, d)
				}
			}
		}
	}
	return pp
}

// withResolved is p, and where it really is if a link leads there.
func withResolved(p string) []string {
	if real, err := filepath.EvalSymlinks(p); err == nil && real != p {
		return []string{p, real}
	}
	return []string{p}
}

// holdsHome reports a path that is the home itself or one of its ancestors.
func (pp privatePaths) holdsHome(p string) bool {
	return anyPath(withResolved(p), pp.homes, func(q, h string) bool { return within(q, h) })
}

// holds reports a path that would show the home or a private folder as part of it, as ~/.local
// shows ~/.local/share.
func (pp privatePaths) holds(p string) bool {
	return pp.holdsHome(p) || anyPath(withResolved(p), pp.dirs, func(q, d string) bool { return within(q, d) })
}

// hides reports a path the sandbox must not show: one that holds a private folder or is in one.
func (pp privatePaths) hides(p string) bool {
	return pp.holds(p) || anyPath(withResolved(p), pp.dirs, func(q, d string) bool { return within(d, q) })
}

// hidesGitDir is hides for a git directory of the worktree. Agent apps keep clones in their
// private folders, so one inside such a folder is shown, if it is a git directory at all.
func (pp privatePaths) hidesGitDir(p string) bool {
	if pp.holds(p) {
		return true
	}
	return pp.hides(p) && !isGitDir(p)
}

func anyPath(ps, qs []string, f func(p, q string) bool) bool {
	return slices.ContainsFunc(ps, func(p string) bool {
		return slices.ContainsFunc(qs, func(q string) bool { return f(p, q) })
	})
}

// isGitDir reports a git directory: a repository's, or a linked worktree's own.
func isGitDir(p string) bool {
	if _, err := os.Stat(filepath.Join(p, "HEAD")); err != nil {
		return false
	}
	for _, f := range []string{"objects", "commondir"} {
		if _, err := os.Stat(filepath.Join(p, f)); err == nil {
			return true
		}
	}
	return false
}

// gitProtected returns the paths inside the worktree at realDir that must stay read-only:
// its .git, whether a plain checkout's directory or a linked worktree's "gitdir:" file, and
// any git directory it points to inside the worktree. A sandboxed command that rewrote the
// .git file could point it at a git directory it made, whose config (core.fsmonitor,
// core.hooksPath, ...) the next git call on the host would run outside the sandbox. A
// read-only bind of the .git file also keeps it from being removed or renamed over (EBUSY).
// A .git that is a symbolic link is refused: the link itself cannot be bound read-only.
func gitProtected(realDir string) ([]string, error) {
	dotgit := filepath.Join(realDir, ".git")
	fi, err := os.Lstat(dotgit)
	if err != nil {
		return nil, nil // not a checkout's root: nothing to protect
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symbolic link: it cannot be kept read-only in the sandbox", dotgit)
	}
	out := []string{dotgit}
	for _, g := range gitDirs(realDir) {
		for _, p := range withResolved(g) {
			if p != dotgit && within(realDir, p) {
				out = append(out, p)
			}
		}
	}
	return out, nil
}

func depth(p string) int { return strings.Count(filepath.Clean(p), string(filepath.Separator)) }

// gitDirs returns the git directories a checkout at dir uses: its .git directory, or for a
// linked worktree its private gitdir and the repository's common directory.
func gitDirs(dir string) []string {
	dotgit := filepath.Join(dir, ".git")
	fi, err := os.Stat(dotgit)
	if err != nil {
		return nil
	}
	if fi.IsDir() {
		return []string{dotgit}
	}
	b, err := os.ReadFile(dotgit)
	if err != nil {
		return nil
	}
	gd, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	if !ok {
		return nil
	}
	gd = strings.TrimSpace(gd)
	if !filepath.IsAbs(gd) {
		gd = filepath.Join(dir, gd)
	}
	out := []string{filepath.Clean(gd)}
	if c, err := os.ReadFile(filepath.Join(gd, "commondir")); err == nil {
		common := strings.TrimSpace(string(c))
		if !filepath.IsAbs(common) {
			common = filepath.Join(gd, common)
		}
		out = append([]string{filepath.Clean(common)}, out...)
	}
	return out
}
