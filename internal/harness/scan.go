package harness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The harness scanner: which agent harnesses are on this computer, and is each one's ptm MCP
// server set up and pointing at the canonical server? It only reads files and never reports
// a header, token or URL query, so its result is safe to print or send to the server.

// Status values of a harness's ptm MCP entry.
const (
	MCPOK           = "ok"            // an HTTP entry for the canonical server
	MCPMissing      = "missing"       // installed, but no ptm entry
	MCPDisabled     = "disabled"      // a ptm entry that is turned off
	MCPStaleURL     = "stale_url"     // an HTTP entry for another server
	MCPLocalStdio   = "local_stdio"   // runs a local ptm command, with its own database
	MCPInherited    = "inherited"     // T3 Code: its agents use each provider's own config
	MCPNotInstalled = "not_installed" // neither the program nor its config folder exists
)

// Status is what the scanner found for one harness.
type Status struct {
	Harness   string `json:"harness"` // claude, antigravity, codex, cursor, t3
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Binary    string `json:"binary,omitempty"`
	Config    string `json:"config,omitempty"` // the file the entry is in (or would be), ~/-relative
	Status    string `json:"status"`
	URL       string `json:"url,omitempty"` // scheme, host and path only
	Command   string `json:"command,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// ScanOptions holds what Scan needs. Home is required; the rest may be empty.
type ScanOptions struct {
	Home     string
	Server   string // the canonical ptm server, e.g. https://pi:8443
	Dir      string // a project directory, for Claude Code's project and local scopes
	LookPath func(string) (string, error)
}

// mcpEntry is one MCP server entry, reduced to what the classification needs.
type mcpEntry struct {
	url, command string
	disabled     bool
}

// scanners find a harness's ptm entry, and say which file it is in or would be.
var scanners = map[string]func(s ScanOptions) (entry *mcpEntry, config, detail string){
	Claude.ID:      scanClaude,
	Antigravity.ID: scanAntigravity,
	Codex.ID:       scanCodex,
	Cursor.ID:      scanJSONFiles(Cursor),
}

// Scan reports every known harness, installed or not, in a fixed order.
func Scan(s ScanOptions) []Status {
	out := make([]Status, 0, len(all))
	for _, h := range all {
		st := Status{Harness: h.ID, Name: h.Name}
		if s.LookPath != nil {
			for _, b := range h.bins {
				if p, err := s.LookPath(b); err == nil && p != "" {
					st.Binary = p
					break
				}
			}
		}
		st.Installed = st.Binary != "" || h.installed(s.Home)
		scan := scanners[h.ID]
		switch {
		case !st.Installed:
			st.Status = MCPNotInstalled
		case scan == nil: // T3 Code
			st.Status = MCPInherited
			st.Detail = "T3 Code agents use each provider's own MCP config (see Claude Code, Codex, Antigravity, Cursor)"
		default:
			entry, config, detail := scan(s)
			st.Config, st.Detail = config, detail
			classify(&st, entry, s.Server)
		}
		out = append(out, st)
	}
	return out
}

func classify(st *Status, e *mcpEntry, server string) {
	switch {
	case e == nil:
		st.Status = MCPMissing
		return
	case e.url != "":
		st.URL = safeURL(e.url)
	case e.command != "":
		st.Command = filepath.Base(e.command)
	}
	switch {
	case e.disabled:
		st.Status = MCPDisabled
	case e.url != "":
		if server == "" || sameServer(e.url, server) {
			st.Status = MCPOK
		} else {
			st.Status = MCPStaleURL
			st.Detail = joinDetail(st.Detail, "the server is "+safeURL(server))
		}
	case e.command != "":
		st.Status = MCPLocalStdio
	default:
		st.Status = MCPMissing
		st.Detail = joinDetail(st.Detail, "the ptm entry has neither a url nor a command")
	}
}

func joinDetail(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// safeURL keeps only the scheme, host and path of u.
func safeURL(u string) string {
	p, err := url.Parse(strings.TrimSpace(u))
	if err != nil || p.Host == "" {
		return "(not a URL)"
	}
	return (&url.URL{Scheme: p.Scheme, Host: p.Host, Path: p.Path}).String()
}

// sameServer reports whether the MCP URL is on the canonical server: same scheme and host
// (with default ports filled in), and the server's path, if any, as its prefix.
func sameServer(mcpURL, server string) bool {
	a, err1 := url.Parse(strings.TrimSpace(mcpURL))
	b, err2 := url.Parse(strings.TrimSpace(server))
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(hostPort(a), hostPort(b)) &&
		strings.HasPrefix(strings.TrimRight(a.Path, "/")+"/", strings.TrimRight(b.Path, "/")+"/")
}

func hostPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return u.Hostname() + ":" + port
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u.Hostname() + ":443"
	case "http":
		return u.Hostname() + ":80"
	}
	return u.Hostname()
}

func tildePath(home, path string) string {
	if rel, err := filepath.Rel(home, path); err == nil && !strings.HasPrefix(rel, "..") {
		return "~/" + filepath.ToSlash(rel)
	}
	return path
}

// jsonServer is an MCP entry as the JSON configs write it. Harnesses differ in the URL key.
type jsonServer struct {
	Type      string `json:"type"`
	URL       string `json:"url"`
	ServerURL string `json:"serverUrl"`
	HTTPURL   string `json:"httpUrl"`
	Command   string `json:"command"`
	Disabled  bool   `json:"disabled"`
	Enabled   *bool  `json:"enabled"`
}

func (j jsonServer) entry() *mcpEntry {
	e := &mcpEntry{command: j.Command, disabled: j.Disabled || (j.Enabled != nil && !*j.Enabled)}
	for _, u := range []string{j.URL, j.ServerURL, j.HTTPURL} {
		if u != "" {
			e.url = u
			break
		}
	}
	return e
}

// pickPTM finds the ptm entry among servers: the one named ptm, else one whose URL is on the
// canonical server under another name.
func pickPTM(servers map[string]jsonServer, server string) (*mcpEntry, string) {
	if j, ok := servers["ptm"]; ok {
		return j.entry(), "ptm"
	}
	names := slices.Sorted(func(yield func(string) bool) {
		for k := range servers {
			if !yield(k) {
				return
			}
		}
	})
	for _, name := range names {
		if e := servers[name].entry(); server != "" && e.url != "" && sameServer(e.url, server) {
			return e, name
		}
	}
	return nil, ""
}

// readMCPServers reads the mcpServers object of a JSON file. ok is false if the file is
// missing or unreadable; the detail says which.
func readMCPServers(path string) (servers map[string]jsonServer, detail string, ok bool) {
	b, err := readLimited(path, 16<<20)
	if err != nil {
		return nil, "", false
	}
	var doc struct {
		MCPServers map[string]jsonServer `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, "cannot parse " + filepath.Base(path), true
	}
	return doc.MCPServers, "", true
}

