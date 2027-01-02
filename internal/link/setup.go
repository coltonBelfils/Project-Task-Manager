package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ptm/internal/harness"
)

// What `ptm-link setup` does besides starting the service: check the user's API token, and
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

// hookFile is one agent's user-level hooks file.
type hookFile struct {
	id, agent, dir, path string
	set                  func(top harness.Object, cmd func(provider string) string) (harness.Object, error)
	unset                func(top harness.Object) (harness.Object, error)
}

func hookFiles(home string) []hookFile {
	event := func(h harness.Harness, events map[string]string) hookFile {
		return hookFile{h.ID, h.Name, h.Dir(home), h.HooksFile(home),
			func(top harness.Object, cmd func(string) string) (harness.Object, error) {
				return setEventHooks(top, cmd(h.ID), events)
			},
			func(top harness.Object) (harness.Object, error) { return setEventHooks(top, "", events) }}
	}
	agy := func(name, dir, path string) hookFile {
		return hookFile{harness.Antigravity.ID, name, dir, path,
			func(top harness.Object, cmd func(string) string) (harness.Object, error) {
				return top.Set("ptm-link", agyHooks(cmd(harness.Antigravity.ID))), nil
			},
			func(top harness.Object) (harness.Object, error) { return top.Set("ptm-link", nil), nil }}
	}
	files := []hookFile{event(harness.Claude, claudeEvents), event(harness.Codex, codexEvents),
		agy(harness.Antigravity.Name, harness.Antigravity.Dir(home), harness.Antigravity.HooksFile(home))}
	// T3 Code runs Antigravity with --gemini-dir set to a profile of its own, which reads that
	// profile's config/hooks.json and not ~/.gemini's (T3 links only AGENTS.md, GEMINI.md, skills
	// and mcp_config.json into it), so each profile gets the hooks too.
	for _, dir := range harness.T3AntigravityProfiles(home) {
		files = append(files, agy("Antigravity in T3 Code", dir, filepath.Join(dir, "config", "hooks.json")))
	}
	return files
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
	return harness.EncodeJSON(map[string]any{
		"PreInvocation": []any{entry(cmd)},
		"PreToolUse":    []any{map[string]any{"matcher": "*", "hooks": []any{entry(strings.Replace(cmd, `echo '{}'`, `echo '{"decision":"allow"}'`, 1))}}},
		"Stop":          []any{entry(strings.Replace(cmd, `echo '{}'`, `echo '{"decision":""}'`, 1))},
	})
}

// setEventHooks replaces ptm-link's hooks in a Claude Code or Codex settings object with cmd
// for each event (none if cmd is ""), and leaves every other hook alone.
func setEventHooks(top harness.Object, cmd string, events map[string]string) (harness.Object, error) {
	hooks, err := harness.ParseObject(top.Get("hooks"))
	if err != nil {
		return nil, fmt.Errorf("hooks: %w", err)
	}
	for _, event := range slices.Sorted(maps.Keys(events)) {
		var groups []json.RawMessage
		if raw := hooks.Get(event); raw != nil {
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
			kept = append(kept, harness.EncodeJSON(g))
		}
		var raw json.RawMessage
		if len(kept) > 0 {
			raw = harness.EncodeJSON(kept)
		}
		hooks = hooks.Set(event, raw)
	}
	var raw json.RawMessage
	if len(hooks) > 0 {
		raw = hooks.Encode()
	}
	return top.Set("hooks", raw), nil
}

// withoutOurs returns a group of hooks without ptm-link's: nil if it held nothing else, and the
// user's own text otherwise.
func withoutOurs(group json.RawMessage) (json.RawMessage, error) {
	g, err := harness.ParseObject(group)
	if err != nil {
		return nil, err
	}
	var list, rest []json.RawMessage
	if json.Unmarshal(g.Get("hooks"), &list) != nil {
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
	return g.Set("hooks", harness.EncodeJSON(rest)).Encode(), nil
}

func isOurs(hook json.RawMessage) bool {
	var h struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(hook, &h)
	return strings.Contains(h.Command, "ptm-link") && strings.Contains(h.Command, " hook ")
}

// InstallHooks gives every agent installed on this computer the hooks that call exe. It
// returns the agents it set up.
func InstallHooks(home, exe string) ([]string, error) {
	return InstallHooksFor(home, exe, nil)
}

// InstallHooksFor gives installed agents matching only (or all installed agents when only is
// empty) the hooks that call exe. "antigravity" covers both standalone Antigravity and T3 Code
// Antigravity profiles.
func InstallHooksFor(home, exe string, only []string) ([]string, error) {
	if strings.ContainsAny(exe, "'\n") {
		return nil, fmt.Errorf("cannot write the path %q into a hook", exe)
	}
	allow := map[string]bool{}
	for _, id := range only {
		if id = strings.ToLower(strings.TrimSpace(id)); id != "" {
			allow[id] = true
		}
	}
	var done []string
	for _, f := range hookFiles(home) {
		if len(allow) > 0 && !allow[f.id] {
			continue
		}
		if _, err := os.Stat(f.dir); err != nil {
			continue // not installed
		}
		if err := harness.EditJSON(f.path, func(top harness.Object) (harness.Object, error) {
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
		if err := harness.EditJSON(f.path, f.unset); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.path, err))
		}
	}
	return errors.Join(errs...)
}
