package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Sandbox confines a command a model chose: with bubblewrap (bwrap) on Linux, and with
// sandbox-exec on macOS (see seatbelt.go). On Linux it has no network, no view of
// the user's home or of ptm's configuration, and nothing writable but the command's
// working directory, a fresh HOME, /tmp and a Go build cache kept apart from the user's.
// The filesystem it sees is built from an allowlist:
//
//   - read-only: /usr, /bin, /sbin, /lib*, /opt, a short list of /etc entries (users,
//     certificates, linker cache, alternatives), every directory on PATH outside the
//     home's private folders, the Go and Rust toolchains and module caches (GOPATH,
//     GOROOT, CARGO_HOME, RUSTUP_HOME) and the repository's git directories;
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

// readPaths are the toolchain and git directories a command in dir may read.
func (s *Sandbox) readPaths(env []string, dir string) []string {
	vals := envValues(env)
	ro := filepath.SplitList(vals["PATH"])
	ro = append(ro, filepath.SplitList(vals["GOPATH"])...)
	for _, k := range []string{"GOROOT", "GOMODCACHE", "CARGO_HOME", "RUSTUP_HOME", "GOENV"} {
		ro = append(ro, vals[k])
	}
	return append(ro, gitDirs(dir)...)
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
// points into them: credentials and ptm's own configuration live there.
var sandboxPrivateHome = []string{".config", ".ssh", ".gnupg", ".aws", ".docker", ".kube", ".netrc", ".local/share", ".claude", ".gemini"}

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
	var ro []string
	for _, d := range sandboxSystemDirs {
		ro = append(ro, d)
	}
	for _, e := range sandboxEtc {
		ro = append(ro, filepath.Join("/etc", e))
	}
	ro = append(ro, s.readPaths(env, realDir)...)

	args := []string{"--unshare-all", "--die-with-parent", "--new-session",
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp"}
	seen := map[string]bool{}
	var mounts []sandboxMount
	add := func(flag, p string) {
		if p == "" || !filepath.IsAbs(p) {
			return
		}
		p = filepath.Clean(p)
		if seen[p] || s.private(p) {
			return
		}
		if _, err := os.Stat(p); err != nil {
			return
		}
		seen[p] = true
		mounts = append(mounts, sandboxMount{flag, p})
	}
	for _, p := range ro {
		add("--ro-bind", p)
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
	// The git directories must stay read-only even when they lie inside the worktree (a
	// plain checkout's .git): hooks or config written there would run outside the sandbox.
	for _, g := range gitDirs(realDir) {
		if within(realDir, g) {
			mounts = append(mounts, sandboxMount{"--ro-bind", g})
		}
	}
	for _, m := range mounts {
		args = append(args, m.flag, m.path, m.path)
	}
	if dir != realDir {
		args = append(args, "--bind", realDir, filepath.Clean(dir))
	}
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

// private reports a path inside one of the home's private folders, or the home itself.
func (s *Sandbox) private(p string) bool {
	if s.home == "" {
		return false
	}
	if p == s.home || within(p, s.home) {
		return true // the home itself, or one of its ancestors
	}
	for _, f := range sandboxPrivateHome {
		if within(filepath.Join(s.home, f), p) {
			return true
		}
	}
	return false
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
