package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/store"
)

// An internal error can name files, tables or queries: the server logs it, and the client only
// learns that it happened.
func TestInternalErrorsStayOnTheServer(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "err.db"))
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(store.NewLocal(conn), nil)
	srv.noAuth = true
	_ = conn.Close() // every query fails from now on
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Host = "localhost"
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "internal error") || strings.Contains(rec.Body.String(), "sql") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestResponsesAreNotCached(t *testing.T) {
	ts, _ := newTestAPI(t)
	for _, path := range []string{"/api/v1/projects", "/api/v1/projects/NOPE", "/api/v1/nope"} {
		resp, err := ts.Client().Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("GET %s (%d): Cache-Control %q", path, resp.StatusCode, got)
		}
	}
}

// Any client can claim to be behind an HTTPS proxy. Only a proxy on this computer, or one the
// user said to trust, is believed.
func TestLoginCookieBelievesOnlyTrustedProxies(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "cookie.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	acc := store.NewAccounts(conn)
	admin, err := acc.UserByID(t.Context(), store.LocalUserID)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := acc.CreateToken(t.Context(), admin, "local", store.CreateTokenInput{Name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		peer          string
		trust, secure bool
	}{
		{"127.0.0.1:5000", false, true},
		{"192.0.2.7:5000", false, false},
		{"192.0.2.7:5000", true, true},
	} {
		srv := NewServer(store.NewLocal(conn), nil)
		srv.TrustProxy(c.trust)
		req := httptest.NewRequest("POST", "/api/v1/login", strings.NewReader(`{"token":"`+tok.Token+`"}`))
		req.Host, req.RemoteAddr = "localhost", c.peer
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		cookies := rec.Result().Cookies()
		if rec.Code != 200 || len(cookies) != 1 || cookies[0].Secure != c.secure {
			t.Errorf("peer %s, trust %v: %d %v, want secure=%v", c.peer, c.trust, rec.Code, cookies, c.secure)
		}
	}
}

// The page, its files, API replies and refusals all carry the security headers.
func TestRepliesCarrySecurityHeaders(t *testing.T) {
	ts, _ := newTestAPI(t)
	for path, host := range map[string]string{"/": "", "/js/app.js": "", "/api/v1/projects": "", "/api/v1/nope": "", "/api/v1/tasks": "evil.example"} {
		req, err := http.NewRequest("GET", ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			req.Host = host
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.Header.Get("Content-Security-Policy") == "" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %v", path, resp.Header)
		}
	}
}
