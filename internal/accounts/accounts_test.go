package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func code(err error) string {
	var app *model.AppError
	if errors.As(err, &app) {
		return app.Code
	}
	return ""
}

func TestLocal(t *testing.T) {
	ctx := t.Context()
	conn, err := db.Open(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	admin := NewLocal(conn, store.LocalUserID)
	if me, err := admin.Me(ctx); err != nil || me.ID != store.LocalUserID || !me.IsAdmin {
		t.Fatalf("Me = %+v, %v", me, err)
	}

	alice, err := admin.CreateUser(ctx, CreateUserRequest{Handle: "alice", DisplayName: "Alice"})
	if err != nil || alice.Handle != "alice" || alice.DisplayName != "Alice" || alice.IsAdmin {
		t.Fatalf("CreateUser = %+v, %v", alice, err)
	}
	if root, err := admin.CreateUser(ctx, CreateUserRequest{Handle: "root2", Admin: true}); err != nil || !root.IsAdmin {
		t.Fatalf("CreateUser admin = %+v, %v", root, err)
	}
	name := "Alice B"
	if u, err := admin.UpdateUser(ctx, "alice", UpdateUserRequest{DisplayName: &name}); err != nil || u.DisplayName != name {
		t.Fatalf("UpdateUser = %+v, %v", u, err)
	}
	if u, err := admin.GetUser(ctx, "alice"); err != nil || u.DisplayName != name {
		t.Fatalf("GetUser = %+v, %v", u, err)
	}
	if us, err := admin.ListUsers(ctx); err != nil || len(us) != 3 {
		t.Fatalf("ListUsers = %+v, %v", us, err)
	}

	tok, err := admin.CreateToken(ctx, "alice", CreateTokenRequest{Name: "laptop", TTL: "30d"})
	if err != nil || tok.Token == "" || tok.Name != "laptop" || tok.ExpiresAt == "" {
		t.Fatalf("CreateToken = %+v, %v", tok, err)
	}
	if _, err := admin.CreateToken(ctx, "alice", CreateTokenRequest{TTL: "soon"}); code(err) != model.ErrCodeValidation {
		t.Errorf("a bad ttl: %v", err)
	}
	if ts, err := admin.ListTokens(ctx, "alice"); err != nil || len(ts) != 1 || ts[0].ID != tok.ID {
		t.Fatalf("ListTokens = %+v, %v", ts, err)
	}
	if r, err := admin.RevokeToken(ctx, "alice", tok.Prefix); err != nil || r.ID != tok.ID || r.RevokedAt == "" {
		t.Fatalf("RevokeToken = %+v, %v", r, err)
	}

	// Alice acts for herself only, as the store's policy says.
	her := NewLocal(conn, alice.ID)
	if u, err := her.GetUser(ctx, "me"); err != nil || u.ID != alice.ID {
		t.Errorf("GetUser me = %+v, %v", u, err)
	}
	yes := true
	for what, err := range map[string]error{
		"CreateUser": second(her.CreateUser(ctx, CreateUserRequest{Handle: "carol"})),
		"ListUsers":  second(her.ListUsers(ctx)),
		"UpdateUser": second(her.UpdateUser(ctx, "me", UpdateUserRequest{Admin: &yes})),
	} {
		if code(err) != model.ErrCodeAccessDenied {
			t.Errorf("%s by a user who is no admin: %v", what, err)
		}
	}
	if _, err := her.ListTokens(ctx, "root2"); code(err) != model.ErrCodeNotFound {
		t.Errorf("another user's tokens: %v", err)
	}

	// The acting user is read again for every call: a disabled or missing one can do nothing.
	nobody := NewLocal(conn, 999)
	for what, err := range map[string]error{
		"Me":          second(nobody.Me(ctx)),
		"ListUsers":   second(nobody.ListUsers(ctx)),
		"GetUser":     second(nobody.GetUser(ctx, "me")),
		"CreateUser":  second(nobody.CreateUser(ctx, CreateUserRequest{Handle: "dave"})),
		"UpdateUser":  second(nobody.UpdateUser(ctx, "me", UpdateUserRequest{})),
		"ListTokens":  second(nobody.ListTokens(ctx, "me")),
		"CreateToken": second(nobody.CreateToken(ctx, "me", CreateTokenRequest{})),
		"RevokeToken": second(nobody.RevokeToken(ctx, "me", "x")),
	} {
		if err == nil {
			t.Errorf("%s works for a user who does not exist", what)
		}
	}
}

func second[T any](_ T, err error) error { return err }

// request is what the server saw.
type request struct{ method, path, auth, contentType, body string }

func newServer(t *testing.T, status int, reply string) (*Client, *request) {
	t.Helper()
	got := &request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*got = request{r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(b)}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL+"/mcp/", " tok ", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return c, got
}

func TestClientRequests(t *testing.T) {
	user := model.User{ID: 7, Handle: "alice"}
	token := model.APIToken{ID: 3, Prefix: "ptm_ab"}
	no := false
	for _, tc := range []struct {
		name                     string
		call                     func(context.Context, *Client) (any, error)
		reply                    any
		wantMethod, path, wantIn string
	}{
		{"Me", func(ctx context.Context, c *Client) (any, error) { return c.Me(ctx) }, user, "GET", "/v1/me", ""},
		{"ListUsers", func(ctx context.Context, c *Client) (any, error) { return c.ListUsers(ctx) }, []model.User{user}, "GET", "/v1/users", ""},
		{"GetUser", func(ctx context.Context, c *Client) (any, error) { return c.GetUser(ctx, " ") }, user, "GET", "/v1/users/me", ""},
		{"GetUser escaped", func(ctx context.Context, c *Client) (any, error) { return c.GetUser(ctx, " a/../b? ") }, user, "GET", "/v1/users/a%2F..%2Fb%3F", ""},
		{"CreateUser", func(ctx context.Context, c *Client) (any, error) {
			return c.CreateUser(ctx, CreateUserRequest{Handle: "alice", Admin: true})
		}, user, "POST", "/v1/users", `{"handle":"alice","admin":true}`},
		{"UpdateUser", func(ctx context.Context, c *Client) (any, error) {
			return c.UpdateUser(ctx, "alice", UpdateUserRequest{Disabled: &no})
		}, user, "PATCH", "/v1/users/alice", `{"disabled":false}`},
		{"ListTokens", func(ctx context.Context, c *Client) (any, error) { return c.ListTokens(ctx, "me") }, []model.APIToken{token}, "GET", "/v1/users/me/tokens", ""},
		{"CreateToken", func(ctx context.Context, c *Client) (any, error) {
			return c.CreateToken(ctx, "alice", CreateTokenRequest{Name: "n", TTL: "30d"})
		}, model.NewAPIToken{APIToken: token, Token: "ptm_abc"}, "POST", "/v1/users/alice/tokens", `{"name":"n","ttl":"30d"}`},
		{"RevokeToken", func(ctx context.Context, c *Client) (any, error) { return c.RevokeToken(ctx, "alice", " 3/x ") }, token, "DELETE", "/v1/users/alice/tokens/3%2Fx", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"ok": true, "data": tc.reply})
			if err != nil {
				t.Fatal(err)
			}
			c, got := newServer(t, 200, string(raw))
			out, err := tc.call(t.Context(), c)
			if err != nil || !reflect.DeepEqual(out, tc.reply) {
				t.Errorf("returned %+v, %v; want %+v", out, err, tc.reply)
			}
			want := request{tc.wantMethod, tc.path, "Bearer tok", "", tc.wantIn}
			if tc.wantIn != "" {
				want.contentType = "application/json"
			}
			if *got != want {
				t.Errorf("sent %+v, want %+v", *got, want)
			}
		})
	}
}

func TestClientErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		status           int
		reply, code, msg string
	}{
		"the server's own error":    {403, `{"ok":false,"error":{"code":"ACCESS_DENIED","message":"admins only","hint":"ask one"}}`, model.ErrCodeAccessDenied, "admins only (hint: ask one)"},
		"an error without a reason": {500, `{"ok":false}`, model.ErrCodeGeneral, "server returned HTTP 500"},
		"some other page":           {404, "<html>x" + strings.Repeat("é", 300), model.ErrCodeGeneral, "HTTP 404"},
		"data of the wrong kind":    {200, `{"ok":true,"data":[]}`, model.ErrCodeGeneral, "decode response"},
	} {
		c, _ := newServer(t, tc.status, tc.reply)
		_, err := c.Me(t.Context())
		if code(err) != tc.code || !strings.Contains(err.Error(), tc.msg) || len(err.Error()) > 500 || !utf8.ValidString(err.Error()) {
			t.Errorf("%s: %v", name, err)
		}
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	c, err := NewClient(srv.URL, "tok", nil)
	srv.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Me(t.Context()); code(err) != model.ErrCodeGeneral || strings.Contains(err.Error(), "Bearer") {
		t.Errorf("a server that is away: %v", err)
	}
}

func TestNewClientChecksTheURL(t *testing.T) {
	for _, u := range []string{"", "ptm.example.com", "ftp://ptm.example.com", "https://", "http://ptm.example.com", "http://100.64.0.1:8788", "http://localhost.example.com"} {
		if _, err := NewClient(u, "tok", nil); code(err) != model.ErrCodeValidation {
			t.Errorf("NewClient(%q): %v", u, err)
		}
	}
	for u, want := range map[string]string{
		"https://ptm.example.com/":             "https://ptm.example.com",
		"https://ptm.example.com/base/mcp?x#y": "https://ptm.example.com/base",
		"http://127.0.0.1:8788/mcp":            "http://127.0.0.1:8788",
		"http://[::1]:8788":                    "http://[::1]:8788",
		" http://localhost:8788 ":              "http://localhost:8788",
	} {
		c, err := NewClient(u, "tok", nil)
		if err != nil {
			t.Errorf("NewClient(%q): %v", u, err)
		} else if got := c.base.String(); got != want {
			t.Errorf("NewClient(%q) uses %s, want %s", u, got, want)
		}
	}
	if _, err := NewClient("https://ptm.example.com", " ", nil); code(err) != model.ErrCodeValidation {
		t.Errorf("without a token: %v", err)
	}
}
