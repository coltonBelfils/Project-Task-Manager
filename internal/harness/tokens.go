package harness

import (
	"bytes"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"ptm/internal/config"
)

var tokenPattern = regexp.MustCompile(`ptm_[0-9a-f]{64}`)

// TokenCandidate is an API token found on this computer, and where.
type TokenCandidate struct {
	Token, From string
}

// TokenCandidates lists the tokens setup may try, best first: ptm's own token file, the
// environment, then the MCP settings of agents, but only from files that name the server's
// host, so a token is never sent to a server it was not made for.
func TokenCandidates(home, server string, getenv func(string) string) []TokenCandidate {
	var out []TokenCandidate
	seen := map[string]bool{}
	add := func(tok, from string) {
		if tok = strings.TrimSpace(tok); tok != "" && !seen[tok] {
			seen[tok] = true
			out = append(out, TokenCandidate{tok, from})
		}
	}
	tokenFile := filepath.Join(config.DirIn(home), "token")
	if b, err := os.ReadFile(tokenFile); err == nil {
		add(string(b), "~/.config/ptm/token")
	}
	for _, env := range []string{config.EnvRemoteToken, config.EnvLegacyToken} {
		add(getenv(env), "$"+env)
	}
	host := ""
	if u, err := url.Parse(server); err == nil {
		host = u.Hostname()
	}
	if host == "" {
		return out
	}
	for _, rel := range append(mcpFiles(), ".config/ptm/prime-remote") {
		b, err := readLimited(filepath.Join(home, rel), 8<<20)
		if err != nil || !bytes.Contains(b, []byte(host)) {
			continue
		}
		for _, tok := range tokenPattern.FindAll(b, -1) {
			add(string(tok), "~/"+rel)
		}
	}
	return out
}

func readLimited(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, n))
}

// SaveToken writes the token to ~/.config/ptm/token, where ptm-link reads it. A different
// token already there is kept as token.bak.
func SaveToken(home, tok string) (string, error) {
	dir := config.DirIn(home)
	path := filepath.Join(dir, "token")
	if b, err := os.ReadFile(path); err == nil {
		if strings.TrimSpace(string(b)) == tok {
			return path, nil
		}
		if err := os.Rename(path, path+".bak"); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, []byte(tok+"\n"), 0o600)
}

// SaveServer writes the normalized server base URL (without a trailing /mcp or slash) to
// ~/.config/ptm/prime-remote so ptm-link status and doctor know the canonical server.
func SaveServer(home, server string) (string, error) {
	base := strings.TrimRight(strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(server), "/"), "/mcp"), "/")
	dir := config.DirIn(home)
	path := filepath.Join(dir, "prime-remote")
	if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) == base {
		return path, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, []byte(base+"\n"), 0o600)
}
