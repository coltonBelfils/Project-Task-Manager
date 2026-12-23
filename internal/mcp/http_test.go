package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func postMCP(t *testing.T, h http.Handler, body string, headers map[string]string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Result()
}

func decodeEnvelope(t *testing.T, resp *http.Response) rpcEnvelope {
	t.Helper()
	defer resp.Body.Close()
	var env rpcEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return env
}

func TestHTTPInitializeAndToolCall(t *testing.T) {
	h := NewServer(newTestStore(t), Options{}).HTTPHandler()

	resp := postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q", ct)
	}
	env := decodeEnvelope(t, resp)
	if env.Error != nil || !strings.Contains(string(env.Result), `"protocolVersion":"2025-06-18"`) {
		t.Fatalf("unexpected initialize reply: %+v %s", env.Error, env.Result)
	}

	resp = postMCP(t, h, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, map[string]string{"MCP-Protocol-Version": "2025-06-18"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", resp.StatusCode)
	}
	if b, _ := io.ReadAll(resp.Body); len(b) != 0 {
		t.Fatalf("notification body = %q, want empty", b)
	}

	resp = postMCP(t, h, `{"jsonrpc":"2.0","id":"c1","method":"tools/call","params":{"name":"ptm_project_create","arguments":{"name":"Remote","key":"REM"}}}`, map[string]string{"MCP-Protocol-Version": "2025-06-18"})
	env = decodeEnvelope(t, resp)
	if string(env.ID) != `"c1"` || env.Error != nil {
		t.Fatalf("tools/call reply: id=%s err=%+v", env.ID, env.Error)
	}
	var res CallToolResult
	if err := json.Unmarshal(env.Result, &res); err != nil || res.IsError {
		t.Fatalf("tool result: %+v (%v)", res, err)
	}
	if !strings.Contains(res.Content[0].Text, "REM") {
		t.Fatalf("tool result missing project key: %s", res.Content[0].Text)
	}
}

func TestHTTPBatchAndClientResponses(t *testing.T) {
	h := NewServer(newTestStore(t), Options{}).HTTPHandler()

	resp := postMCP(t, h, `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/x"},{"jsonrpc":"2.0","id":2,"method":"ping"}]`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("batch status = %d", resp.StatusCode)
	}
	var envs []rpcEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&envs); err != nil {
		t.Fatal(err)
	}
	if len(envs) != 2 || string(envs[0].ID) != "1" || string(envs[1].ID) != "2" {
		t.Fatalf("batch replies = %+v", envs)
	}

	resp = postMCP(t, h, `[{"jsonrpc":"2.0","method":"notifications/x"}]`, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification-only batch status = %d, want 202", resp.StatusCode)
	}

	resp = postMCP(t, h, `{"jsonrpc":"2.0","id":9,"result":{}}`, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("client response status = %d, want 202", resp.StatusCode)
	}
}

func TestHTTPErrors(t *testing.T) {
	h := NewServer(newTestStore(t), Options{}).HTTPHandler()

	cases := []struct {
		name    string
		method  string
		body    string
		headers map[string]string
		status  int
		code    int
	}{
		{"get", http.MethodGet, "", nil, http.StatusMethodNotAllowed, codeInvalidRequest},
		{"delete", http.MethodDelete, "", nil, http.StatusMethodNotAllowed, codeInvalidRequest},
		{"bad json", http.MethodPost, `{nope`, nil, http.StatusBadRequest, codeParseError},
		{"bad batch", http.MethodPost, `[{nope`, nil, http.StatusBadRequest, codeParseError},
		{"empty batch", http.MethodPost, `[]`, nil, http.StatusBadRequest, codeInvalidRequest},
		{"empty", http.MethodPost, `  `, nil, http.StatusBadRequest, codeInvalidRequest},
		{"not jsonrpc", http.MethodPost, `{"id":1,"method":"ping"}`, nil, http.StatusBadRequest, codeInvalidRequest},
		{"unknown method", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"nope"}`, nil, http.StatusOK, codeMethodNotFound},
		{"bad protocol version", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"MCP-Protocol-Version": "1999-01-01"}, http.StatusBadRequest, codeInvalidRequest},
		{"bad content type", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"Content-Type": "text/plain"}, http.StatusUnsupportedMediaType, codeInvalidRequest},
		{"too large", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", MaxHTTPBodyBytes) + `"}}`, nil, http.StatusRequestEntityTooLarge, codeInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/mcp", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.status, rec.Body.String())
			}
			var env rpcEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode: %v (%s)", err, rec.Body.String())
			}
			if env.Error == nil || env.Error.Code != tc.code {
				t.Fatalf("error = %+v, want code %d", env.Error, tc.code)
			}
			if tc.status == http.StatusMethodNotAllowed && rec.Header().Get("Allow") != http.MethodPost {
				t.Fatalf("Allow header = %q", rec.Header().Get("Allow"))
			}
		})
	}
}

// A refused request says in the log why, for which protocol version and method, and nothing of
// what it carried (PTM-909).
func TestHTTPRefusalsAreLogged(t *testing.T) {
	var lines []string
	h := NewServer(newTestStore(t), Options{Logf: func(f string, args ...any) { lines = append(lines, fmt.Sprintf(f, args...)) }}).HTTPHandler()
	call := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"token":"hunter2","x":"` + strings.Repeat("y", 300) + `"}}`
	for _, c := range []struct {
		name, body string
		headers    map[string]string
		status     int
		want       []string
	}{
		{"newer version", call, map[string]string{"MCP-Protocol-Version": "2026-07-28"}, 400, []string{"400", `version="2026-07-28"`, `method="server/discover"`, "unsupported MCP-Protocol-Version"}},
		{"not JSON", `{"method":"hunter2`, nil, 400, []string{"400", `version=""`, `method=""`, "parse error"}},
		{"not JSON-RPC 2.0", `{"id":1,"method":"tools/call","params":{"token":"hunter2"}}`, nil, 400, []string{"400", `method="tools/call"`, "invalid JSON-RPC"}},
		{"empty", "", nil, 400, []string{"400", "empty request body"}},
		{"wrong type", call, map[string]string{"Content-Type": "text/plain"}, 415, []string{"415", "unsupported Content-Type"}},
		{"long method", `{"method":"` + strings.Repeat("m", 5000) + `"}`, map[string]string{"MCP-Protocol-Version": "9\n" + strings.Repeat("v", 5000)}, 400, []string{"400"}},
		{"served", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil, 200, nil},
	} {
		lines = nil
		if resp := postMCP(t, h, c.body, c.headers); resp.StatusCode != c.status {
			t.Errorf("%s: status %d, want %d", c.name, resp.StatusCode, c.status)
		}
		if c.want == nil {
			if len(lines) != 0 {
				t.Errorf("%s: logged %q", c.name, lines)
			}
			continue
		}
		if len(lines) != 1 || strings.Contains(lines[0], "hunter2") || strings.Contains(lines[0], "\n") || len(lines[0]) > 600 {
			t.Errorf("%s: log %q", c.name, lines)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(lines[0], w) {
				t.Errorf("%s: %q lacks %q", c.name, lines[0], w)
			}
		}
	}
}
