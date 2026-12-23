package httpcore

import (
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"ptm/internal/model"
)

// Guard keeps web pages of other sites from using the server through a visitor's browser.
// Requests without an Origin header (CLIs, agents, server-side connectors) are not a page's.
type Guard struct {
	// AllowedOrigins lists the other sites whose pages may call the server.
	AllowedOrigins []string
	// SameOrigin also lets the server's own pages call it, for a server that has some.
	SameOrigin bool
	// LoopbackOnly refuses a Host that does not mean this computer. Without it a page can point
	// its own name at 127.0.0.1 (DNS rebinding) and pass for one of the server's pages.
	LoopbackOnly bool
}

// Check returns the reason to refuse r, or nil.
func (g Guard) Check(r *http.Request) error {
	if g.LoopbackOnly && !IsLoopbackHost(hostOnly(r.Host)) {
		return model.NewAppError(model.ErrCodeForbidden, "request Host is not a loopback address",
			"Open the UI via http://127.0.0.1:<port> or http://localhost:<port>.")
	}
	if o := strings.TrimSpace(r.Header.Get("Origin")); o != "" {
		if !slices.Contains(g.AllowedOrigins, o) && !(g.SameOrigin && sameOrigin(o, r.Host)) {
			return model.NewAppError(model.ErrCodeForbidden, fmt.Sprintf("origin %q is not allowed", o), "")
		}
		return nil
	}
	// A browser that sends no Origin still says where a request that changes something is from.
	if site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); mutates(r) && site != "" && site != "same-origin" && site != "none" {
		return model.NewAppError(model.ErrCodeForbidden, "cross-origin request refused", "")
	}
	return nil
}

func mutates(r *http.Request) bool {
	return r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
}

// CheckJSONBody refuses a request that changes something with a body not declared as JSON: a
// form on another site can send the other types without asking the server first.
func CheckJSONBody(r *http.Request) *model.AppError {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if !mutates(r) || ct == "" && r.ContentLength <= 0 && len(r.TransferEncoding) == 0 {
		return nil
	}
	if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
		return model.NewAppError(model.ErrCodeValidation, "Content-Type must be application/json", "")
	}
	return nil
}

// sameOrigin reports whether origin is the server's own at reqHost. The names of this computer
// (localhost, 127.0.0.1, ::1) are one origin if the port is the same.
func sameOrigin(origin, reqHost string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, reqHost) {
		return true
	}
	oHost, oPort := splitHostPort(u.Host, u.Scheme)
	rHost, rPort := splitHostPort(reqHost, u.Scheme)
	return oPort == rPort && IsLoopbackHost(oHost) && IsLoopbackHost(rHost)
}

func splitHostPort(hostport, scheme string) (host, port string) {
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		return h, p
	}
	if strings.EqualFold(scheme, "https") {
		return hostport, "443"
	}
	return hostport, "80"
}
