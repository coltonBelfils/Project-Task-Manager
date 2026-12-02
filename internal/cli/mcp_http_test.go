package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestMCPHTTPFlagValidation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "http.db")
	t.Setenv("PTM_MCP_TOKENS", "")
	t.Setenv("PTM_BOOTSTRAP_TOKEN_SHA256", "")
	t.Setenv("PTM_BOOTSTRAP_ADMIN", "")

	cases := []struct {
		name string
		env  map[string]string
		args []string
		want string
	}{
		{"no-auth on all interfaces", nil, []string{"mcp", "--http", ":0", "--no-auth"}, "only allowed on a loopback"},
		{"no-auth on public ip", nil, []string{"mcp", "--http", "0.0.0.0:0", "--no-auth"}, "only allowed on a loopback"},
		{"http-only flags without --http", nil, []string{"mcp", "--no-auth"}, "require --http"},
		{"legacy token env", map[string]string{"PTM_MCP_TOKENS": "token-aaaaaaaaaaaaaaaa"}, []string{"mcp", "--http", "127.0.0.1:0"}, "no longer supported"},
		{"bad bootstrap digest", map[string]string{"PTM_BOOTSTRAP_TOKEN_SHA256": "abc"}, []string{"mcp", "--http", "127.0.0.1:0"}, "64 hex"},
		{"no-auth with bootstrap", map[string]string{"PTM_BOOTSTRAP_TOKEN_SHA256": strings.Repeat("a", 64)}, []string{"mcp", "--http", "127.0.0.1:0", "--no-auth"}, "conflicts"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			code, env, raw := runCLI(t, dbPath, append([]string{"--json"}, tc.args...)...)
			if code != model.ExitValidation || env.Error == nil || !strings.Contains(env.Error.Message, tc.want) {
				t.Fatalf("code=%d raw=%s, want validation error containing %q", code, raw, tc.want)
			}
		})
	}
}
