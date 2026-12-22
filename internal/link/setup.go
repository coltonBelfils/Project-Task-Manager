package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// What `ptm-link setup` does besides starting the service: find the user's API token, and
// give every agent on this computer the hooks that call ptm-link. The hooks are the user's own
// (not a repository's), so they work in every repository and worktree; each one finds its
// project by itself.

// Me returns the handle of the token's user.
func (c Client) Me(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := c.request(ctx, "GET", "/v1/me", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Data struct {
			Handle string `json:"handle"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return out.Data.Handle, nil
}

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
	tokenFile := filepath.Join(home, ".config", "ptm", "token")
	if b, err := os.ReadFile(tokenFile); err == nil {
		add(string(b), "~/.config/ptm/token")
	}
	for _, env := range []string{"PTM_REMOTE_TOKEN", "PTM_TOKEN"} {
		add(getenv(env), "$"+env)
	}
	host := ""
	if u, err := url.Parse(server); err == nil {
		host = u.Hostname()
	}
	if host == "" {
		return out
	}
	for _, rel := range []string{".claude.json", ".gemini/config/mcp_config.json", ".gemini/antigravity/mcp_config.json",
		".codex/config.toml", ".cursor/mcp.json", ".config/ptm/prime-remote"} {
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
	dir := filepath.Join(home, ".config", "ptm")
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

// hookFile is one agent's user-level hooks file.
type hookFile struct {
	agent, dir, path string
	set              func(top []field, cmd func(provider string) string) ([]field, error)
	unset            func(top []field) ([]field, error)
}

func hookFiles(home string) []hookFile {
	agy := hookFile{"", "", "",
		func(top []field, cmd func(string) string) ([]field, error) {
			return setField(top, "ptm-link", agyHooks(cmd("antigravity"))), nil
		},
		func(top []field) ([]field, error) { return setField(top, "ptm-link", nil), nil }}
	files := []hookFile{
		{"Claude Code", filepath.Join(home, ".claude"), filepath.Join(home, ".claude", "settings.json"),
			func(top []field, cmd func(string) string) ([]field, error) {
				return setEventHooks(top, cmd("claude"), claudeEvents)
			},
			func(top []field) ([]field, error) { return setEventHooks(top, "", claudeEvents) }},
		{"Codex", filepath.Join(home, ".codex"), filepath.Join(home, ".codex", "hooks.json"),
			func(top []field, cmd func(string) string) ([]field, error) {
				return setEventHooks(top, cmd("codex"), codexEvents)
			},
			func(top []field) ([]field, error) { return setEventHooks(top, "", codexEvents) }},
	}
	agy.agent, agy.dir, agy.path = "Antigravity", filepath.Join(home, ".gemini"), filepath.Join(home, ".gemini", "config", "hooks.json")
	files = append(files, agy)
	// T3 Code runs Antigravity with --gemini-dir set to a profile of its own, which reads that
	// profile's config/hooks.json and not ~/.gemini's (T3 links only AGENTS.md, GEMINI.md, skills
	// and mcp_config.json into it), so each profile gets the hooks too.
	for _, dir := range t3AntigravityProfiles(home) {
		agy.agent, agy.dir, agy.path = "Antigravity in T3 Code", dir, filepath.Join(dir, "config", "hooks.json")
		files = append(files, agy)
	}
	return files
}

// t3AntigravityProfiles returns T3 Code's Antigravity profile folders: $T3CODE_HOME (or ~/.t3)
// /userdata/providers/antigravity/*.
func t3AntigravityProfiles(home string) []string {
	t3 := os.Getenv("T3CODE_HOME")
	if t3 == "" {
		t3 = filepath.Join(home, ".t3")
	}
	root := filepath.Join(t3, "userdata", "providers", "antigravity")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, filepath.Join(root, e.Name()))
		}
	}
	return out
}

// Event name -> tool matcher ("" for none) of the hooks Claude Code and Codex run.
var (
	claudeEvents = map[string]string{"SessionStart": "", "UserPromptSubmit": "", "PreToolUse": "Edit|Write|MultiEdit|NotebookEdit", "PostToolUse": "", "Stop": "", "StopFailure": ""}
	codexEvents  = map[string]string{"SessionStart": "", "UserPromptSubmit": "", "PreToolUse": "apply_patch|Edit|Write", "PostToolUse": "", "Stop": "", "Interrupt": ""}
)

// hookCommand runs exe's hook for provider if exe is still there. Antigravity needs an answer
// even then.
func hookCommand(exe, provider string) string {
	q := "'" + exe + "'"
	switch provider {
	case "antigravity":
		return "if [ -x " + q + " ]; then " + q + " hook antigravity; else echo '{}'; fi"
	}
	return "if [ -x " + q + " ]; then " + q + " hook " + provider + "; fi"
}

func agyHooks(cmd string) json.RawMessage {
	entry := func(c string) map[string]any { return map[string]any{"type": "command", "command": c, "timeout": 5} }
	return encodeJSON(map[string]any{
		"PreInvocation": []any{entry(cmd)},
		"PreToolUse":    []any{map[string]any{"matcher": "*", "hooks": []any{entry(strings.Replace(cmd, `echo '{}'`, `echo '{"decision":"allow"}'`, 1))}}},
		"Stop":          []any{entry(strings.Replace(cmd, `echo '{}'`, `echo '{"decision":""}'`, 1))},
	})
}

// setEventHooks replaces ptm-link's hooks in a Claude Code or Codex settings object with cmd
// for each event (none if cmd is ""), and leaves every other hook alone.
func setEventHooks(top []field, cmd string, events map[string]string) ([]field, error) {
	hooks, err := parseObject(getField(top, "hooks"))
	if err != nil {
		return nil, fmt.Errorf("hooks: %w", err)
	}
	for _, event := range slices.Sorted(maps.Keys(events)) {
		var groups []json.RawMessage
		if raw := getField(hooks, event); raw != nil {
			if err := json.Unmarshal(raw, &groups); err != nil {
				return nil, fmt.Errorf("hooks.%s: %w", event, err)
			}
		}
		var kept []json.RawMessage
		for _, g := range groups {
			g, err := withoutOurs(g)
			if err != nil {
				return nil, fmt.Errorf("hooks.%s: %w", event, err)
			}
			if g != nil {
				kept = append(kept, g)
			}
		}
		if cmd != "" {
			g := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd, "timeout": 5}}}
			if m := events[event]; m != "" {
				g["matcher"] = m
			}
			kept = append(kept, encodeJSON(g))
		}
		var raw json.RawMessage
		if len(kept) > 0 {
			raw = encodeJSON(kept)
		}
		hooks = setField(hooks, event, raw)
	}
	var raw json.RawMessage
	if len(hooks) > 0 {
		raw = encodeObject(hooks)
	}
	return setField(top, "hooks", raw), nil
}

// withoutOurs returns a group of hooks without ptm-link's: nil if it held nothing else, and the
// user's own text otherwise.
func withoutOurs(group json.RawMessage) (json.RawMessage, error) {
	g, err := parseObject(group)
	if err != nil {
		return nil, err
	}
	var list, rest []json.RawMessage
	if json.Unmarshal(getField(g, "hooks"), &list) != nil {
		return group, nil // not a list: not ours
	}
	for _, h := range list {
		if !isOurs(h) {
			rest = append(rest, h)
		}
	}
	switch {
	case len(rest) == len(list):
		return group, nil
	case len(rest) == 0:
		return nil, nil
	}
	return encodeObject(setField(g, "hooks", encodeJSON(rest))), nil
}

func isOurs(hook json.RawMessage) bool {
	var h struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(hook, &h)
	return strings.Contains(h.Command, "ptm-link") && strings.Contains(h.Command, " hook ")
}

// encodeJSON is json.Marshal without its escaping of &, < and >, which are common in commands.
func encodeJSON(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSpace(b.Bytes())
}

// InstallHooks gives every agent installed on this computer the hooks that call exe. It
// returns the agents it set up.
func InstallHooks(home, exe string) ([]string, error) {
	if strings.ContainsAny(exe, "'\n") {
		return nil, fmt.Errorf("cannot write the path %q into a hook", exe)
	}
	var done []string
	for _, f := range hookFiles(home) {
		if _, err := os.Stat(f.dir); err != nil {
			continue // not installed
		}
		if err := editObject(f.path, func(top []field) ([]field, error) {
			return f.set(top, func(p string) string { return hookCommand(exe, p) })
		}); err != nil {
			return done, fmt.Errorf("%s hooks in %s: %w", f.agent, f.path, err)
		}
		if !slices.Contains(done, f.agent) {
			done = append(done, f.agent)
		}
	}
	return done, nil
}

// RemoveHooks takes ptm-link's hooks out of every agent's settings.
func RemoveHooks(home string) error {
	var errs []error
	for _, f := range hookFiles(home) {
		if _, err := os.Stat(f.path); err != nil {
			continue
		}
		if err := editObject(f.path, f.unset); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.path, err))
		}
	}
	return errors.Join(errs...)
}

// field is one member of a JSON object. Objects are kept as ordered lists so that a user's
// settings file keeps its order.
type field struct {
	key string
	val json.RawMessage
}

func parseObject(raw json.RawMessage) ([]field, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var out []field
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = setField(out, t.(string), v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return out, nil
}

func encodeObject(fields []field) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(encodeJSON(f.key))
		b.WriteByte(':')
		b.Write(f.val)
	}
	b.WriteByte('}')
	return b.Bytes()
}

func getField(fields []field, key string) json.RawMessage {
	for _, f := range fields {
		if f.key == key {
			return f.val
		}
	}
	return nil
}

// setField sets key, in place if it is there; a nil val removes it.
func setField(fields []field, key string, val json.RawMessage) []field {
	for i, f := range fields {
		if f.key == key {
			if val == nil {
				return append(fields[:i:i], fields[i+1:]...)
			}
			fields[i].val = val
			return fields
		}
	}
	if val == nil {
		return fields
	}
	return append(fields, field{key, val})
}

// linkTarget follows path while it is a symbolic link (into a dotfiles folder, say) to the file
// to write, which need not exist yet.
func linkTarget(path string) (string, error) {
	for range 40 {
		to, err := os.Readlink(path)
		if err != nil {
			return path, nil // not a link, or nothing there
		}
		if !filepath.IsAbs(to) {
			// The folder may itself be a link, which ".." must start from.
			dir, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				return "", err
			}
			to = filepath.Join(dir, to)
		}
		path = to
	}
	return "", fmt.Errorf("too many symbolic links at %s", path)
}

// editObject rewrites a JSON settings file, through a symbolic link if it is one. The first
// time, it keeps the original next to path.
func editObject(path string, edit func([]field) ([]field, error)) error {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	top, err := parseObject(old)
	if err != nil {
		return err
	}
	if top, err = edit(top); err != nil {
		return err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, encodeObject(top), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	if bytes.Equal(out.Bytes(), old) {
		return nil
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
		if backup := path + ".before-ptm-link"; !exists(backup) {
			if err := os.WriteFile(backup, old, mode); err != nil {
				return err
			}
		}
	}
	target, err := linkTarget(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	tmp := target + ".ptm-link-tmp"
	if err := os.WriteFile(tmp, out.Bytes(), mode); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
