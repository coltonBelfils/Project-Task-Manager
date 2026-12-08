package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func newTestAPI(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "sec.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	st := store.NewLocal(conn)
	srv := NewServer(st, nil)
	srv.noAuth = true
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, st
}

func send(t *testing.T, ts *httptest.Server, method, path, body string, hdr map[string]string) int {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestLocalGuardBlocksCrossSiteAndRebinding(t *testing.T) {
	ts, _ := newTestAPI(t)
	proj := `{"key":"SEC","name":"Sec"}`
	jsonCT := map[string]string{"Content-Type": "application/json"}

	if code := send(t, ts, "POST", "/api/v1/projects", proj, map[string]string{"Content-Type": "text/plain"}); code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain write: want 415, got %d", code)
	}
	if code := send(t, ts, "POST", "/api/v1/projects", proj, map[string]string{"Content-Type": "application/json", "Origin": "https://evil.example"}); code != http.StatusForbidden {
		t.Fatalf("foreign Origin: want 403, got %d", code)
	}
	if code := send(t, ts, "POST", "/api/v1/projects", proj, map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"}); code != http.StatusForbidden {
		t.Fatalf("cross-site fetch: want 403, got %d", code)
	}
	if code := send(t, ts, "GET", "/api/v1/projects", "", map[string]string{"Host": "attacker.example:8787"}); code != http.StatusForbidden {
		t.Fatalf("rebinding Host: want 403, got %d", code)
	}
	host := strings.TrimPrefix(ts.URL, "http://")
	if code := send(t, ts, "POST", "/api/v1/projects", proj, map[string]string{"Content-Type": "application/json", "Origin": ts.URL, "Host": host}); code != http.StatusCreated {
		t.Fatalf("same-origin JSON write: want 201, got %d", code)
	}
	if code := send(t, ts, "GET", "/api/v1/projects", "", map[string]string{"Host": "localhost:1234"}); code != http.StatusOK {
		t.Fatalf("localhost Host: want 200, got %d", code)
	}
	if code := send(t, ts, "GET", "/api/v1/projects/SEC/tasks?status=bogus", "", nil); code != http.StatusBadRequest {
		t.Fatalf("invalid status filter: want 400, got %d", code)
	}
	if code := send(t, ts, "POST", "/api/v1/projects/SEC/tasks", `{"title":"Decide","owner_role":"user"}`, jsonCT); code != http.StatusCreated {
		t.Fatalf("create user task: %d", code)
	}
	agentHdr := map[string]string{"Content-Type": "application/json", "X-PTM-Actor": "agent"}
	if code := send(t, ts, "POST", "/api/v1/tasks/SEC-1/resolve", `{"resolution":"x"}`, agentHdr); code != http.StatusUnprocessableEntity {
		t.Fatalf("agent resolve without by_user: want 422, got %d", code)
	}
	if code := send(t, ts, "DELETE", "/api/v1/tasks/SEC-1", "", agentHdr); code != http.StatusUnprocessableEntity {
		t.Fatalf("agent delete of user task: want 422, got %d", code)
	}
}

func TestIsLoopbackHost(t *testing.T) {
	for h, want := range map[string]bool{"127.0.0.1": true, "localhost": true, "::1": true, "[::1]": true, "app.localhost": true, "10.0.0.5": false, "evil.example": false, "localhost.evil.example": false} {
		if got := isLoopbackHost(h); got != want {
			t.Errorf("isLoopbackHost(%q)=%v want %v", h, got, want)
		}
	}
}

