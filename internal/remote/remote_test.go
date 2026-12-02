package remote

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

// tokA is the bootstrap admin's token in every App made by newApp.
var tokA = mustToken()

func mustToken() string {
	t, err := store.GenerateToken()
	if err != nil {
		panic(err)
	}
	return t
}

func newApp(t *testing.T, dbPath string, mutate ...func(*Config)) *App {
	t.Helper()
	cfg := Config{
		DBPath:      dbPath,
		JournalMode: db.JournalDelete,
		Bootstrap:   &Bootstrap{Handle: "admin", TokenSHA256: store.HashToken(tokA)},
	}
	for _, m := range mutate {
		m(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func do(t *testing.T, h http.Handler, method, path string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func auth(tok string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/json"}
}

// api calls a /v1 endpoint as tok, checks the status, and decodes the envelope's data into out.
func api(t *testing.T, h http.Handler, tok, method, path, body string, wantStatus int, out any) envelope {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	rec := do(t, h, method, path, rd, auth(tok))
	if rec.Code != wantStatus {
		t.Fatalf("%s %s status = %d, want %d: %s", method, path, rec.Code, wantStatus, rec.Body.String())
	}
	var env envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("%s %s: decode %q: %v", method, path, rec.Body.String(), err)
	}
	if out != nil && env.OK {
		if err := json.Unmarshal(env.Data, out); err != nil {
			t.Fatal(err)
		}
	}
	return env
}

type envelope struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Error *model.AppError `json:"error"`
}

// newUser creates a user as the admin and returns a token for them.
func newUser(t *testing.T, h http.Handler, handle string) string {
	t.Helper()
	api(t, h, tokA, http.MethodPost, "/v1/users", `{"handle":"`+handle+`"}`, http.StatusCreated, nil)
	var tok model.NewAPIToken
	api(t, h, tokA, http.MethodPost, "/v1/users/"+handle+"/tokens", `{"name":"test"}`, http.StatusCreated, &tok)
	return tok.Token
}

// mcpCall invokes an MCP tool over HTTP as tok and returns the tool's text and error flag.
func mcpCall(t *testing.T, h http.Handler, tok, name, args string) (string, bool) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
	rec := do(t, h, http.MethodPost, "/mcp", strings.NewReader(body), auth(tok))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s status = %d: %s", name, rec.Code, rec.Body.String())
	}
	var env struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Result.Content) == 0 {
		t.Fatalf("%s: no content: %s", name, rec.Body.String())
	}
	return env.Result.Content[0].Text, env.Result.IsError
}

// callTool is mcpCall as the admin that fails the test on a tool error.
func callTool(t *testing.T, h http.Handler, name, args string) string {
	t.Helper()
	return callToolAs(t, h, tokA, name, args)
}

func callToolAs(t *testing.T, h http.Handler, tok, name, args string) string {
	t.Helper()
	out, isErr := mcpCall(t, h, tok, name, args)
	if isErr {
		t.Fatalf("%s failed: %s", name, out)
	}
	return out
}

func TestNewValidatesConfig(t *testing.T) {
	dir := t.TempDir()
	if _, err := New(Config{}); err == nil {
		t.Fatal("expected error without DBPath")
	}
	bad := []*Bootstrap{
		{Handle: "Not Valid", TokenSHA256: store.HashToken(tokA)},
		{Handle: "admin", TokenSHA256: "abc"},
		{Handle: "admin", TokenSHA256: tokA},
		{Handle: "me", TokenSHA256: store.HashToken(tokA)},
	}
	for i, b := range bad {
		if a, err := New(Config{DBPath: filepath.Join(dir, "bad.db"), Bootstrap: b}); err == nil {
			_ = a.Close()
			t.Errorf("bootstrap %d (%+v) accepted", i, b)
		}
	}

	a, err := New(Config{DBPath: filepath.Join(dir, "c.db"), AllowNoAuth: true})
	if err != nil {
		t.Fatalf("AllowNoAuth: %v", err)
	}
	defer a.Close()
	var me model.User
	api(t, a.Handler(), "", http.MethodGet, "/v1/me", "", http.StatusOK, &me)
	if me.ID != store.LocalUserID {
		t.Fatalf("no-auth user = %+v, want local", me)
	}
}

func TestBootstrapFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	sum := store.HashToken(tokA)
	if b, err := BootstrapFromEnv(env(nil)); b != nil || err != nil {
		t.Fatalf("empty env = %+v, %v", b, err)
	}
	if b, err := BootstrapFromEnv(env(map[string]string{"PTM_BOOTSTRAP_TOKEN_SHA256": sum})); err != nil || b.Handle != DefaultBootstrapAdmin || b.TokenSHA256 != sum {
		t.Fatalf("digest only = %+v, %v", b, err)
	}
	if b, err := BootstrapFromEnv(env(map[string]string{"PTM_BOOTSTRAP_TOKEN_SHA256": sum, "PTM_BOOTSTRAP_ADMIN": "colt"})); err != nil || b.Handle != "colt" {
		t.Fatalf("with admin = %+v, %v", b, err)
	}
	if _, err := BootstrapFromEnv(env(map[string]string{"PTM_BOOTSTRAP_ADMIN": "colt"})); err == nil {
		t.Fatal("admin without digest accepted")
	}
	if _, err := BootstrapFromEnv(env(map[string]string{"PTM_BOOTSTRAP_TOKEN_SHA256": tokA})); err == nil {
		t.Fatal("plaintext token accepted as digest")
	}
}

func TestSplitList(t *testing.T) {
	if got := strings.Join(SplitList(" a, b\n c,,\td "), "|"); got != "a|b|c|d" {
		t.Fatalf("SplitList = %q", got)
	}
	if len(SplitList("  ")) != 0 {
		t.Fatal("expected no entries")
	}
}

func TestAuthOriginHealthAndRouting(t *testing.T) {
	a := newApp(t, filepath.Join(t.TempDir(), "ptm.db"), func(c *Config) {
		c.AllowedOrigins = []string{"https://ok.example"}
	})
	h := a.Handler()
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	cases := []struct {
		name    string
		headers map[string]string
		status  int
	}{
		{"no auth", map[string]string{"Content-Type": "application/json"}, http.StatusUnauthorized},
		{"wrong token", auth(mustToken()), http.StatusUnauthorized},
		{"not a ptm token", auth("token-wrong-wrong-wrong"), http.StatusUnauthorized},
		{"basic scheme", map[string]string{"Authorization": "Basic " + tokA}, http.StatusUnauthorized},
		{"admin token", auth(tokA), http.StatusOK},
		{"lowercase scheme", map[string]string{"Authorization": "bearer " + tokA, "Content-Type": "application/json"}, http.StatusOK},
		{"bad origin", map[string]string{"Authorization": "Bearer " + tokA, "Origin": "https://evil.example"}, http.StatusForbidden},
		{"good origin", map[string]string{"Authorization": "Bearer " + tokA, "Origin": "https://ok.example", "Content-Type": "application/json"}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, http.MethodPost, "/mcp", strings.NewReader(ping), tc.headers)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == http.StatusUnauthorized {
				if !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
					t.Fatal("missing WWW-Authenticate header")
				}
				var env envelope
				if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Error == nil || env.Error.Code != model.ErrCodeUnauthorized {
					t.Fatalf("401 body = %s", rec.Body.String())
				}
			}
		})
	}

	if rec := do(t, h, http.MethodGet, "/healthz", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d", rec.Code)
	}
	if rec := do(t, h, http.MethodGet, "/nope", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown path status = %d", rec.Code)
	}
	for _, p := range []string{"/v1/admin/db", "/v1/me", "/v1/users"} {
		if rec := do(t, h, http.MethodGet, p, nil, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s status = %d", p, rec.Code)
		}
	}
	if rec := do(t, h, http.MethodGet, "/mcp", nil, auth(tokA)); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp status = %d", rec.Code)
	}
}

