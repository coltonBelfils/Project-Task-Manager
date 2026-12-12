package cli

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/remote"
	"ptm/internal/store"
)

func clearRemoteEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"PTM_REMOTE_URL", "PTM_REMOTE_TOKEN", "PTM_REMOTE_TOKEN_FILE"} {
		t.Setenv(k, "")
	}
}

func decodeData(t *testing.T, env jsonEnvelope, out any) {
	t.Helper()
	if err := json.Unmarshal(env.Data, out); err != nil {
		t.Fatalf("decode %s: %v", env.Data, err)
	}
}

func mustCLI(t *testing.T, dbPath string, args ...string) jsonEnvelope {
	t.Helper()
	code, env, raw := runCLI(t, dbPath, append([]string{"--json"}, args...)...)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("ptm %v: code=%d raw=%s", args, code, raw)
	}
	return env
}

func TestCLIUserAndTokenLocal(t *testing.T) {
	clearRemoteEnv(t)
	dbPath := filepath.Join(t.TempDir(), "acc.db")

	var me model.User
	decodeData(t, mustCLI(t, dbPath, "user", "me"), &me)
	if me.Handle != "local" || !me.IsAdmin {
		t.Fatalf("local me = %+v", me)
	}
	mustCLI(t, dbPath, "user", "add", "alice", "--name", "Alice")
	var tok model.NewAPIToken
	decodeData(t, mustCLI(t, dbPath, "token", "create", "--user", "alice", "--name", "laptop", "--ttl", "30d"), &tok)
	if !strings.HasPrefix(tok.Token, store.TokenPrefix) || tok.UserHandle != "alice" || tok.ExpiresAt == "" {
		t.Fatalf("token = %+v", tok)
	}
	var list []model.APIToken
	decodeData(t, mustCLI(t, dbPath, "token", "list", "-u", "alice"), &list)
	if len(list) != 1 || list[0].Prefix != tok.Prefix {
		t.Fatalf("tokens = %+v", list)
	}
	var u model.User
	decodeData(t, mustCLI(t, dbPath, "user", "update", "alice", "--disable"), &u)
	if !u.Disabled {
		t.Fatalf("disable = %+v", u)
	}
	mustCLI(t, dbPath, "token", "revoke", tok.Prefix, "--user", "alice")

	// Human output: the token goes to stdout alone so it can be captured.
	var out, errOut strings.Builder
	if code := Execute([]string{"--db", dbPath, "token", "create", "--name", "x"}, &out, &errOut, nil); code != 0 {
		t.Fatalf("human token create: %d %s", code, errOut.String())
	}
	if s := strings.TrimSpace(out.String()); !strings.HasPrefix(s, store.TokenPrefix) || strings.Contains(s, "\n") {
		t.Fatalf("stdout = %q", out.String())
	}
	if !strings.Contains(errOut.String(), "only time") {
		t.Fatalf("stderr = %q", errOut.String())
	}

	// A worker token (PTM-335): printed with the worker URL it opens.
	mustCLI(t, dbPath, "project", "create", "Workers", "--key", "WK")
	mustCLI(t, dbPath, "add", "Leaf", "-p", "WK")
	out.Reset()
	errOut.Reset()
	if code := Execute([]string{"--db", dbPath, "token", "create", "--worker", "WK-1"}, &out, &errOut, nil); code != 0 {
		t.Fatalf("worker token create: %d %s", code, errOut.String())
	}
	if s := strings.TrimSpace(out.String()); !strings.HasPrefix(s, store.WorkerTokenPrefix) {
		t.Fatalf("worker stdout = %q", out.String())
	}
	if !strings.Contains(errOut.String(), "/mcp?worker=WK-1&agent=worker-wk-1") {
		t.Fatalf("worker stderr = %q", errOut.String())
	}

	cases := []struct {
		args []string
		code int
	}{
		{[]string{"user", "add", "local"}, model.ExitValidation},
		{[]string{"user", "add", "alice"}, model.ExitConflict},
		{[]string{"user", "show", "nobody"}, model.ExitNotFound},
		{[]string{"user", "update", "alice"}, model.ExitValidation},
		{[]string{"user", "update", "alice", "--disable", "--enable"}, model.ExitValidation},
		{[]string{"user", "update", "me", "--admin=false"}, model.ExitValidation},
		{[]string{"token", "create", "--ttl", "never"}, model.ExitValidation},
		{[]string{"token", "create", "--worker", "WK-1", "--ttl", "8d"}, model.ExitValidation},
		{[]string{"token", "create", "--worker", "WK-1", "--user", "alice"}, model.ExitValidation},
		{[]string{"token", "create", "--agent", "fern"}, model.ExitValidation},
		{[]string{"token", "revoke", "999"}, model.ExitNotFound},
		{[]string{"token", "list", "--token-file", "/nope"}, model.ExitValidation},
	}
	for _, tc := range cases {
		if code, _, raw := runCLI(t, dbPath, append([]string{"--json"}, tc.args...)...); code != tc.code {
			t.Errorf("ptm %v: code=%d want %d: %s", tc.args, code, tc.code, raw)
		}
	}
}

