package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func doJSON(t *testing.T, client *http.Client, method, url string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, url, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func TestAPICRUDCycleAndExternalSSE(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "api.db")
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st := store.NewLocal(conn)

	srv := NewServer(st, nil)
	pollCtx, cancelPoll := context.WithCancel(context.Background())
	defer cancelPoll()
	StartDataVersionPoller(pollCtx, st, srv.Broadcaster())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	client := ts.Client()

	// 1. Create project.
	resp, out := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/projects", map[string]any{
		"key":  "LOW",
		"name": "Lowlight",
	})
	if resp.StatusCode != http.StatusCreated || out["ok"] != true {
		t.Fatalf("create project failed: status=%d out=%v", resp.StatusCode, out)
	}

	// 2. Create user decision & dependent task.
	resp, out = doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/projects/LOW/tasks", map[string]any{
		"title":      "Pick ABI",
		"kind":       "decision",
		"owner_role": "user",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task 1 failed: %d %v", resp.StatusCode, out)
	}
	resp, _ = doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/projects/LOW/tasks", map[string]any{
		"title":      "Implement ABI",
		"depends_on": []string{"LOW-1"},
		"difficulty": "hard",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task 2 failed: %d", resp.StatusCode)
	}

	// Filter by difficulty and patch difficulty.
	resp, out = doJSON(t, client, http.MethodGet, ts.URL+"/api/v1/projects/LOW/tasks?difficulty=hard", nil)
	if resp.StatusCode != http.StatusOK || out["ok"] != true {
		t.Fatalf("filter by difficulty failed: %d %v", resp.StatusCode, out)
	}
	items, _ := out["data"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 hard task, got %v", out["data"])
	}
	resp, out = doJSON(t, client, http.MethodPatch, ts.URL+"/api/v1/tasks/LOW-2", map[string]any{
		"difficulty": "expert",
	})
	if resp.StatusCode != http.StatusOK || out["ok"] != true {
		t.Fatalf("patch difficulty failed: %d %v", resp.StatusCode, out)
	}
	patched, _ := out["data"].(map[string]any)
	if patched["difficulty"] != "expert" {
		t.Fatalf("expected patched difficulty=expert, got %v", patched["difficulty"])
	}

	// 3. Cycle check returns 409 Conflict.
	resp, out = doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/tasks/LOW-1/dependencies", map[string]any{
		"depends_on": "LOW-2",
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on cycle, got %d (%v)", resp.StatusCode, out)
	}

	// 4. Resolve LOW-1 from Web UI (defaults to user actor).
	resp, out = doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/tasks/LOW-1/resolve", map[string]any{
		"resolution": "System V AMD64",
	})
	if resp.StatusCode != http.StatusOK || out["ok"] != true {
		t.Fatalf("resolve failed: %d %v", resp.StatusCode, out)
	}

	// 5. Connect SSE stream, write from a separate SQLite connection (simulating CLI), and assert SSE receives external event!
	sseReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/events", nil)
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()

	evCh := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data:") {
				evCh <- line
			}
		}
	}()

	// Drain initial ready event.
	select {
	case <-evCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial SSE ready event")
	}

	// Separate process-style SQLite connection creates LOW-3.
	extConn, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer extConn.Close()
	extStore := store.NewLocal(extConn)
	if _, err := extStore.CreateTask(context.Background(), store.CreateTaskInput{
		ProjectKey: "LOW",
		Title:      "External CLI task",
		ActorRole:  model.OwnerAgent,
	}); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(3 * time.Second)
	gotExternal := false
	for !gotExternal {
		select {
		case msg := <-evCh:
			if strings.Contains(msg, `"source":"external"`) {
				gotExternal = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for SSE external change event after separate DB write")
		}
	}

	// PTM-30: CSRF protection rejects cross-origin & non-JSON mutating requests.
	reqCSRF, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/tasks/LOW-2/reopen", strings.NewReader(`{}`))
	reqCSRF.Header.Set("Content-Type", "application/json")
	reqCSRF.Header.Set("Origin", "https://evil.example")
	respCSRF, err := client.Do(reqCSRF)
	if err != nil {
		t.Fatal(err)
	}
	respCSRF.Body.Close()
	if respCSRF.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin POST, got %d", respCSRF.StatusCode)
	}

	reqCT, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/tasks/LOW-2/reopen", strings.NewReader(`{}`))
	reqCT.Header.Set("Content-Type", "text/plain")
	respCT, err := client.Do(reqCT)
	if err != nil {
		t.Fatal(err)
	}
	respCT.Body.Close()
	if respCT.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain POST, got %d", respCT.StatusCode)
	}

	// PTM-32: Invalid query param returns 400; unknown POST /api/... returns JSON 404.
	respBadQ, _ := doJSON(t, client, http.MethodGet, ts.URL+"/api/v1/projects/LOW/tasks?status=bogus", nil)
	if respBadQ.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid status query param, got %d", respBadQ.StatusCode)
	}
	resp404, out404 := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/does-not-exist", map[string]any{})
	if resp404.StatusCode != http.StatusNotFound || out404["ok"] != false {
		t.Fatalf("expected JSON 404 for unknown POST /api/ route, got %d %v", resp404.StatusCode, out404)
	}

	// PTM-31: Broadcaster.Close closes active client channels cleanly.
	srv.Broadcaster().Close()
	if srv.Broadcaster().ClientCount() != 0 {
		t.Fatalf("expected 0 SSE clients after Broadcaster.Close(), got %d", srv.Broadcaster().ClientCount())
	}

	// Ergonomics: batch create, rich split, compact/depth-limited tree, and project summary leaf counts.
	resp, out = doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/projects/LOW/tasks/batch", map[string]any{
		"tasks": []map[string]any{
			{"tmp_id": "ep", "title": "API Epic", "kind": "epic"},
			{"tmp_id": "ch", "parent": "@ep", "title": "API Child", "refs": []map[string]any{{"to": "@ep"}}},
		},
	})
	if resp.StatusCode != http.StatusCreated || out["ok"] != true {
		t.Fatalf("batch create API failed: %d %v", resp.StatusCode, out)
	}
	batchData := out["data"].(map[string]any)
	idMap := batchData["id_map"].(map[string]any)
	chKey := idMap["ch"].(string)

	resp, out = doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/tasks/"+chKey+"/split", map[string]any{
		"chain": true,
		"into": []any{
			map[string]any{"title": "Rich sub 1", "difficulty": "easy"},
			"Plain sub 2",
		},
	})
	if resp.StatusCode != http.StatusCreated || out["ok"] != true {
		t.Fatalf("rich split API failed: %d %v", resp.StatusCode, out)
	}

	resp, out = doJSON(t, client, http.MethodGet, ts.URL+"/api/v1/projects/LOW/tree?compact=true&max_depth=1", nil)
	if resp.StatusCode != http.StatusOK || out["ok"] != true {
		t.Fatalf("compact tree API failed: %d %v", resp.StatusCode, out)
	}

	resp, out = doJSON(t, client, http.MethodGet, ts.URL+"/api/v1/projects/LOW", nil)
	if resp.StatusCode != http.StatusOK || out["ok"] != true {
		t.Fatalf("get project summary failed: %d %v", resp.StatusCode, out)
	}
	projData := out["data"].(map[string]any)
	if projData["total_leaves"] == nil || projData["composite_tasks"] == nil {
		t.Fatalf("expected leaf/composite summary fields, got %v", projData)
	}

	// Block with a review date, then explain the block.
	resp, out = doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/tasks/"+chKey+"/block", map[string]any{"reason": "vendor", "review_after": "2031-02-03"})
	if resp.StatusCode != http.StatusOK || out["data"].(map[string]any)["review_after"] != "2031-02-03" {
		t.Fatalf("block with review_after failed: %d %v", resp.StatusCode, out)
	}
	resp, out = doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/tasks/"+chKey+"/block", map[string]any{"reason": "vendor", "review_after": "soon"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid review_after should be 400, got %d %v", resp.StatusCode, out)
	}
	resp, out = doJSON(t, client, http.MethodGet, ts.URL+"/api/v1/tasks/"+chKey+"/why-blocked", nil)
	if resp.StatusCode != http.StatusOK || out["data"].(map[string]any)["blocked"] != true {
		t.Fatalf("why-blocked API failed: %d %v", resp.StatusCode, out)
	}
}
