package remote

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerQuerySelectsWorkerProfile(t *testing.T) {
	h := newApp(t, filepath.Join(t.TempDir(), "w.db")).Handler()
	tok := newUser(t, h, "alice")
	if out, isErr := mcpCall(t, h, tok, "ptm_project", `{"action":"create","key":"FB","name":"F"}`); isErr {
		t.Fatal(out)
	}
	if out, isErr := mcpCall(t, h, tok, "ptm_add", `{"project":"FB","title":"Leaf"}`); isErr {
		t.Fatal(out)
	}
	list := func(target string) string {
		req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	if got := list("/mcp?worker=FB-1&agent=cedar"); !strings.Contains(got, `"ptm_finish"`) || strings.Contains(got, `"ptm_next"`) {
		t.Fatalf("worker query: %s", got)
	}
	if got := list("/mcp"); !strings.Contains(got, `"ptm_next"`) || strings.Contains(got, `"ptm_finish"`) {
		t.Fatalf("no query: %s", got)
	}
	if got := list("/mcp?worker=FB-99"); !strings.Contains(got, `"error"`) {
		t.Fatalf("unknown key must not fall back: %s", got)
	}
}
