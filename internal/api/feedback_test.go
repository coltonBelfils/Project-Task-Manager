package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/feedback"
	"ptm/internal/store"
)

func newFeedbackAPI(t *testing.T) (*httptest.Server, *store.Store, *feedback.Store) {
	t.Helper()
	dir := t.TempDir()
	conn, err := db.Open(filepath.Join(dir, "ptm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	fb, err := feedback.Open(filepath.Join(dir, "ptm-feedback.db"), db.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fb.Close() })
	st := store.NewLocal(conn)
	srv := NewServer(st, nil)
	srv.noAuth = true
	srv.SetFeedback(func() (*feedback.Store, error) { return fb, nil })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, st, fb
}

// fbReq sends a same-origin request and decodes the {ok, data|error} envelope.
func fbReq(t *testing.T, ts *httptest.Server, method, path, body string) (int, json.RawMessage, string) {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var env struct {
		Data  json.RawMessage `json:"data"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	code := ""
	if env.Error != nil {
		code = env.Error.Code
	}
	return resp.StatusCode, env.Data, code
}

func TestFeedbackAPIRoutes(t *testing.T) {
	ts, _, _ := newFeedbackAPI(t)
	if status, _, _ := fbReq(t, ts, "POST", "/api/v1/projects", `{"key":"PTM","name":"ptm"}`); status != http.StatusCreated {
		t.Fatalf("project: %d", status)
	}

	status, data, _ := fbReq(t, ts, "POST", "/api/v1/feedback", `{"category":"ergonomics","summary":"graph is slow","tool":"ptm_find"}`)
	if status != http.StatusCreated || !strings.Contains(string(data), `"client_name":"ptm-web"`) {
		t.Fatalf("add: %d %s", status, data)
	}
	if status, data, _ = fbReq(t, ts, "POST", "/api/v1/feedback", `{"category":"ergonomics","summary":"Graph is slow","tool":"ptm_find"}`); status != http.StatusOK || !strings.Contains(string(data), `"count":2`) {
		t.Fatalf("duplicate: %d %s", status, data)
	}
	fbReq(t, ts, "POST", "/api/v1/feedback", `{"category":"docs","summary":"guide"}`)

	var list []feedback.Entry
	_, data, _ = fbReq(t, ts, "GET", "/api/v1/feedback?category=docs", "")
	_ = json.Unmarshal(data, &list)
	if len(list) != 1 || list[0].Summary != "guide" {
		t.Fatalf("filtered list: %s", data)
	}

	if status, data, _ = fbReq(t, ts, "PATCH", "/api/v1/feedback/2", `{"status":"wont_fix","triage_note":"no"}`); status != http.StatusOK || !strings.Contains(string(data), `"wont_fix"`) {
		t.Fatalf("triage: %d %s", status, data)
	}
	_, data, _ = fbReq(t, ts, "GET", "/api/v1/feedback", "")
	_ = json.Unmarshal(data, &list)
	if len(list) != 1 {
		t.Fatalf("default list should be open only... got %s", data)
	}
	_, data, _ = fbReq(t, ts, "GET", "/api/v1/feedback?status=all&limit=1", "")
	_ = json.Unmarshal(data, &list)
	if len(list) != 1 {
		t.Fatalf("limit: %s", data)
	}

	status, data, _ = fbReq(t, ts, "POST", "/api/v1/feedback/promote", `{"ids":[1],"project":"PTM"}`)
	if status != http.StatusCreated || !strings.Contains(string(data), `"key":"PTM-1"`) {
		t.Fatalf("promote: %d %s", status, data)
	}
	if status, data, _ = fbReq(t, ts, "GET", "/api/v1/feedback/1", ""); status != http.StatusOK || !strings.Contains(string(data), `"task_ref":"PTM-1"`) {
		t.Fatalf("get: %d %s", status, data)
	}

	for _, c := range []struct {
		method, path, body string
		status             int
		code               string
	}{
		{"GET", "/api/v1/feedback/99", "", http.StatusNotFound, "NOT_FOUND"},
		{"GET", "/api/v1/feedback/x", "", http.StatusBadRequest, "VALIDATION_ERROR"},
		{"GET", "/api/v1/feedback?status=closed", "", http.StatusBadRequest, "VALIDATION_ERROR"},
		{"POST", "/api/v1/feedback", `{"summary":"no category"}`, http.StatusBadRequest, "VALIDATION_ERROR"},
		{"PATCH", "/api/v1/feedback/1", `{}`, http.StatusBadRequest, "VALIDATION_ERROR"},
		{"POST", "/api/v1/feedback/promote", `{"ids":[1],"project":"PTM"}`, http.StatusConflict, "CONFLICT"},
		{"POST", "/api/v1/feedback/promote", `{"ids":[3],"project":"NOPE"}`, http.StatusNotFound, "NOT_FOUND"},
	} {
		if status, data, code := fbReq(t, ts, c.method, c.path, c.body); status != c.status || code != c.code {
			t.Errorf("%s %s: want %d %s, got %d %s %s", c.method, c.path, c.status, c.code, status, code, data)
		}
	}
}

func TestFeedbackAPIGuardsAndDisabled(t *testing.T) {
	ts, _, _ := newFeedbackAPI(t)
	body := `{"category":"docs","summary":"x"}`
	if code := send(t, ts, "POST", "/api/v1/feedback", body, map[string]string{"Content-Type": "application/json", "Origin": "https://evil.example"}); code != http.StatusForbidden {
		t.Fatalf("cross-origin feedback write: want 403, got %d", code)
	}
	if code := send(t, ts, "POST", "/api/v1/feedback", body, map[string]string{"Content-Type": "text/plain"}); code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain feedback write: want 415, got %d", code)
	}
	if code := send(t, ts, "GET", "/api/v1/feedback", "", map[string]string{"Host": "attacker.example:8787"}); code != http.StatusForbidden {
		t.Fatalf("rebinding read: want 403, got %d", code)
	}
	if code := send(t, ts, "PATCH", "/api/v1/feedback/1", `{"status":"done"}`, map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"}); code != http.StatusForbidden {
		t.Fatalf("cross-site triage: want 403, got %d", code)
	}

	plain, _ := newTestAPI(t) // no feedback database wired
	if status, _, code := fbReq(t, plain, "GET", "/api/v1/feedback", ""); status != http.StatusInternalServerError || code != "INTERNAL_ERROR" {
		t.Fatalf("disabled: %d %s", status, code)
	}
}
