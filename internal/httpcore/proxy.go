package httpcore

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// IsLoopbackHost reports whether the host a browser names (without a port) is this computer:
// browsers never look up the names under .localhost.
func IsLoopbackHost(h string) bool {
	return ReachesLoopback(h) || strings.HasSuffix(strings.TrimSuffix(strings.ToLower(h), "."), ".localhost")
}

// ReachesLoopback reports whether connecting to or listening on a host (without a port) stays on
// this computer. Names under .localhost do not count: a resolver may ask the network for them.
func ReachesLoopback(h string) bool {
	if strings.EqualFold(strings.TrimSuffix(h, "."), "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(h, "[]"))
	return ip != nil && ip.IsLoopback()
}

// IsLoopbackAddr reports whether a listen address (host:port) binds only to loopback.
// An empty host (":8080") binds every interface and is not loopback.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && ReachesLoopback(host)
}

// hostOnly is hostport without its port, if it has one.
func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

// safeHost matches a host[:port] that may be put in a URL or a script.
var safeHost = regexp.MustCompile(`^[A-Za-z0-9.\-]+(:[0-9]+)?$|^\[[0-9A-Fa-f:.]+\](:[0-9]+)?$`)

// Proxy says how clients reach the server. The X-Forwarded-* headers say who a proxy is
// speaking for, but any client can send them, so they count only from a proxy on this computer
// (such as Tailscale Serve) or, with Trust, from any peer.
type Proxy struct {
	// PublicURL is the configured public base URL; it wins over everything a request says.
	PublicURL string
	Trust     bool
}

func (p Proxy) trusts(r *http.Request) bool {
	return p.Trust || IsLoopbackHost(hostOnly(r.RemoteAddr))
}

// IsHTTPS reports whether the client reached the server over HTTPS, perhaps through a proxy
// that ended TLS.
func (p Proxy) IsHTTPS(r *http.Request) bool {
	if p.trusts(r) {
		switch strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))) {
		case "https":
			return true
		case "http":
			return false
		}
	}
	// A proxy that names its client but not the protocol is a TLS-terminating one, such as
	// Tailscale Serve.
	return r.TLS != nil || p.trusts(r) && r.Header.Get("X-Forwarded-For") != ""
}

// BaseURL is the server's address as the client reached it, or "" if it is not safe to put in
// a script.
func (p Proxy) BaseURL(r *http.Request) string {
	if p.PublicURL != "" {
		return p.PublicURL
	}
	host := r.Host
	if p.trusts(r) {
		if h := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); h != "" {
			host = h
		}
	}
	if !safeHost.MatchString(host) {
		return ""
	}
	if p.IsHTTPS(r) {
		return "https://" + host
	}
	return "http://" + host
}

// ClientAddr is the network address of the computer that made the request, or "".
func (p Proxy) ClientAddr(r *http.Request) string {
	if p.trusts(r) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			// The last entry is the one the proxy added itself.
			if ip := net.ParseIP(strings.TrimSpace(xff[strings.LastIndexByte(xff, ',')+1:])); ip != nil {
				return ip.String()
			}
		}
	}
	if ip := net.ParseIP(strings.Trim(hostOnly(r.RemoteAddr), "[]")); ip != nil {
		return ip.String()
	}
	return ""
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
