package remote

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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

// NormalizePublicURL validates and normalizes a configured public base URL. An empty input
// returns "", nil. Non-empty inputs must be an http:// or https:// URL with a safe host[:port]
// and no credentials, path (beyond optional trailing slashes), query, or fragment.
func NormalizePublicURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("scheme must be http or https")
	}
	if u.User != nil {
		return "", errors.New("must not include credentials")
	}
	if u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.TrimRight(u.Path, "/") != "" {
		return "", errors.New("must be a base http(s)://host[:port] URL without a path, query, or fragment")
	}
	if !safeHost.MatchString(u.Host) {
		return "", errors.New("invalid host")
	}
	return scheme + "://" + u.Host, nil
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (a *App) trustProxy(r *http.Request) bool {
	return a.cfg.TrustProxy || isLoopbackRemote(r.RemoteAddr)
}

// publicURL is the server's address as the client reached it, or "" if it is not safe to
// put in a script. A configured PublicURL wins; otherwise X-Forwarded-* headers are honored
// only when the peer is loopback or TrustProxy is enabled.
func (a *App) publicURL(r *http.Request) string {
	if a.cfg.PublicURL != "" {
		return a.cfg.PublicURL
	}
	trusted := a.trustProxy(r)
	proto := ""
	if trusted {
		proto = strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")))
	}
	switch {
	case proto == "http" || proto == "https":
	case r.TLS != nil:
		proto = "https"
	case trusted && r.Header.Get("X-Forwarded-For") != "": // a TLS-terminating proxy such as Tailscale Serve
		proto = "https"
	default:
		proto = "http"
	}
	host := r.Host
	if trusted {
		if h := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); h != "" {
			host = h
		}
	}
	if !safeHost.MatchString(host) {
		return ""
	}
	return proto + "://" + host
}

// clientAddr is the network address of the computer that made the request.
func (a *App) clientAddr(r *http.Request) string {
	if a.trustProxy(r) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
				return ip.String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return ""
}

// installCommand is what a user runs to install ptm-link from this server, or "".
func (a *App) installCommand(r *http.Request) string {
	u := a.publicURL(r)
	if u == "" || !a.linkReady() {
		return ""
	}
	return "curl -fsSL " + u + "/link/install.sh | sh"
}

func (a *App) serveInstallScript(w http.ResponseWriter, r *http.Request) {
	u := a.publicURL(r)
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
