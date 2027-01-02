package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// RepairOptions configures idempotent ptm MCP configuration across installed harnesses.
type RepairOptions struct {
	Home      string
	Server    string // base URL, e.g. https://music-pi.tail27c277.ts.net:8443
	Token     string
	Dir       string // optional project directory for Claude Code scope warnings
	Harnesses []string
	LookPath  func(string) (string, error)
}

// RepairResult reports what Repair did for one harness. It never includes tokens or headers.
type RepairResult struct {
	Harness      string `json:"harness"`
	Name         string `json:"name"`
	Config       string `json:"config,omitempty"`
	Action       string `json:"action"` // configured, repaired, unchanged, error
	BeforeStatus string `json:"before_status"`
	AfterStatus  string `json:"after_status"`
	Detail       string `json:"detail,omitempty"`
	Error        string `json:"error,omitempty"`
}

// Repair configures or repairs the ptm HTTP MCP entry for installed harnesses (excluding T3
// Code, which inherits provider configs). Existing servers, comments, and symlinks are
// preserved, and edited files are locked to mode 0600.
func Repair(opts RepairOptions) ([]RepairResult, error) {
	base := strings.TrimRight(strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(opts.Server), "/"), "/mcp"), "/")
	if base == "" {
		return nil, errors.New("server URL is required")
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		return nil, errors.New("API token is required")
	}
	mcpURL := base + "/mcp"
	allow := map[string]bool{}
	for _, h := range opts.Harnesses {
		if id := strings.ToLower(strings.TrimSpace(h)); id != "" {
			allow[id] = true
		}
	}

	beforeList := Scan(ScanOptions{Home: opts.Home, Server: base, Dir: opts.Dir, LookPath: opts.LookPath})
	var results []RepairResult
	var errs []error

	for _, before := range beforeList {
		if !before.Installed || before.Harness == T3.ID {
			continue
		}
		if len(allow) > 0 && !allow[before.Harness] {
			continue
		}
		res := RepairResult{
			Harness:      before.Harness,
			Name:         before.Name,
			Config:       before.Config,
			BeforeStatus: before.Status,
		}
		changed, err := repairOne(opts, before.Harness, mcpURL, token)
		if err != nil {
			res.Action = "error"
			res.AfterStatus = before.Status
			res.Error = err.Error()
			errs = append(errs, fmt.Errorf("%s: %w", before.Name, err))
			results = append(results, res)
			continue
		}
		afterList := Scan(ScanOptions{Home: opts.Home, Server: base, Dir: opts.Dir, LookPath: opts.LookPath})
		after := before
		for _, a := range afterList {
			if a.Harness == before.Harness {
				after = a
				break
			}
		}
		res.Config = after.Config
		res.AfterStatus = after.Status
		res.Detail = after.Detail
		switch {
		case before.Status == MCPMissing && after.Status == MCPOK:
			res.Action = "configured"
		case before.Status != MCPOK || before.Detail != after.Detail || changed:
			res.Action = "repaired"
		default:
			res.Action = "unchanged"
		}
		if before.Harness == Claude.ID && opts.Dir != "" && after.Status != MCPOK {
			res.Detail = joinDetail(res.Detail, "user scope configured, but "+after.Config+" overrides or disables it for this directory")
		}
		results = append(results, res)
	}
	return results, errors.Join(errs...)
}