// PTM-76: under DNS rebinding the browser sends Host and Origin as the attacker's name with
// Sec-Fetch-Site: same-origin, so the Origin check alone passes. The Host guard must refuse
// mutating requests and SSE too, and leave the task untouched.
func TestRebindingMutationAndSSERejected(t *testing.T) {
	ts, st := newTestAPI(t)
	if code := send(t, ts, "POST", "/api/v1/projects", `{"key":"RBD","name":"Rebind"}`, map[string]string{"Content-Type": "application/json"}); code != http.StatusCreated {
		t.Fatalf("create project: %d", code)
	}
	if code := send(t, ts, "POST", "/api/v1/projects/RBD/tasks", `{"title":"Keep me"}`, map[string]string{"Content-Type": "application/json"}); code != http.StatusCreated {
		t.Fatalf("create task: %d", code)
	}
	evil := map[string]string{
		"Content-Type":   "application/json",
		"Host":           "evil.example:18798",
		"Origin":         "http://evil.example:18798",
		"Sec-Fetch-Site": "same-origin",
	}
	if code := send(t, ts, "POST", "/api/v1/tasks/RBD-1/cancel", `{}`, evil); code != http.StatusForbidden {
		t.Fatalf("rebinding cancel: want 403, got %d", code)
	}
	task, err := st.GetTask(context.Background(), "RBD", "RBD-1")
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != model.StatusTodo {
		t.Fatalf("task status changed under rebinding: %s", task.Status)
	}
	if code := send(t, ts, "GET", "/api/v1/events", "", map[string]string{"Host": "evil.example:18798"}); code != http.StatusForbidden {
		t.Fatalf("rebinding SSE: want 403, got %d", code)
	}
	if code := send(t, ts, "GET", "/api/v1/projects", "", map[string]string{"Host": "127.0.0.1:18798"}); code != http.StatusOK {
		t.Fatalf("127.0.0.1 Host: want 200, got %d", code)
	}
}

// PTM-87: every guard rejection carries the FORBIDDEN code, not VALIDATION_ERROR.
func TestGuardRejectionsUseForbiddenCode(t *testing.T) {
	ts, _ := newTestAPI(t)
	cases := []map[string]string{
		{"Content-Type": "application/json", "Origin": "https://evil.example"},
		{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"},
		{"Content-Type": "application/json", "Host": "evil.example:1"},
	}
	for _, hdr := range cases {
		req, err := http.NewRequest("POST", ts.URL+"/api/v1/projects", strings.NewReader(`{"key":"FB","name":"F"}`))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range hdr {
			if k == "Host" {
				req.Host = v
			} else {
				req.Header.Set(k, v)
			}
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var env struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&env)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || env.Error.Code != model.ErrCodeForbidden {
			t.Fatalf("%v: want 403 %s, got %d %q", hdr, model.ErrCodeForbidden, resp.StatusCode, env.Error.Code)
		}
	}
}

// PTM-153: the API reports writes to an archived project as 422 PROJECT_ARCHIVED.
func TestArchivedProjectWriteIsUnprocessable(t *testing.T) {
	ts, st := newTestAPI(t)
	jsonCT := map[string]string{"Content-Type": "application/json"}
	if code := send(t, ts, "POST", "/api/v1/projects", `{"key":"ARA","name":"Arch"}`, jsonCT); code != http.StatusCreated {
		t.Fatalf("create project: %d", code)
	}
	archived := true
	if _, err := st.UpdateProject(context.Background(), "ARA", store.UpdateProjectInput{Archived: &archived}); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", ts.URL+"/api/v1/projects/ARA/tasks", strings.NewReader(`{"title":"Nope"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&env)
	if resp.StatusCode != http.StatusUnprocessableEntity || env.Error.Code != model.ErrCodeProjectArchived {
		t.Fatalf("want 422 %s, got %d %q", model.ErrCodeProjectArchived, resp.StatusCode, env.Error.Code)
	}
}

// PTM-64: an unknown X-PTM-Actor is a 400, not silently treated as the user.
func TestInvalidActorHeaderRejected(t *testing.T) {
	ts, _ := newTestAPI(t)
	if code := send(t, ts, "GET", "/api/v1/projects", "", map[string]string{"X-PTM-Actor": "bogus"}); code != http.StatusBadRequest {
		t.Fatalf("bogus actor: want 400, got %d", code)
	}
	for _, v := range []string{"agent", "user", "Agent", ""} {
		if code := send(t, ts, "GET", "/api/v1/projects", "", map[string]string{"X-PTM-Actor": v}); code != http.StatusOK {
			t.Fatalf("actor %q: want 200, got %d", v, code)
		}
	}
}