// scanClaude follows Claude Code's precedence: the local scope (this project in
// ~/.claude.json), then the project's .mcp.json (unless the user turned it off), then the
// user scope.
func scanClaude(s ScanOptions) (*mcpEntry, string, string) {
	path := filepath.Join(s.Home, Claude.mcp[0])
	b, _ := readLimited(path, 64<<20)
	var doc struct {
		MCPServers map[string]jsonServer `json:"mcpServers"`
		Projects   map[string]struct {
			MCPServers              map[string]jsonServer `json:"mcpServers"`
			DisabledMCPServers      []string              `json:"disabledMcpServers"`
			DisabledMCPJSONServers  []string              `json:"disabledMcpjsonServers"`
			EnabledMCPJSONServers   []string              `json:"enabledMcpjsonServers"`
			EnableAllProjectServers bool                  `json:"enableAllProjectMcpServers"`
		} `json:"projects"`
	}
	detail := ""
	if len(b) > 0 && json.Unmarshal(b, &doc) != nil {
		detail = "cannot parse .claude.json"
	}
	if s.Dir != "" {
		proj := doc.Projects[s.Dir]
		if e, name := pickPTM(proj.MCPServers, s.Server); e != nil {
			e.disabled = e.disabled || slices.Contains(proj.DisabledMCPServers, name)
			return e, tildePath(s.Home, path), joinDetail(detail, "local scope for "+s.Dir)
		}
		mcpJSON := filepath.Join(s.Dir, ".mcp.json")
		if servers, d, ok := readMCPServers(mcpJSON); ok {
			if e, name := pickPTM(servers, s.Server); e != nil {
				e.disabled = e.disabled || slices.Contains(proj.DisabledMCPJSONServers, name) ||
					slices.Contains(proj.DisabledMCPServers, name)
				return e, tildePath(s.Home, mcpJSON), joinDetail(detail, joinDetail(d, "project scope"))
			}
		}
		if e, name := pickPTM(doc.MCPServers, s.Server); e != nil {
			e.disabled = e.disabled || slices.Contains(proj.DisabledMCPServers, name)
			return e, tildePath(s.Home, path), joinDetail(detail, "user scope")
		}
		return nil, tildePath(s.Home, path), detail
	}
	e, _ := pickPTM(doc.MCPServers, s.Server)
	if e != nil {
		detail = joinDetail(detail, "user scope")
	}
	return e, tildePath(s.Home, path), detail
}

func scanAntigravity(s ScanOptions) (*mcpEntry, string, string) {
	entry, cfg, detail := scanJSONFiles(Antigravity)(s)
	if msg := t3AntigravityProfileIssue(s.Home, s.Server); msg != "" {
		detail = joinDetail(detail, msg)
	}
	return entry, cfg, detail
}

