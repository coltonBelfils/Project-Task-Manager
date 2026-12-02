package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestMCPHTTPFlagValidation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "http.db")
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PTM_MCP_TOKENS", "")

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no token", []string{"mcp", "--http", "127.0.0.1:0"}, "requires a bearer token"},
		{"no-auth on all interfaces", []string{"mcp", "--http", ":0", "--no-auth"}, "only allowed on a loopback"},
		{"no-auth on public ip", []string{"mcp", "--http", "0.0.0.0:0", "--no-auth"}, "only allowed on a loopback"},
		{"http-only flags without --http", []string{"mcp", "--no-auth"}, "require --http"},
		{"short token", []string{"mcp", "--http", "127.0.0.1:0", "--token-file", tokenFile}, "at least 16"},
		{"missing token file", []string{"mcp", "--http", "127.0.0.1:0", "--token-file", tokenFile + ".nope"}, "read --token-file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, env, raw := runCLI(t, dbPath, append([]string{"--json"}, tc.args...)...)
			if code != model.ExitValidation || env.Error == nil || !strings.Contains(env.Error.Message, tc.want) {
				t.Fatalf("code=%d raw=%s, want validation error containing %q", code, raw, tc.want)
			}
		})
	}

	t.Run("no-auth conflicts with tokens", func(t *testing.T) {
		t.Setenv("PTM_MCP_TOKENS", "token-aaaaaaaaaaaaaaaa")
		code, env, raw := runCLI(t, dbPath, "--json", "mcp", "--http", "127.0.0.1:0", "--no-auth")
		if code != model.ExitValidation || env.Error == nil || !strings.Contains(env.Error.Message, "conflicts") {
			t.Fatalf("code=%d raw=%s", code, raw)
		}
	})
}