func TestMCPRunsAsAuthenticatedUser(t *testing.T) {
	a := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := a.Handler()
	alice := newUser(t, h, "alice")
	bob := newUser(t, h, "bob")

	callToolAs(t, h, alice, "ptm_project_create", `{"name":"Shared Key","key":"SAME"}`)
	callToolAs(t, h, alice, "ptm_project_create", `{"name":"Alice Only","key":"ALC"}`)
	callToolAs(t, h, alice, "ptm_add", `{"project":"SAME","title":"alice secret"}`)
	callToolAs(t, h, bob, "ptm_project_create", `{"name":"Shared Key","key":"SAME"}`)
	callToolAs(t, h, bob, "ptm_add", `{"project":"SAME","title":"bob task"}`)

	if out := callToolAs(t, h, bob, "ptm_show", `{"task":"SAME-1"}`); !strings.Contains(out, "bob task") || strings.Contains(out, "alice") {
		t.Fatalf("bob SAME-1 = %s", out)
	}
	if out := callToolAs(t, h, bob, "ptm_project_list", `{}`); strings.Contains(out, "ALC") {
		t.Fatalf("bob sees alice's project: %s", out)
	}
	if out, isErr := mcpCall(t, h, bob, "ptm_list", `{"project":"ALC"}`); !isErr || !strings.Contains(out, model.ErrCodeNotFound) {
		t.Fatalf("bob list ALC = %s (isError %v), want not found", out, isErr)
	}
	if out := callToolAs(t, h, bob, "ptm_search", `{"query":"secret","all_projects":true}`); strings.Contains(out, "alice") {
		t.Fatalf("bob search leaked: %s", out)
	}
	// The admin is a user like any other: no implicit access to other users' projects.
	if out := callTool(t, h, "ptm_project_list", `{}`); strings.Contains(out, "SAME") {
		t.Fatalf("admin sees others' projects over MCP: %s", out)
	}
	// Activity is attributed to the authenticated handle.
	if out := callToolAs(t, h, alice, "ptm_activity", `{"project":"SAME"}`); !strings.Contains(out, `"alice"`) {
		t.Fatalf("alice activity lacks her handle: %s", out)
	}
}