func TestCLIUserAndTokenRemote(t *testing.T) {
	clearRemoteEnv(t)
	adminTok, err := store.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	app, err := remote.New(remote.Config{
		DBPath:      filepath.Join(t.TempDir(), "hosted.db"),
		JournalMode: db.JournalDelete,
		Bootstrap:   &remote.Bootstrap{Handle: "admin", TokenSHA256: store.HashToken(adminTok)},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)

	// The local database must not be touched in remote mode.
	localDB := filepath.Join(t.TempDir(), "local.db")
	t.Setenv("PTM_REMOTE_URL", srv.URL+"/mcp")
	t.Setenv("PTM_REMOTE_TOKEN", adminTok)

	var me model.User
	decodeData(t, mustCLI(t, localDB, "user", "me"), &me)
	if me.Handle != "admin" || !me.IsAdmin {
		t.Fatalf("remote me = %+v", me)
	}
	mustCLI(t, localDB, "user", "add", "bob")
	var bobTok model.NewAPIToken
	decodeData(t, mustCLI(t, localDB, "token", "create", "-u", "bob"), &bobTok)
	if _, err := os.Stat(localDB); !os.IsNotExist(err) {
		t.Fatalf("remote mode created the local database: %v", err)
	}

	// As bob, via a token file: self-service works, admin actions are refused.
	tokFile := filepath.Join(t.TempDir(), "bob.token")
	if err := os.WriteFile(tokFile, []byte(bobTok.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PTM_REMOTE_TOKEN", "")
	t.Setenv("PTM_REMOTE_TOKEN_FILE", tokFile)
	decodeData(t, mustCLI(t, localDB, "user", "me"), &me)
	if me.Handle != "bob" {
		t.Fatalf("bob me = %+v", me)
	}
	if code, env, raw := runCLI(t, localDB, "--json", "user", "list"); code != model.ExitPermission || env.Error.Code != model.ErrCodeAccessDenied {
		t.Fatalf("bob user list: code=%d %s", code, raw)
	}
	if code, _, raw := runCLI(t, localDB, "--json", "token", "list", "-u", "admin"); code != model.ExitNotFound {
		t.Fatalf("bob admin tokens: code=%d %s", code, raw)
	}
	mustCLI(t, localDB, "token", "revoke", bobTok.Prefix)
	if code, env, raw := runCLI(t, localDB, "--json", "user", "me"); code != model.ExitPermission || env.Error.Code != model.ErrCodeUnauthorized {
		t.Fatalf("revoked token: code=%d %s", code, raw)
	}

	// Plain http to a non-loopback host is refused before any request.
	t.Setenv("PTM_REMOTE_URL", "http://example.com")
	if code, _, raw := runCLI(t, localDB, "--json", "user", "me"); code != model.ExitValidation || !strings.Contains(raw, "plain http") {
		t.Fatalf("plain http: code=%d %s", code, raw)
	}
	t.Setenv("PTM_REMOTE_URL", "https://example.com")
	t.Setenv("PTM_REMOTE_TOKEN_FILE", "")
	if code, _, raw := runCLI(t, localDB, "--json", "user", "me"); code != model.ExitValidation || !strings.Contains(raw, "no API token") {
		t.Fatalf("missing token: code=%d %s", code, raw)
	}
}
