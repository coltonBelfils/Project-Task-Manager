package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func newFeedbackAPI(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "ptm.db"))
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

func TestReviewingFeedback(t *testing.T) {
	ts, st := newFeedbackAPI(t)
	if status, _, code := fbReq(t, ts, "POST", "/api/v1/projects", `{"key":"PTM","name":"ptm"}`); status != http.StatusCreated {
		t.Fatal(status, code)
	}
	for _, in := range []model.NewFeedback{
		{Category: "bug", Severity: "high", Tool: "ptm_find", Summary: "loses rows", Details: "On page two.", Context: json.RawMessage(`{"calls":[{"tool":"ptm_find"}]}`)},
		{Category: "bug", Severity: "high", Tool: "ptm_find", Summary: "loses rows"},
		{Category: "docs", Summary: "unclear"},
	} {
		if _, _, err := st.AddFeedback(context.Background(), "PTM", in); err != nil {
			t.Fatal(err)
		}
	}
	list := func() (reports []model.FeedbackReport) {
		t.Helper()
		status, data, code := fbReq(t, ts, "GET", "/api/v1/feedback", "")
		if status != http.StatusOK || json.Unmarshal(data, &reports) != nil {
			t.Fatalf("list: %d %s %s", status, code, data)
		}
		return reports
	}
	reports := list()
	if len(reports) != 2 {
		t.Fatalf("reports: %+v", reports)
	}
	if r := reports[0]; r.TaskKey != "PTM-1" || r.Count != 2 || r.Severity != "high" || r.Category != "bug" || r.Details != "On page two." ||
		r.Reporter != "local" || !strings.Contains(string(r.Context), "ptm_find") {
		t.Fatalf("first report: %+v", r)
	}

	review := func(key, body, actor string, want int) {
		t.Helper()
		req, _ := http.NewRequest("POST", ts.URL+"/api/v1/tasks/"+key+"/review", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if actor != "" {
			req.Header.Set("X-PTM-Actor", actor)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("review %s %s as %q: %d %s", key, body, actor, resp.StatusCode, raw)
		}
	}
	review("PTM-1", `{"accept":true}`, "agent", http.StatusUnprocessableEntity)
	review("PTM-1", `{}`, "", http.StatusBadRequest)
	review("PTM-2", `{"accept":false}`, "", http.StatusBadRequest)
	review("PTM-99", `{"accept":true}`, "", http.StatusNotFound)
	review("PTM-1", `{"accept":true}`, "", http.StatusOK)
	review("PTM-2", `{"accept":false,"reason":"it says so"}`, "", http.StatusOK)
	review("PTM-2", `{"accept":true}`, "", http.StatusBadRequest)
	if left := list(); len(left) != 0 {
		t.Fatalf("still waiting: %+v", left)
	}
	if _, data, _ := fbReq(t, ts, "GET", "/api/v1/projects/PTM/tasks?ready=1", ""); !strings.Contains(string(data), "loses rows") || strings.Contains(string(data), "unclear") {
		t.Fatalf("ready tasks: %s", data)
	}
}