// t3AntigravityProfileIssue checks whether every T3 Code Antigravity profile's
// config/mcp_config.json matches ~/.gemini/config/mcp_config.json (typically via symlink) or
// holds an up-to-date ptm entry for server.
func t3AntigravityProfileIssue(home, server string) string {
	profiles := T3AntigravityProfiles(home)
	if len(profiles) == 0 {
		return ""
	}
	baseInfo, baseErr := os.Stat(filepath.Join(home, Antigravity.mcp[0]))
	var outOfSync []string
	for _, profile := range profiles {
		profPath := filepath.Join(profile, "config", "mcp_config.json")
		profInfo, profErr := os.Stat(profPath)
		if profErr != nil {
			outOfSync = append(outOfSync, filepath.Base(profile))
			continue
		}
		if baseErr == nil && os.SameFile(baseInfo, profInfo) {
			continue
		}
		servers, pDetail, ok := readMCPServers(profPath)
		if !ok || pDetail != "" {
			outOfSync = append(outOfSync, filepath.Base(profile))
			continue
		}
		e, _ := pickPTM(servers, server)
		if e == nil || e.disabled || e.url == "" || (server != "" && !sameServer(e.url, server)) {
			outOfSync = append(outOfSync, filepath.Base(profile))
		}
	}
	if len(outOfSync) == 0 {
		return ""
	}
	if len(outOfSync) == 1 {
		return "T3 Antigravity profile " + outOfSync[0] + " mcp_config.json is missing or out of sync"
	}
	return "T3 Antigravity profiles (" + strings.Join(outOfSync, ", ") + ") mcp_config.json missing or out of sync"
}

func scanJSONFiles(h Harness) func(ScanOptions) (*mcpEntry, string, string) {
	return func(s ScanOptions) (*mcpEntry, string, string) {
		first := ""
		for _, rel := range h.mcp {
			path := filepath.Join(s.Home, rel)
			servers, detail, ok := readMCPServers(path)
			if !ok {
				continue
			}
			if first == "" {
				first = tildePath(s.Home, path)
			}
			if detail != "" {
				return nil, tildePath(s.Home, path), detail
			}
			if e, _ := pickPTM(servers, s.Server); e != nil {
				return e, tildePath(s.Home, path), ""
			}
		}
		if first == "" {
			first = "~/" + h.mcp[0]
		}
		return nil, first, ""
	}
}

func scanCodex(s ScanOptions) (*mcpEntry, string, string) {
	path := filepath.Join(s.Home, Codex.mcp[0])
	cfg := tildePath(s.Home, path)
	f, err := os.Open(path)
	if err != nil {
		return nil, cfg, ""
	}
	defer f.Close()
	servers := codexServers(io.LimitReader(f, 8<<20))
	e, _ := pickPTM(servers, s.Server)
	return e, cfg, ""
}

// codexServers reads the [mcp_servers.NAME] tables of a Codex config.toml. It is not a TOML
// parser: it knows tables, and string and boolean values on one line, which is all those
// tables use for url, command and enabled.
func codexServers(r io.Reader) map[string]jsonServer {
	servers := map[string]jsonServer{}
	cur := ""
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		if line[0] == '[' {
			cur = ""
			if strings.HasPrefix(line, "[[") {
				continue
			}
			parts := tomlKeyPath(strings.TrimSuffix(strings.TrimPrefix(line, "["), "]"))
			if len(parts) == 2 && parts[0] == "mcp_servers" {
				cur = parts[1]
				if _, ok := servers[cur]; !ok {
					servers[cur] = jsonServer{}
				}
			}
			continue
		}
		if cur == "" {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, val = strings.Trim(strings.TrimSpace(key), `"'`), strings.TrimSpace(val)
		j := servers[cur]
		switch key {
		case "url":
			j.URL = tomlString(val)
		case "command":
			j.Command = tomlString(val)
		case "enabled":
			b := strings.HasPrefix(val, "true")
			j.Enabled = &b
		case "disabled":
			j.Disabled = strings.HasPrefix(val, "true")
		}
		servers[cur] = j
	}
	return servers
}

// tomlKeyPath splits a dotted TOML key, honoring quoted parts.
func tomlKeyPath(s string) []string {
	var parts []string
	var cur bytes.Buffer
	quote := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0 && c == quote:
			quote = 0
		case quote != 0:
			cur.WriteByte(c)
		case c == '"' || c == '\'':
			quote = c
		case c == '.':
			parts = append(parts, strings.TrimSpace(cur.String()))
			cur.Reset()
		case c == ' ' || c == '\t':
		default:
			cur.WriteByte(c)
		}
	}
	return append(parts, strings.TrimSpace(cur.String()))
}

// tomlString reads a basic or literal TOML string at the start of val.
func tomlString(val string) string {
	if val == "" {
		return ""
	}
	q := val[0]
	if q != '"' && q != '\'' {
		return ""
	}
	if end := strings.IndexByte(val[1:], q); end >= 0 {
		return val[1 : 1+end]
	}
	return ""
}

// Format renders installed harnesses as one line each, for ptm-link status.
func Format(list []Status) string {
	var b strings.Builder
	for _, h := range list {
		if !h.Installed {
			continue
		}
		where := h.URL
		if where == "" && h.Command != "" {
			where = "command " + h.Command
		}
		line := fmt.Sprintf("  %-12s %-13s", h.Name, h.Status)
		if h.Config != "" {
			line += " " + h.Config
		}
		if where != "" {
			line += " → " + where
		}
		if h.Detail != "" {
			line += " (" + h.Detail + ")"
		}
		b.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	if b.Len() == 0 {
		return "  no agent harnesses found\n"
	}
	return b.String()
}
