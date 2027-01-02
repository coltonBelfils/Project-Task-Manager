package harness

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// EditCodexMCP sets or replaces [mcp_servers.<name>] and [mcp_servers.<name>.http_headers]
// in a Codex config.toml while preserving comments, blank lines, and all unrelated tables.
// Because the entry holds a Bearer token, files and backups are written with mode 0600.
func EditCodexMCP(path, name, mcpURL, token string) error {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	existed := err == nil
	target, err := linkTarget(path)
	if err != nil {
		return err
	}

	var kept []string
	skipping := false
	sc := bufio.NewScanner(bytes.NewReader(old))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && !strings.HasPrefix(trimmed, "[[") {
			if end := strings.IndexByte(trimmed, ']'); end > 0 {
				parts := tomlKeyPath(trimmed[1:end])
				skipping = len(parts) >= 2 && parts[0] == "mcp_servers" && parts[1] == name &&
					(len(parts) == 2 || (len(parts) == 3 && parts[2] == "http_headers"))
			} else {
				skipping = false
			}
		} else if strings.HasPrefix(trimmed, "[[") {
			skipping = false
		}
		if !skipping {
			kept = append(kept, line)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
		kept = kept[:len(kept)-1]
	}

	block := formatCodexMCPBlock(name, mcpURL, token)
	var out strings.Builder
	if len(kept) > 0 {
		out.WriteString(strings.Join(kept, "\n"))
		out.WriteString("\n\n")
	}
	out.WriteString(block)
	updated := []byte(out.String())

	if existed && bytes.Equal(updated, old) {
		return os.Chmod(target, 0o600)
	}
	if existed {
		if backup := path + ".before-ptm-link"; !exists(backup) {
			if err := os.WriteFile(backup, old, 0o600); err != nil {
				return err
			}
			_ = os.Chmod(backup, 0o600)
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp := target + ".ptm-link-tmp"
	if err := os.WriteFile(tmp, updated, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, target)
}

func formatCodexMCPBlock(name, mcpURL, token string) string {
	table := name
	if !isBareTOMLKey(name) {
		table = strconv.Quote(name)
	}
	return "[mcp_servers." + table + "]\n" +
		"url = " + strconv.Quote(mcpURL) + "\n" +
		"enabled = true\n\n" +
		"[mcp_servers." + table + ".http_headers]\n" +
		"Authorization = " + strconv.Quote("Bearer "+token) + "\n"
}

func isBareTOMLKey(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// codexServerAuth reads the url and Authorization Bearer token for server name from config.toml.
func codexServerAuth(path, name string) (mcpURL, token string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	section := ""
	sc := bufio.NewScanner(io.LimitReader(f, 8<<20))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		if line[0] == '[' {
			section = ""
			if strings.HasPrefix(line, "[[") {
				continue
			}
			if end := strings.IndexByte(line, ']'); end > 0 {
				parts := tomlKeyPath(line[1:end])
				if len(parts) == 2 && parts[0] == "mcp_servers" && parts[1] == name {
					section = "server"
				} else if len(parts) == 3 && parts[0] == "mcp_servers" && parts[1] == name && parts[2] == "http_headers" {
					section = "headers"
				}
			}
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, val = strings.Trim(strings.TrimSpace(key), `"'`), strings.TrimSpace(val)
		switch {
		case section == "server" && key == "url":
			mcpURL = tomlString(val)
		case section == "headers" && strings.EqualFold(key, "Authorization"):
			token = extractBearer(tomlString(val))
		}
	}
	return mcpURL, token
}