func TestAccountAPI(t *testing.T) {
	a := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := a.Handler()
	alice := newUser(t, h, "alice")
	bob := newUser(t, h, "bob")

	var me model.User
	api(t, h, alice, http.MethodGet, "/v1/me", "", http.StatusOK, &me)
	if me.Handle != "alice" || me.IsAdmin {
		t.Fatalf("alice /v1/me = %+v", me)
	}
	var adminMe model.User
	api(t, h, tokA, http.MethodGet, "/v1/users/me", "", http.StatusOK, &adminMe)
	if adminMe.Handle != "admin" || !adminMe.IsAdmin {
		t.Fatalf("admin = %+v", adminMe)
	}

	// Policy over HTTP.
	api(t, h, alice, http.MethodGet, "/v1/users", "", http.StatusForbidden, nil)
	api(t, h, alice, http.MethodPost, "/v1/users", `{"handle":"eve"}`, http.StatusForbidden, nil)
	api(t, h, alice, http.MethodGet, "/v1/users/bob", "", http.StatusNotFound, nil)
	api(t, h, alice, http.MethodGet, "/v1/users/bob/tokens", "", http.StatusNotFound, nil)
	api(t, h, alice, http.MethodPost, "/v1/users/bob/tokens", `{}`, http.StatusNotFound, nil)
	api(t, h, alice, http.MethodPatch, "/v1/users/me", `{"admin":true}`, http.StatusForbidden, nil)
	var renamed model.User
	api(t, h, alice, http.MethodPatch, "/v1/users/me", `{"display_name":"Alice"}`, http.StatusOK, &renamed)
	if renamed.DisplayName != "Alice" {
		t.Fatalf("rename = %+v", renamed)
	}
	api(t, h, alice, http.MethodPatch, "/v1/users/me", `{"nickname":"x"}`, http.StatusBadRequest, nil)
	api(t, h, alice, http.MethodPost, "/v1/users/me/tokens", `{"ttl":"soon"}`, http.StatusBadRequest, nil)
	api(t, h, tokA, http.MethodPost, "/v1/users", `{"handle":"alice"}`, http.StatusConflict, nil)

	var users []model.User
	api(t, h, tokA, http.MethodGet, "/v1/users", "", http.StatusOK, &users)
	if len(users) != 4 { // local, admin, alice, bob
		t.Fatalf("users = %+v", users)
	}

	// Self-service token lifecycle.
	var second model.NewAPIToken
	api(t, h, alice, http.MethodPost, "/v1/users/me/tokens", `{"name":"ci","ttl":"30d"}`, http.StatusCreated, &second)
	if second.ExpiresAt == "" || second.Token == "" {
		t.Fatalf("second token = %+v", second)
	}
	var list []model.APIToken
	api(t, h, alice, http.MethodGet, "/v1/users/me/tokens", "", http.StatusOK, &list)
	if len(list) != 2 {
		t.Fatalf("alice tokens = %+v", list)
	}
	raw := do(t, h, http.MethodGet, "/v1/users/me/tokens", nil, auth(alice)).Body.String()
	if strings.Contains(raw, second.Token) || strings.Contains(raw, "token_hash") {
		t.Fatalf("token list exposes secrets: %s", raw)
	}
	api(t, h, bob, http.MethodDelete, "/v1/users/alice/tokens/"+second.Prefix, "", http.StatusNotFound, nil)
	api(t, h, alice, http.MethodDelete, "/v1/users/me/tokens/"+second.Prefix, "", http.StatusOK, nil)
	api(t, h, second.Token, http.MethodGet, "/v1/me", "", http.StatusUnauthorized, nil)
	api(t, h, alice, http.MethodGet, "/v1/me", "", http.StatusOK, nil)

	// Disabling a user locks out all of their tokens at once.
	api(t, h, tokA, http.MethodPatch, "/v1/users/alice", `{"disabled":true}`, http.StatusOK, nil)
	api(t, h, alice, http.MethodGet, "/v1/me", "", http.StatusUnauthorized, nil)
	if _, isErr := mcpCall(t, h, bob, "ptm_project_list", `{}`); isErr {
		t.Fatal("bob affected by alice's lockout")
	}
	// The admin cannot lock themselves out.
	api(t, h, tokA, http.MethodPatch, "/v1/users/me", `{"disabled":true}`, http.StatusBadRequest, nil)
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBackupRestoreRoundTrip(t *testing.T) {
	src := newApp(t, filepath.Join(t.TempDir(), "src.db"))
	srcH := src.Handler()
	alice := newUser(t, srcH, "alice")
	callToolAs(t, srcH, alice, "ptm_project_create", `{"name":"Remote","key":"REM"}`)
	callToolAs(t, srcH, alice, "ptm_add", `{"project":"REM","title":"Ship it"}`)

	// Only admins can download or replace the database.
	if rec := do(t, srcH, http.MethodGet, "/v1/admin/db", nil, auth(alice)); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin backup status = %d", rec.Code)
	}
	rec := do(t, srcH, http.MethodGet, "/v1/admin/db", nil, auth(tokA))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/gzip" {
		t.Fatalf("backup status = %d type = %q: %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	snapshot := rec.Body.Bytes()
	if !bytes.HasPrefix(gunzip(t, snapshot), []byte("SQLite format 3\x00")) {
		t.Fatal("backup is not a SQLite file")
	}
	if rec := do(t, srcH, http.MethodPut, "/v1/admin/db", bytes.NewReader(snapshot), auth(alice)); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin restore status = %d", rec.Code)
	}

	// A fresh deployment with the same bootstrap admin; a second App on the same file stands
	// in for another Lambda instance.
	dstPath := filepath.Join(t.TempDir(), "dst.db")
	dst := newApp(t, dstPath)
	peer := newApp(t, dstPath)
	dstH, peerH := dst.Handler(), peer.Handler()
	api(t, peerH, alice, http.MethodGet, "/v1/me", "", http.StatusUnauthorized, nil)

	var res RestoreResult
	api(t, dstH, tokA, http.MethodPut, "/v1/admin/db", string(snapshot), http.StatusOK, &res)
	if res.Projects != 1 || res.Tasks != 1 || res.Users != 3 || !res.CallerTokenValid {
		t.Fatalf("restore result = %+v", res)
	}
	if out := callToolAs(t, dstH, alice, "ptm_list", `{"project":"REM"}`); !strings.Contains(out, "Ship it") {
		t.Fatalf("restored database missing alice's task: %s", out)
	}
	// The peer still had the old file open; it must notice the replacement, users included.
	if out := callToolAs(t, peerH, alice, "ptm_list", `{"project":"REM"}`); !strings.Contains(out, "Ship it") {
		t.Fatalf("peer did not reopen the replaced database: %s", out)
	}

	var jm string
	conn, err := sql.Open("sqlite", dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.QueryRow(`PRAGMA journal_mode`).Scan(&jm); err != nil || jm != "delete" {
		t.Fatalf("restored journal_mode = %q (%v), want delete", jm, err)
	}

	// Overwriting a database with data needs ?replace=1.
	api(t, dstH, tokA, http.MethodPut, "/v1/admin/db", string(snapshot), http.StatusConflict, nil)
	api(t, dstH, tokA, http.MethodPut, "/v1/admin/db?replace=1", string(snapshot), http.StatusOK, &res)
	if res.ReplacedProjects != 1 || res.ReplacedUsers != 1 {
		t.Fatalf("forced restore result = %+v", res)
	}
	callToolAs(t, dstH, alice, "ptm_list", `{"project":"REM"}`)
}

func TestRestoreReportsLostCallerAccess(t *testing.T) {
	// A database from a deployment with a different bootstrap token: after restoring it the
	// caller's token is gone, but this deployment's bootstrap admin token is re-registered.
	otherTok := mustToken()
	src := newApp(t, filepath.Join(t.TempDir(), "src.db"), func(c *Config) {
		c.Bootstrap = &Bootstrap{Handle: "admin", TokenSHA256: store.HashToken(otherTok)}
	})
	rec := do(t, src.Handler(), http.MethodGet, "/v1/admin/db", nil, auth(otherTok))
	if rec.Code != http.StatusOK {
		t.Fatalf("backup = %d", rec.Code)
	}
	dst := newApp(t, filepath.Join(t.TempDir(), "dst.db"))
	h := dst.Handler()
	caller := newUser(t, h, "ops")
	api(t, h, tokA, http.MethodPatch, "/v1/users/ops", `{"admin":true}`, http.StatusOK, nil)

	var res RestoreResult
	api(t, h, caller, http.MethodPut, "/v1/admin/db?replace=1", rec.Body.String(), http.StatusOK, &res)
	if res.CallerTokenValid {
		t.Fatalf("caller token reported valid after restore: %+v", res)
	}
	api(t, h, tokA, http.MethodGet, "/v1/me", "", http.StatusOK, nil)
	api(t, h, otherTok, http.MethodGet, "/v1/me", "", http.StatusOK, nil)
}

func TestRestoreRejectsBadUploads(t *testing.T) {
	a := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := a.Handler()

	foreign := filepath.Join(t.TempDir(), "foreign.db")
	fconn, err := sql.Open("sqlite", foreign)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fconn.Exec(`CREATE TABLE notes(x TEXT)`); err != nil {
		t.Fatal(err)
	}
	_ = fconn.Close()
	foreignBytes, err := os.ReadFile(foreign)
	if err != nil {
		t.Fatal(err)
	}

	// A ptm database where this deployment's bootstrap token belongs to someone else.
	hijackPath := filepath.Join(t.TempDir(), "hijack.db")
	hconn, err := db.Open(hijackPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAccounts(hconn).EnsureBootstrapAdmin(t.Context(), "mallory", store.HashToken(tokA)); err != nil {
		t.Fatal(err)
	}
	_ = hconn.Close()
	hijackBytes, err := os.ReadFile(hijackPath)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		body   []byte
		status int
	}{
		{"not gzip", []byte("plain text"), http.StatusBadRequest},
		{"gzip garbage", gzipBytes(t, []byte("definitely not sqlite")), http.StatusUnprocessableEntity},
		{"foreign sqlite", gzipBytes(t, foreignBytes), http.StatusUnprocessableEntity},
		{"bootstrap token owned by another user", gzipBytes(t, hijackBytes), http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, http.MethodPut, "/v1/admin/db?replace=1", bytes.NewReader(tc.body), auth(tokA))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
		})
	}
	// The live database must still work after rejected uploads.
	callTool(t, h, "ptm_project_create", `{"name":"Still","key":"STL"}`)
}
