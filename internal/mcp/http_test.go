package mcp

import (
	"encoding/json"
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
