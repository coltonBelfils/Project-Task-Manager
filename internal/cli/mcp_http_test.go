package cli

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/db/dbtest"
	"ptm/internal/model"
)

func TestMCPHTTPFlagValidation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "http.db")
	t.Setenv("PTM_MCP_TOKENS", "")
	t.Setenv("PTM_BOOTSTRAP_TOKEN_SHA256", "")
	t.Setenv("PTM_BOOTSTRAP_ADMIN", "")
	t.Setenv("PTM_PUBLIC_URL", "")
	t.Setenv("PTM_TRUST_PROXY", "")

	cases := []struct {
		name string
		env  map[string]string
		args []string
		want string
	}{
		{"no-auth on all interfaces", nil, []string{"mcp", "--http", ":0", "--no-auth"}, "only allowed on a loopback"},
		{"no-auth on public ip", nil, []string{"mcp", "--http", "0.0.0.0:0", "--no-auth"}, "only allowed on a loopback"},
		{"http-only flags without --http", nil, []string{"mcp", "--no-auth"}, "require --http"},
		{"public-url without --http", nil, []string{"mcp", "--public-url", "https://example.com"}, "require --http"},
		{"trust-proxy without --http", nil, []string{"mcp", "--trust-proxy"}, "require --http"},
		{"invalid public-url flag", nil, []string{"mcp", "--http", "127.0.0.1:0", "--no-auth", "--public-url", "https://example.com/mcp"}, "public URL"},
		{"malformed public-url flag", nil, []string{"mcp", "--http", "127.0.0.1:0", "--no-auth", "--public-url", "not-a-url"}, "public URL"},
		{"invalid public-url env", map[string]string{"PTM_PUBLIC_URL": "https://example.com/mcp"}, []string{"mcp", "--http", "127.0.0.1:0", "--no-auth"}, "public URL"},
		{"invalid trust-proxy env", map[string]string{"PTM_TRUST_PROXY": "maybe"}, []string{"mcp", "--http", "127.0.0.1:0", "--no-auth"}, "PTM_TRUST_PROXY"},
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

func TestMCPHTTPPublicURLWiring(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "http.db")
	dbtest.File(t, dbPath)
	linkDir := filepath.Join(dir, "link")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linkDir, "ptm-link-darwin-arm64"), []byte("program"), 0o644); err != nil {
		t.Fatal(err)
	}

	startAndFetch := func(t *testing.T, extraArgs ...string) string {
		t.Helper()
		pr, pw := io.Pipe()
		var outBuf bytes.Buffer
		app := NewApp(&outBuf, pw, nil)
		t.Cleanup(app.Close)

		root := app.NewRootCmd()
		args := append([]string{"--db", dbPath, "mcp", "--http", "127.0.0.1:0", "--no-auth"}, extraArgs...)
		root.SetArgs(args)
		root.SetOut(&outBuf)
		root.SetErr(pw)

		urlCh := make(chan string, 1)
		scanDone := make(chan struct{})
		go func() {
			defer close(scanDone)
			sc := bufio.NewScanner(pr)
			sent := false
			for sc.Scan() {
				line := sc.Text()
				if !sent {
					if _, rest, ok := strings.Cut(line, "listening on "); ok {
						if u, _, ok := strings.Cut(rest, "/mcp"); ok {
							urlCh <- u
							sent = true
						}
					}
				}
			}
		}()

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			err := root.ExecuteContext(ctx)
			_ = pw.Close()
			errCh <- err
		}()
		t.Cleanup(func() {
			cancel()
			select {
			case err := <-errCh:
				if err != nil {
					t.Errorf("mcp server exited with error: %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Errorf("mcp server did not shut down in time")
			}
			<-scanDone
		})

		var baseURL string
		select {
		case baseURL = <-urlCh:
		case err := <-errCh:
			t.Fatalf("mcp server exited before listening: %v", err)
		case <-time.After(30 * time.Second):
			t.Fatal("timed out waiting for mcp server listen address")
		}

		req, err := http.NewRequest(http.MethodGet, baseURL+"/link/install.sh", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Forwarded-Host", "evil.example")
		req.Header.Set("X-Forwarded-Proto", "http")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /link/install.sh = %d: %s", resp.StatusCode, body)
		}
		return string(body)
	}

	t.Setenv("PTM_MCP_TOKENS", "")
	t.Setenv("PTM_BOOTSTRAP_TOKEN_SHA256", "")
	t.Setenv("PTM_BOOTSTRAP_ADMIN", "")
	t.Setenv("PTM_TRUST_PROXY", "")
	t.Setenv("PTM_PUBLIC_URL", "https://env.example:8443")

	if got := startAndFetch(t); !strings.Contains(got, "server='https://env.example:8443'") {
		t.Fatalf("env PTM_PUBLIC_URL did not win: %s", got)
	}
	if got := startAndFetch(t, "--public-url", "https://flag.example:8443"); !strings.Contains(got, "server='https://flag.example:8443'") {
		t.Fatalf("--public-url flag did not override env: %s", got)
	}
}
