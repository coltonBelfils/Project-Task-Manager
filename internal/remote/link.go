package remote

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"ptm/internal/model"
)

// The ptm-link installer. GET /link/install.sh returns a script that downloads ptm-link for the
// computer it runs on and sets it up; GET /link/ptm-link-<os>-<arch> returns the program. Both
// are public: they hold no data, and setup asks for the user's token. The programs live in
// Config.LinkDir (make publish-link); without them there is no installer and no notice.

var linkBinary = regexp.MustCompile(`^ptm-link-(linux|darwin)-(arm64|amd64)$`)

// safeHost matches the host[:port] a script may name.
var safeHost = regexp.MustCompile(`^[A-Za-z0-9.\-]+(:[0-9]+)?$|^\[[0-9A-Fa-f:.]+\](:[0-9]+)?$`)

const installScript = `#!/bin/sh
# Installs ptm-link, which brings ptm team messages to the AI agents on this computer.
# Run it again to update. Remove it with: ~/.local/bin/ptm-link uninstall
set -eu
main() {
  server='%s'
  case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) echo "ptm-link runs on Linux and macOS only." >&2; exit 1 ;;
  esac
  case "$(uname -m)" in
    arm64 | aarch64) arch=arm64 ;;
    x86_64 | amd64) arch=amd64 ;;
    *) echo "There is no ptm-link for $(uname -m)." >&2; exit 1 ;;
  esac
  dir="$HOME/.local/bin"
  mkdir -p "$dir"
  tmp="$dir/.ptm-link.$$"
  trap 'rm -f "$tmp"' EXIT
  echo "Downloading ptm-link for $os/$arch from $server"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$server/link/ptm-link-$os-$arch" -o "$tmp"
  else
    wget -qO "$tmp" "$server/link/ptm-link-$os-$arch"
  fi
  chmod 755 "$tmp"
  mv -f "$tmp" "$dir/ptm-link"
  "$dir/ptm-link" setup --server "$server" </dev/null
}
main
`

// linkReady reports whether the installer has programs to hand out.
func (a *App) linkReady() bool {
	if a.cfg.LinkDir == "" {
		return false
	}
	entries, err := os.ReadDir(a.cfg.LinkDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if linkBinary.MatchString(e.Name()) {
			return true
		}
	}
	return false
}

// publicURL is the server's address as the client reached it, or "" if it is not safe to
// put in a script.
func publicURL(r *http.Request) string {
	proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")))
	switch {
	case proto == "http" || proto == "https":
	case r.TLS != nil, r.Header.Get("X-Forwarded-For") != "": // a TLS-terminating proxy such as Tailscale Serve
		proto = "https"
	default:
		proto = "http"
	}
	host := r.Host
	if h := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); h != "" {
		host = h
	}
	if !safeHost.MatchString(host) {
		return ""
	}
	return proto + "://" + host
}

// clientAddr is the network address of the computer that made the request.
func clientAddr(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
			return ip.String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return ""
}

// installCommand is what a user runs to install ptm-link from this server, or "".
func (a *App) installCommand(r *http.Request) string {
	u := publicURL(r)
	if u == "" || !a.linkReady() {
		return ""
	}
	return "curl -fsSL " + u + "/link/install.sh | sh"
}

func (a *App) serveInstallScript(w http.ResponseWriter, r *http.Request) {
	u := publicURL(r)
	if u == "" || !a.linkReady() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, installScript, u)
}

func (a *App) serveLinkBinary(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if a.cfg.LinkDir == "" || !linkBinary.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(a.cfg.LinkDir, name))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, st.ModTime(), f)
}

// linkBuild is the published ptm-link program called file, with its hash. The hash is cached
// until the file changes (make publish-link replaces it with a rename).
func (a *App) linkBuild(file string) (model.LinkBuild, bool) {
	if file == "" || a.cfg.LinkDir == "" || !linkBinary.MatchString(file) {
		return model.LinkBuild{}, false
	}
	path := filepath.Join(a.cfg.LinkDir, file)
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return model.LinkBuild{}, false
	}
	a.buildsMu.Lock()
	defer a.buildsMu.Unlock()
	if c, ok := a.builds[file]; ok && c.size == st.Size() && c.mod.Equal(st.ModTime()) {
		return model.LinkBuild{File: file, SHA256: c.sha}, true
	}
	f, err := os.Open(path)
	if err != nil {
		return model.LinkBuild{}, false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return model.LinkBuild{}, false
	}
	if a.builds == nil {
		a.builds = map[string]cachedBuild{}
	}
	c := cachedBuild{size: st.Size(), mod: st.ModTime(), sha: hex.EncodeToString(h.Sum(nil))}
	a.builds[file] = c
	return model.LinkBuild{File: file, SHA256: c.sha}, true
}

type cachedBuild struct {
	size int64
	mod  time.Time
	sha  string
}
