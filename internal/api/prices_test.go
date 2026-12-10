package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"ptm/internal/db"
	"ptm/internal/store"
)

func TestModelPricesAPI(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	srv := NewServer(store.NewLocal(conn), nil)
	srv.noAuth = true
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	url := ts.URL + "/api/v1/model-prices"
	price := map[string]any{"provider": "groq", "model": "*", "input": 0.0}

	call := func(method, u string, body any, want int) map[string]any {
		t.Helper()
		resp, out := doJSON(t, ts.Client(), method, u, body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d %v", method, u, resp.StatusCode, out)
		}
		return out
	}
	before := len(call("GET", url, nil, http.StatusOK)["data"].([]any))
	call("PUT", url, price, http.StatusOK)
	if n := len(call("GET", url, nil, http.StatusOK)["data"].([]any)); n != before+1 {
		t.Fatalf("prices %d, want %d", n, before+1)
	}
	call("DELETE", url+"?provider=groq&model=*", nil, http.StatusOK)
	call("DELETE", url+"?provider=groq&model=*", nil, http.StatusNotFound)

	// An agent must not change what its own runs are estimated to cost.
	for _, method := range []string{"PUT", "DELETE"} {
		req, _ := http.NewRequest(method, url+"?model=x", nil)
		req.Header.Set("X-PTM-Actor", "agent")
		req.Header.Set("Content-Type", "application/json")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s as agent: %d", method, resp.StatusCode)
		}
	}
}
