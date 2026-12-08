package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func TestAPIRequiresToken(t *testing.T) {
	ctx := context.Background()
	conn, err := db.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	st := store.NewLocal(conn)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "SEC", Name: "Secret"}); err != nil {
		t.Fatal(err)
	}
	acc := store.NewAccounts(conn)
	admin, err := acc.UserByID(ctx, store.LocalUserID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.CreateUser(ctx, admin, store.CreateUserInput{Handle: "alice"}); err != nil {
		t.Fatal(err)
	}
	token := func(handle string) model.NewAPIToken {
		tok, err := acc.CreateToken(ctx, admin, handle, store.CreateTokenInput{Name: "web"})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	local, alice := token("local"), token("alice")

	srv := NewServer(st, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Every API route rejects callers without a token.
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`HandleFunc\("([A-Z]+) (/api/[^"]+)"`).FindAllStringSubmatch(string(src), -1) {
		if m[2] == "/api/v1/login" || m[2] == "/api/v1/logout" {
			continue
		}
		path := regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(m[2], "SEC")
		if got := send(t, ts, m[1], path, "", nil); got != http.StatusUnauthorized {
			t.Errorf("%s %s without a token = %d, want 401", m[1], path, got)
		}
	}

	bearer := func(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }
	get := func(hdr map[string]string) int { return send(t, ts, "GET", "/api/v1/projects/SEC", "", hdr) }
	if got := get(bearer(local.Token)); got != http.StatusOK {
		t.Errorf("owner = %d, want 200", got)
	}
	if got := get(bearer(alice.Token)); got != http.StatusNotFound {
		t.Errorf("another user = %d, want 404", got)
	}
	if got := get(bearer("ptm_wrong")); got != http.StatusUnauthorized {
		t.Errorf("wrong token = %d, want 401", got)
	}

	// Signing in sets a cookie that scripts cannot read; HTTPS proxies get a Secure one.
	if got := send(t, ts, "POST", "/api/v1/login", `{"token":"ptm_wrong"}`, map[string]string{"Content-Type": "application/json"}); got != http.StatusUnauthorized {
		t.Errorf("login with a wrong token = %d, want 401", got)
	}
	req, _ := http.NewRequest("POST", ts.URL+"/api/v1/login", strings.NewReader(`{"token":"`+local.Token+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(resp.Cookies()) != 1 {
		t.Fatalf("login = %d with cookies %v", resp.StatusCode, resp.Cookies())
	}
	c := resp.Cookies()[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode {
		t.Errorf("cookie flags: %+v", c)
	}
	cookie := map[string]string{"Cookie": c.Name + "=" + c.Value}
	if got := get(cookie); got != http.StatusOK {
		t.Errorf("cookie = %d, want 200", got)
	}

	if _, err := acc.RevokeToken(ctx, admin, "local", local.Prefix); err != nil {
		t.Fatal(err)
	}
	if got := get(cookie); got != http.StatusUnauthorized {
		t.Errorf("cookie after revoke = %d, want 401", got)
	}
}

func TestEventsStayWithTheirUser(t *testing.T) {
	b := NewBroadcaster()
	one, two := b.Subscribe(1), b.Subscribe(2)
	b.Publish(ChangeEvent{Key: "SEC-1", UserID: 1})
	select {
	case <-one:
	case <-time.After(time.Second):
		t.Fatal("owner got no event")
	}
	select {
	case ev := <-two:
		t.Fatalf("another user got %s", ev)
	default:
	}
}
