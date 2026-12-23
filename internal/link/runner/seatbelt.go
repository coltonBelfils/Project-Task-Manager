package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The macOS half of Sandbox: a Seatbelt profile for sandbox-exec, which denies everything
// it does not allow. It mirrors the bubblewrap sandbox as far as Seatbelt can:
//
//   - nothing of /Users, /Volumes, the temporary folders or the system keychains can be
//     read, except the worktree, the temporary HOME, the sandbox's Go build cache, the
//     repository's git directories, directories on PATH and the Go and Rust toolchains.
//     Config files among these that hold credentials cannot be read either; the command
//     gets clean copies (sandbox_secrets.go);
//   - only the worktree, the temporary HOME (TMPDIR is inside it) and the Go build cache
//     can be written, and never the git directories;
//   - the network reaches only this computer, so tests can serve on localhost. Seatbelt
//     cannot name 127.0.0.1: its "localhost" is every address of this computer, and unlike
//     bubblewrap there is no private loopback, so services listening on it are reachable.
//   - no Mach services except the user database, so a command cannot ask another process
//     (launchd, LaunchServices, Apple events, the keychain) to act outside the sandbox.

// sandboxExec is fixed: a sandbox-exec found on PATH could be anything.
const sandboxExec = "/usr/bin/sandbox-exec"

const seatbeltBase = `(version 1)
(deny default)
(deny appleevent-send)
(allow process-exec)
(allow process-fork)
(allow signal (target same-sandbox))
(allow process-info* (target same-sandbox))
(allow sysctl-read)
(allow pseudo-tty)
(allow ipc-posix-sem)
(allow mach-lookup (global-name "com.apple.system.opendirectoryd.libinfo"))
(allow file-read*)
(allow file-write-data file-ioctl (literal "/dev/null") (literal "/dev/zero") (literal "/dev/dtracehelper") (literal "/dev/tty"))
(allow network-bind (local ip "localhost:*"))
(allow network-inbound (local ip "localhost:*"))
(allow network-outbound (remote ip "localhost:*"))
(allow system-socket (socket-domain AF_UNIX))
`

// seatbeltHidden hold other users' and other processes' files; the home is added to them.
var seatbeltHidden = []string{"/Users", "/Volumes", "/private/tmp", "/private/var/folders", "/Library/Keychains"}

func (s *Sandbox) wrapSeatbelt(inner []string, dir, home string, env []string) ([]string, []string, error) {
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, nil, err
	}
	// Seatbelt matches resolved paths, and /tmp and /var are links on macOS.
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return nil, nil, err
	}
	tmp := filepath.Join(realHome, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return nil, nil, err
	}
	cache := ""
	if s.GoCache != "" {
		if err := os.MkdirAll(s.GoCache, 0o700); err == nil {
			if cache, err = filepath.EvalSymlinks(s.GoCache); err != nil {
				return nil, nil, err
			}
		}
	}

	priv := privatePathsOf(s.home)
	ro := readPaths(env)
	for _, p := range filepath.SplitList(envValues(env)["PATH"]) {
		// A toolchain installed under the home (bin next to VERSION, as Go is) needs
		// more than its bin directory.
		if filepath.Base(p) == "bin" {
			if _, err := os.Stat(filepath.Join(p, "..", "VERSION")); err == nil {
				ro = append(ro, filepath.Dir(filepath.Clean(p)))
			}
		}
	}
	var allowed []string
	seen := map[string]bool{}
	add := func(list []string, p string, hidden func(string) bool) []string {
		if p == "" || !filepath.IsAbs(p) || hidden(filepath.Clean(p)) {
			return list
		}
		p = filepath.Clean(p)
		if _, err := os.Stat(p); err != nil {
			return list
		}
		for _, q := range withResolved(p) {
			if !seen[q] {
				seen[q] = true
				list = append(list, q)
			}
		}
		return list
	}
	for _, p := range ro {
		allowed = add(allowed, p, priv.hides)
	}
	// Refused as on Linux: a .git that is a link could be replaced by another.
	if _, err := gitProtected(realDir); err != nil {
		return nil, nil, err
	}
	var gits []string // where the worktree's git directories really are, and as git names them
	for _, g := range gitDirs(realDir) {
		gits = add(gits, g, priv.hidesGitDir)
	}

	rw := []string{realDir, realHome}
	if cache != "" {
		rw = append(rw, cache)
	}

	var b strings.Builder
	b.WriteString(seatbeltBase)
	rule := func(head, filter string, paths []string) {
		for _, p := range paths {
			b.WriteString(head + " (" + filter + " " + seatbeltString(p) + "))\n")
		}
	}
	hidden := append([]string(nil), seatbeltHidden...)
	hidden = append(hidden, priv.homes...)
	rule("(deny file-read*", "subpath", hidden)
	rule("(allow file-read*", "subpath", allowed)
	// Nothing allowed holds a private folder; this keeps it so for a link made since.
	rule("(deny file-read*", "subpath", priv.dirs)
	// After it, since a clone may live in one (~/.t3).
	rule("(allow file-read*", "subpath", gits)
	rule("(allow file-read* file-write*", "subpath", rw)
	// Path lookups stat every parent directory; that shows nothing of what they hold.
	var parents []string
	for _, p := range slices.Concat(allowed, gits, rw) {
		for d := filepath.Dir(p); !seen[d] && d != filepath.Dir(d); d = filepath.Dir(d) {
			seen[d] = true
			parents = append(parents, d)
		}
	}
	rule("(allow file-read-metadata", "literal", parents)
	// Hooks or config written in a git directory would run outside the sandbox.
	var denied []string
	for _, g := range gitDirs(realDir) {
		denied = append(denied, withResolved(g)...)
	}
	if dotgit := filepath.Join(realDir, ".git"); !slices.Contains(denied, dotgit) {
		denied = append(denied, dotgit)
	}
	rule("(deny file-write*", "subpath", denied)
	var masked []string
	files := maskedFiles(env, realDir)
	for _, m := range files {
		masked = append(masked, m.path)
	}
	rule("(deny file-read-data", "literal", masked)
	if env, err = shadowEnv(env, realDir, realHome, files); err != nil {
		return nil, nil, err
	}
	for _, p := range rw {
		q := seatbeltString(p)
		b.WriteString("(allow network-bind (local unix-socket (subpath " + q + ")))\n")
		b.WriteString("(allow network-outbound (remote unix-socket (subpath " + q + ")))\n")
	}

	out := make([]string, 0, len(env)+4)
	for _, kv := range env {
		switch k, _, _ := strings.Cut(kv, "="); k {
		case "TMPDIR", "GOCACHE", "GOPROXY", "XDG_CACHE_HOME", "PWD":
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "TMPDIR="+tmp, "GOPROXY=off", "PWD="+realDir)
	if cache != "" {
		out = append(out, "GOCACHE="+s.GoCache)
	}
	return append([]string{s.Seatbelt, "-p", b.String()}, inner...), out, nil
}

// seatbeltString quotes a path as a profile string literal.
func seatbeltString(p string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(p) + `"`
}