func repairOne(opts RepairOptions, harnessID, mcpURL, token string) (bool, error) {
	switch harnessID {
	case Claude.ID:
		path := filepath.Join(opts.Home, Claude.mcp[0])
		entry := EncodeJSON(map[string]any{
			"type":    "http",
			"url":     mcpURL,
			"headers": map[string]string{"Authorization": "Bearer " + token},
		})
		return editMCPServerJSON(path, entry)

	case Cursor.ID:
		path := filepath.Join(opts.Home, Cursor.mcp[0])
		entry := EncodeJSON(map[string]any{
			"url":     mcpURL,
			"headers": map[string]string{"Authorization": "Bearer " + token},
		})
		return editMCPServerJSON(path, entry)

	case Antigravity.ID:
		basePath := filepath.Join(opts.Home, Antigravity.mcp[0])
		entry := EncodeJSON(map[string]any{
			"serverUrl": mcpURL,
			"headers":   map[string]string{"Authorization": "Bearer " + token},
		})
		changed, err := editMCPServerJSON(basePath, entry)
		if err != nil {
			return changed, err
		}
		baseInfo, baseErr := os.Stat(basePath)
		for _, profile := range T3AntigravityProfiles(opts.Home) {
			profPath := filepath.Join(profile, "config", "mcp_config.json")
			profInfo, profErr := os.Stat(profPath)
			if profErr != nil {
				if _, lerr := os.Lstat(profPath); lerr == nil {
					_ = os.Remove(profPath)
				}
				if err := os.MkdirAll(filepath.Dir(profPath), 0o700); err != nil {
					return changed, err
				}
				if err := os.Symlink(basePath, profPath); err != nil {
					return changed, err
				}
				changed = true
				continue
			}
			if baseErr == nil && os.SameFile(baseInfo, profInfo) {
				continue
			}
			pChanged, err := editMCPServerJSON(profPath, entry)
			if err != nil {
				return changed, err
			}
			changed = changed || pChanged
		}
		return changed, nil

	case Codex.ID:
		path := filepath.Join(opts.Home, Codex.mcp[0])
		before, _ := os.ReadFile(path)
		if err := EditCodexMCP(path, "ptm", mcpURL, token); err != nil {
			return false, err
		}
		after, _ := os.ReadFile(path)
		return !bytes.Equal(before, after), nil
	}
	return false, fmt.Errorf("unsupported harness %q", harnessID)
}

func editMCPServerJSON(path string, entry json.RawMessage) (bool, error) {
	before, _ := os.ReadFile(path)
	err := EditJSONMode(path, 0o600, func(top Object) (Object, error) {
		servers, err := ParseObject(top.Get("mcpServers"))
		if err != nil {
			return nil, fmt.Errorf("mcpServers: %w", err)
		}
		servers = servers.Set("ptm", entry)
		return top.Set("mcpServers", servers.Encode()), nil
	})
	if err != nil {
		return false, err
	}
	after, _ := os.ReadFile(path)
	return !bytes.Equal(before, after), nil
}

// Probe status values.
const (
	ProbeOK            = "ok"
	ProbeAuthFailed    = "auth_failed"
	ProbeUnreachable   = "unreachable"
	ProbeProtocolError = "protocol_error"
	ProbeSkipped       = "skipped"
)

