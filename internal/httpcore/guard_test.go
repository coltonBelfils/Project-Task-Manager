package httpcore

import (
	"net/http/httptest"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestGuard(t *testing.T) {
	hosted := Guard{AllowedOrigins: []string{"https://ok.example"}}
	web := Guard{SameOrigin: true, LoopbackOnly: true}
	open := Guard{SameOrigin: true} // bound to a network address on purpose
	for _, c := range []struct {
		name              string
		g                 Guard
		method, host      string
		origin, fetchSite string
		ok                bool
	}{
		{"client without an Origin", hosted, "POST", "ptm.example", "", "", true},
		{"allowed site", hosted, "POST", "ptm.example", "https://ok.example", "cross-site", true},
		{"other site", hosted, "POST", "ptm.example", "https://evil.example", "", false},
		{"other site, reading", hosted, "GET", "ptm.example", "https://evil.example", "", false},
		{"a server without pages has no same origin", hosted, "POST", "ptm.example", "https://ptm.example", "", false},
		{"cross-site without an Origin", hosted, "POST", "ptm.example", "", "cross-site", false},
		{"own page", web, "POST", "127.0.0.1:8787", "http://127.0.0.1:8787", "same-origin", true},
		{"own page by another loopback name", web, "POST", "localhost:8787", "http://127.0.0.1:8787", "", true},
		{"another port of this computer", web, "POST", "localhost:8787", "http://localhost:3000", "", false},
		{"rebound name", web, "POST", "evil.example:8787", "http://evil.example:8787", "same-origin", false},
		{"rebound name, reading", web, "GET", "evil.example:8787", "", "", false},
		{"link from another site", web, "GET", "localhost:8787", "", "cross-site", true},
		{"form on a sibling site", web, "POST", "localhost:8787", "", "same-site", false},
		{"opaque origin", web, "POST", "localhost:8787", "null", "", false},
		{"network name", open, "POST", "pi.lan:8787", "http://pi.lan:8787", "", true},
	} {
		r := httptest.NewRequest(c.method, "/api/v1/x", nil)
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.fetchSite != "" {
			r.Header.Set("Sec-Fetch-Site", c.fetchSite)
		}
		if err := c.g.Check(r); (err == nil) != c.ok || err != nil && model.HTTPStatusFor(err) != 403 {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestCheckJSONBody(t *testing.T) {
	for _, c := range []struct {
		method, contentType, body string
		ok                        bool
	}{
		{"POST", "application/json", "{}", true},
		{"POST", "application/json; charset=utf-8", "{}", true},
		{"POST", "", "", true},
		{"POST", "", "{}", false},
		{"POST", "text/plain", "{}", false},
		{"DELETE", "text/plain", "", false},
		{"GET", "text/plain", "", true},
	} {
		r := httptest.NewRequest(c.method, "/", strings.NewReader(c.body))
		if c.contentType != "" {
			r.Header.Set("Content-Type", c.contentType)
		}
		if err := CheckJSONBody(r); (err == nil) != c.ok {
			t.Errorf("%s %q %q: %v", c.method, c.contentType, c.body, err)
		}
	}
}
