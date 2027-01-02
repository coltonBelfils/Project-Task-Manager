// Package harness knows the programs that run agents on a computer (Claude Code, Antigravity,
// Codex, Cursor, T3 Code): where each keeps its settings, how to edit those without disturbing
// what the user wrote, and whether its ptm MCP server is set up.
package harness

import (
	"os"
	"path/filepath"

	"ptm/internal/config"
)

// Harness is one program and where it keeps its settings, relative to the home folder.
type Harness struct {
	ID, Name string
	bins     []string // its program, by any of these names
	dir      string   // its settings folder
	hooks    string   // the user's hooks file, "" if ptm-link sets none there
	mcp      []string // files with its MCP servers, the current place first
}

var (
	Claude      = Harness{"claude", "Claude Code", []string{"claude"}, ".claude", ".claude/settings.json", []string{".claude.json"}}
	Antigravity = Harness{"antigravity", "Antigravity", []string{"agy", "antigravity"}, ".gemini", ".gemini/config/hooks.json",
		[]string{".gemini/config/mcp_config.json", ".gemini/antigravity/mcp_config.json"}}
	Codex  = Harness{"codex", "Codex", []string{"codex"}, ".codex", ".codex/hooks.json", []string{".codex/config.toml"}}
	Cursor = Harness{"cursor", "Cursor", []string{"cursor-agent", "cursor"}, ".cursor", "", []string{".cursor/mcp.json"}}
	// T3 Code's agents use each provider's own MCP settings. $T3CODE_HOME moves its folder.
	T3 = Harness{"t3", "T3 Code", []string{"t3"}, ".t3", "", nil}
)

// all is every known harness, in the order they are reported.
var all = []Harness{Claude, Antigravity, Codex, Cursor, T3}

// Dir is the harness's settings folder.
func (h Harness) Dir(home string) string {
	if h.ID == T3.ID {
		return config.T3CodeHome(home)
	}
	return filepath.Join(home, h.dir)
}

// HooksFile is the user's hooks file.
func (h Harness) HooksFile(home string) string { return filepath.Join(home, h.hooks) }

func (h Harness) installed(home string) bool {
	if exists(h.Dir(home)) {
		return true
	}
	if h.ID == Claude.ID && exists(filepath.Join(home, h.mcp[0])) {
		return true
	}
	return h.ID == Antigravity.ID && len(T3AntigravityProfiles(home)) > 0
}

func mcpFiles() []string {
	var out []string
	for _, h := range all {
		out = append(out, h.mcp...)
	}
	return out
}

// PrivatePaths are the files and folders that may hold a harness's credentials.
func PrivatePaths(home string) []string {
	out := []string{filepath.Join(home, T3.dir)} // also when $T3CODE_HOME names another
	for _, h := range all {
		out = append(out, h.Dir(home))
	}
	return append(out, filepath.Join(home, Claude.mcp[0])) // the only MCP file outside its folder
}

// T3Settings is the settings.json of the T3 Code whose folder is t3Home.
func T3Settings(t3Home string) string { return filepath.Join(t3Home, "userdata", "settings.json") }

// T3AntigravityProfiles lists the folders T3 Code gives Antigravity as its ~/.gemini.
func T3AntigravityProfiles(home string) []string {
	root := filepath.Join(T3.Dir(home), "userdata", "providers", "antigravity")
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

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