// ProbeResult describes a live MCP initialize handshake. It never contains secrets.
type ProbeResult struct {
	Status     string `json:"status"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

// HarnessProbe pairs a harness status with its live MCP handshake result.
type HarnessProbe struct {
	Harness string      `json:"harness"`
	Name    string      `json:"name"`
	URL     string      `json:"url,omitempty"`
	Probe   ProbeResult `json:"probe"`
}

// ProbeEndpoint sends a minimal MCP initialize request to mcpURL using token and classifies
// whether the endpoint is reachable, authenticated, and speaking MCP Streamable HTTP.
func ProbeEndpoint(ctx context.Context, mcpURL, token string) ProbeResult {
	if strings.TrimSpace(mcpURL) == "" {
		return ProbeResult{Status: ProbeSkipped, Detail: "no MCP URL configured"}
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"ptm-link-doctor","version":"1"}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, mcpURL, strings.NewReader(body))
	if err != nil {
		return ProbeResult{Status: ProbeProtocolError, Detail: "invalid MCP URL"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return ProbeResult{Status: ProbeUnreachable, Detail: "could not reach MCP endpoint"}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return ProbeResult{Status: ProbeAuthFailed, HTTPStatus: resp.StatusCode, Detail: fmt.Sprintf("HTTP %d: token rejected", resp.StatusCode)}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return ProbeResult{Status: ProbeProtocolError, HTTPStatus: resp.StatusCode, Detail: fmt.Sprintf("HTTP %d from MCP endpoint", resp.StatusCode)}
	}
	payload := extractMCPJSONPayload(raw)
	if len(payload) == 0 {
		return ProbeResult{Status: ProbeProtocolError, HTTPStatus: resp.StatusCode, Detail: "response is not valid MCP JSON"}
	}
	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		Result  json.RawMessage `json:"result"`
		Error   *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(payload, &rpc); err != nil || (rpc.JSONRPC == "" && len(rpc.Result) == 0 && rpc.Error == nil) {
		return ProbeResult{Status: ProbeProtocolError, HTTPStatus: resp.StatusCode, Detail: "response is not valid JSON-RPC"}
	}
	if rpc.Error != nil && len(rpc.Result) == 0 {
		return ProbeResult{Status: ProbeProtocolError, HTTPStatus: resp.StatusCode, Detail: "MCP initialize error"}
	}
	return ProbeResult{Status: ProbeOK, HTTPStatus: resp.StatusCode}
}

func extractMCPJSONPayload(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '{' {
		return trimmed
	}
	for _, line := range strings.Split(string(trimmed), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if strings.HasPrefix(data, "{") {
				return []byte(data)
			}
		}
	}
	return nil
}

// ProbeHarnesses checks live MCP connectivity and auth for each installed harness whose config
// currently classifies as ok. Tokens are read strictly in-process and never returned.
func ProbeHarnesses(ctx context.Context, opts ScanOptions, fallbackToken string) []HarnessProbe {
	statuses := Scan(opts)
	var out []HarnessProbe
	for _, st := range statuses {
		if !st.Installed || st.Status != MCPOK {
			continue
		}
		mcpURL, tok := harnessEntryAuth(opts, st)
		if mcpURL == "" {
			mcpURL = st.URL
		}
		if tok == "" {
			tok = fallbackToken
		}
		out = append(out, HarnessProbe{
			Harness: st.Harness,
			Name:    st.Name,
			URL:     safeURL(mcpURL),
			Probe:   ProbeEndpoint(ctx, mcpURL, tok),
		})
	}
	return out
}

func harnessEntryAuth(opts ScanOptions, st Status) (mcpURL, token string) {
	path := expandTilde(opts.Home, st.Config)
	if st.Harness == Codex.ID {
		return codexServerAuth(path, "ptm")
	}
	b, err := readLimited(path, 64<<20)
	if err != nil {
		return "", ""
	}
	type authServer struct {
		URL       string            `json:"url"`
		ServerURL string            `json:"serverUrl"`
		HTTPURL   string            `json:"httpUrl"`
		Headers   map[string]string `json:"headers"`
	}
	var doc struct {
		MCPServers map[string]authServer `json:"mcpServers"`
		Projects   map[string]struct {
			MCPServers map[string]authServer `json:"mcpServers"`
		} `json:"projects"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return "", ""
	}
	pick := func(m map[string]authServer) (string, string, bool) {
		if s, ok := m["ptm"]; ok {
			return firstURL(s.URL, s.ServerURL, s.HTTPURL), headerBearer(s.Headers), true
		}
		names := slices.Sorted(func(yield func(string) bool) {
			for k := range m {
				if !yield(k) {
					return
				}
			}
		})
		for _, k := range names {
			u := firstURL(m[k].URL, m[k].ServerURL, m[k].HTTPURL)
			if opts.Server != "" && u != "" && sameServer(u, opts.Server) {
				return u, headerBearer(m[k].Headers), true
			}
		}
		return "", "", false
	}
	if st.Harness == Claude.ID && opts.Dir != "" {
		if u, tok, ok := pick(doc.Projects[opts.Dir].MCPServers); ok {
			return u, tok
		}
	}
	u, tok, _ := pick(doc.MCPServers)
	return u, tok
}

func expandTilde(home, p string) string {
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, strings.TrimPrefix(p, "~/"))
	}
	return p
}

func firstURL(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func headerBearer(headers map[string]string) string {
	for k, v := range headers {
		if strings.EqualFold(k, "Authorization") {
			return extractBearer(v)
		}
	}
	return ""
}

func extractBearer(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > 7 && strings.EqualFold(v[:7], "Bearer ") {
		return strings.TrimSpace(v[7:])
	}
	return ""
}
