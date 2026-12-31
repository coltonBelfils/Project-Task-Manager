package api

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"ptm/internal/db/dbtest"
	"ptm/internal/store"
)

// TestEveryRoute calls every registered route at least once, in an order that builds its own
// data, and fails when a route in server.go is not in the list.
func TestEveryRoute(t *testing.T) {
	ts, _ := newFeedbackAPI(t)
	steps := []struct {
		route, path, body string
		want              int
	}{
		{"POST /api/v1/projects", "", `{"key":"RT","name":"Routes"}`, 201},
		{"POST /api/v1/projects", "", `{"key":"RT","name":"Again"}`, 409},
		{"POST /api/v1/projects", "", `{bad`, 400},
		{"GET /api/v1/projects", "", "", 200},
		{"GET /api/v1/projects/{key}", "/api/v1/projects/RT", "", 200},
		{"GET /api/v1/projects/{key}", "/api/v1/projects/NONE", "", 404},
		{"PATCH /api/v1/projects/{key}", "/api/v1/projects/RT", `{"description":"d"}`, 200},
		{"POST /api/v1/projects/{key}/tasks", "/api/v1/projects/RT/tasks", `{"title":"one"}`, 201},
		{"POST /api/v1/projects/{key}/tasks", "/api/v1/projects/RT/tasks", `{"title":""}`, 400},
		{"POST /api/v1/projects/{key}/tasks/batch", "/api/v1/projects/RT/tasks/batch", `{"tasks":[{"title":"two"},{"title":"three"},{"title":"four"}]}`, 201},
		{"GET /api/v1/projects/{key}/tasks", "/api/v1/projects/RT/tasks", "", 200},
		{"GET /api/v1/tasks/{key}", "/api/v1/tasks/RT-1", "", 200},
		{"GET /api/v1/tasks/{key}", "/api/v1/tasks/RT-99", "", 404},
		{"PATCH /api/v1/tasks/{key}", "/api/v1/tasks/RT-1", `{"title":"uno"}`, 200},
		{"PATCH /api/v1/tasks/{key}", "/api/v1/tasks/RT-1", `{"title":"x","expected_version":1}`, 409},
		{"GET /api/v1/tasks/{key}/context", "/api/v1/tasks/RT-1/context", "", 200},

		{"POST /api/v1/tasks/{key}/dependencies", "/api/v1/tasks/RT-2/dependencies", `{"depends_on":"RT-1"}`, 201},
		{"POST /api/v1/tasks/{key}/dependencies", "/api/v1/tasks/RT-1/dependencies", `{"depends_on":"RT-2"}`, 409},
		{"GET /api/v1/tasks/{key}/why-blocked", "/api/v1/tasks/RT-2/why-blocked", "", 200},
		{"POST /api/v1/tasks/{key}/start", "/api/v1/tasks/RT-2/start", "", 422},
		{"DELETE /api/v1/tasks/{key}/dependencies/{depKey}", "/api/v1/tasks/RT-2/dependencies/RT-1", "", 200},
		{"POST /api/v1/tasks/{key}/references", "/api/v1/tasks/RT-2/references", `{"to":"RT-1"}`, 201},
		{"DELETE /api/v1/tasks/{key}/references", "/api/v1/tasks/RT-2/references", `{"to":"RT-1"}`, 200},
		{"POST /api/v1/tasks/{key}/invalidation-rules", "/api/v1/tasks/RT-2/invalidation-rules", `{"when":"RT-3","reason":"r"}`, 201},
		{"POST /api/v1/tasks/{key}/invalidation-rules", "/api/v1/tasks/RT-2/invalidation-rules", `{"when":"RT-2"}`, 400},
		{"GET /api/v1/tasks/{key}/invalidation-rules", "/api/v1/tasks/RT-2/invalidation-rules", "", 200},
		{"DELETE /api/v1/tasks/{key}/invalidation-rules/{whenKey}", "/api/v1/tasks/RT-2/invalidation-rules/RT-3", "", 200},
		{"DELETE /api/v1/tasks/{key}/invalidation-rules/{whenKey}", "/api/v1/tasks/RT-2/invalidation-rules/RT-3", "", 404},

		{"POST /api/v1/tasks/{key}/start", "/api/v1/tasks/RT-1/start", "", 200},
		{"POST /api/v1/tasks/{key}/block", "/api/v1/tasks/RT-1/block", `{"reason":"wait"}`, 200},
		{"POST /api/v1/tasks/{key}/block", "/api/v1/tasks/RT-1/block", `{"wait_kind":"date","wait_target":"2099-01-02"}`, 200},
		{"POST /api/v1/tasks/{key}/block", "/api/v1/tasks/RT-1/block", `{"wait_kind":"date","wait_target":"soon"}`, 400},
		{"POST /api/v1/tasks/{key}/unblock", "/api/v1/tasks/RT-1/unblock", "", 200},
		{"POST /api/v1/tasks/{key}/done", "/api/v1/tasks/RT-1/done", `{"resolution":"ok"}`, 200},
		{"POST /api/v1/tasks/{key}/reopen", "/api/v1/tasks/RT-1/reopen", "", 200},
		{"POST /api/v1/tasks/{key}/cancel", "/api/v1/tasks/RT-1/cancel", `{"reason":"no"}`, 200},
		{"POST /api/v1/tasks/{key}/flag-update", "/api/v1/tasks/RT-2/flag-update", `{"reason":"changed"}`, 200},
		{"GET /api/v1/projects/{key}/stale", "/api/v1/projects/RT/stale", "", 200},
		{"GET /api/v1/stale", "", "", 200},
		{"POST /api/v1/tasks/{key}/clear-update", "/api/v1/tasks/RT-2/clear-update", `{}`, 200},
		{"POST /api/v1/tasks/{key}/resolve", "/api/v1/tasks/RT-2/resolve", `{"resolution":"yes"}`, 200},
		{"POST /api/v1/tasks/{key}/split", "/api/v1/tasks/RT-3/split", `{"into":["a","b"]}`, 201},
		{"POST /api/v1/tasks/{key}/move", "/api/v1/tasks/RT-4/move", `{"parent":"RT-3"}`, 200},
		{"POST /api/v1/tasks/{key}/comments", "/api/v1/tasks/RT-4/comments", `{"body":"hi"}`, 201},
		{"DELETE /api/v1/tasks/{key}", "/api/v1/tasks/RT-4", "", 200},

		{"GET /api/v1/projects/{key}/tree", "/api/v1/projects/RT/tree", "", 200},
		{"GET /api/v1/projects/{key}/graph", "/api/v1/projects/RT/graph", "", 200},
		{"GET /api/v1/projects/{key}/next", "/api/v1/projects/RT/next", "", 200},
		{"GET /api/v1/projects/{key}/lint", "/api/v1/projects/RT/lint", "", 200},
		{"GET /api/v1/user-queue", "", "", 200},
		{"GET /api/v1/search", "/api/v1/search?q=two", "", 200},
		{"GET /api/v1/activity", "/api/v1/activity?project=RT", "", 200},
		{"GET /api/v1/activity", "/api/v1/activity?task=RT-1", "", 200},
		{"GET /api/v1/activity", "/api/v1/activity?task=RT-99", "", 404},
		{"GET /api/v1/efficiency", "/api/v1/efficiency?project=RT", "", 200},
		{"GET /api/v1/efficiency", "/api/v1/efficiency?project=NONE", "", 404},
		{"GET /api/v1/cost", "/api/v1/cost?project=RT", "", 200},
		{"GET /api/v1/cost", "/api/v1/cost", "", 200},
		{"GET /api/v1/cost", "/api/v1/cost?project=NONE", "", 404},

		{"PUT /api/v1/model-prices", "", `{"model":"m","input":1}`, 200},
		{"GET /api/v1/model-prices", "", "", 200},
		{"DELETE /api/v1/model-prices", "/api/v1/model-prices?model=m", "", 200},
		{"POST /api/v1/expense-tier-changes/recalibrate", "", "", 200},
		{"GET /api/v1/expense-tier-changes", "/api/v1/expense-tier-changes?status=pending", "", 200},
		{"POST /api/v1/expense-tier-changes/{id}/decision", "/api/v1/expense-tier-changes/999/decision", `{"approve":true}`, 404},
		{"POST /api/v1/band-changes/recalibrate", "", "", 200},
		{"GET /api/v1/band-changes", "/api/v1/band-changes?kind=placement&status=applied", "", 200},
		{"GET /api/v1/ladder-changes", "/api/v1/ladder-changes?limit=5", "", 200},
		{"PATCH /api/v1/projects/{key}/dispatch/settings", "/api/v1/projects/RT/dispatch/settings", `{"start_band_target":1.5}`, 400},

		{"POST /api/v1/projects/{key}/tasks", "/api/v1/projects/RT/tasks", `{"title":"dispatch me"}`, 201}, // RT-7
		{"GET /api/v1/projects/{key}/dispatch/info", "/api/v1/projects/RT/dispatch/info", "", 200},
		{"GET /api/v1/projects/{key}/dispatch/info", "/api/v1/projects/RT/dispatch/info?band=x", "", 400},
		{"GET /api/v1/projects/{key}/dispatch/plan", "/api/v1/projects/RT/dispatch/plan?task=RT-7", "", 200},
		{"GET /api/v1/projects/{key}/dispatch/plan", "/api/v1/projects/RT/dispatch/plan", "", 400},
		{"GET /api/v1/projects/{key}/dispatch/plan", "/api/v1/projects/RT/dispatch/plan?task=RT-7&band=x", "", 400},
		{"POST /api/v1/projects/{key}/dispatch/runs", "/api/v1/projects/RT/dispatch/runs", `{"task":"RT-7","band":3}`, 202},
		{"POST /api/v1/projects/{key}/dispatch/runs", "/api/v1/projects/RT/dispatch/runs", `{"task":"RT-7"}`, 409},
		{"POST /api/v1/projects/{key}/dispatch/runs", "/api/v1/projects/RT/dispatch/runs", `{}`, 400},
		{"GET /api/v1/projects/{key}/dispatch/runs", "/api/v1/projects/RT/dispatch/runs?active=1", "", 200},
		{"GET /api/v1/projects/{key}/dispatch/requests", "/api/v1/projects/RT/dispatch/requests?open=1", "", 200},
		{"GET /api/v1/projects/{key}/dispatch/settings", "/api/v1/projects/RT/dispatch/settings", "", 200},
		{"PATCH /api/v1/projects/{key}/dispatch/settings", "/api/v1/projects/RT/dispatch/settings", `{"dispatch_paused":true}`, 200},
		{"PATCH /api/v1/projects/{key}/dispatch/settings", "/api/v1/projects/RT/dispatch/settings", `{"mode":"yolo"}`, 400},
		{"GET /api/v1/dispatch/runs", "", "", 200},
		{"GET /api/v1/dispatch/runs/{id}", "/api/v1/dispatch/runs/999", "", 404},
		{"GET /api/v1/dispatch/runs/{id}", "/api/v1/dispatch/runs/x", "", 400},
		{"POST /api/v1/dispatch/runs/{id}/{action}", "/api/v1/dispatch/runs/999/cancel", `{}`, 404},
		{"POST /api/v1/dispatch/runs/{id}/{action}", "/api/v1/dispatch/runs/999/pause", `{}`, 400},
		{"POST /api/v1/dispatch/runs/{id}/{action}", "/api/v1/dispatch/runs/999/nope", `{}`, 404},
		{"GET /api/v1/dispatch/machines", "", "", 200},
		{"GET /api/v1/dispatch/models", "/api/v1/dispatch/models?band=3", "", 200},
		{"PUT /api/v1/dispatch/models", "", `{"band":3,"provider":"claude","model_slug":"claude-test-model","locality":"cloud","enabled":true}`, 200},
		{"PUT /api/v1/dispatch/models", "", `{"band":42,"provider":"claude","model_slug":"x"}`, 400},
		{"DELETE /api/v1/dispatch/models/{id}", "/api/v1/dispatch/models/99999", "", 404},

		{"GET /api/v1/projects/{key}/team", "/api/v1/projects/RT/team", "", 200},
		{"GET /api/v1/projects/{key}/team", "/api/v1/projects/NONE/team", "", 404},
		{"POST /api/v1/projects/{key}/team/{action}", "/api/v1/projects/RT/team/send", `{"message":"hello"}`, 200},
		{"POST /api/v1/projects/{key}/team/{action}", "/api/v1/projects/RT/team/settings", `{"wake_paused":true}`, 200},
		{"POST /api/v1/projects/{key}/team/{action}", "/api/v1/projects/RT/team/resume", `{"agent":"nobody"}`, 404},
		{"POST /api/v1/projects/{key}/team/{action}", "/api/v1/projects/RT/team/remove", `{"agent":"nobody"}`, 404},
		{"POST /api/v1/projects/{key}/team/{action}", "/api/v1/projects/RT/team/release-turn", `{"agent":"nobody"}`, 404},
		{"POST /api/v1/projects/{key}/team/{action}", "/api/v1/projects/RT/team/release-task", `{"task":"RT-999"}`, 404},
		{"POST /api/v1/projects/{key}/team/{action}", "/api/v1/projects/RT/team/nope", `{}`, 404},

		{"POST /api/v1/projects/{key}/notes", "/api/v1/projects/RT/notes", `{"title":"Release","body":"make install","tags":["ops"],"pinned":true}`, 201},
		{"POST /api/v1/projects/{key}/notes", "/api/v1/projects/RT/notes", `{"title":" "}`, 400},
		{"POST /api/v1/projects/{key}/notes", "/api/v1/projects/NONE/notes", `{"title":"x"}`, 404},
		{"GET /api/v1/projects/{key}/notes", "/api/v1/projects/RT/notes", "", 200},
		{"GET /api/v1/projects/{key}/notes", "/api/v1/projects/NONE/notes", "", 404},
		{"PATCH /api/v1/projects/{key}/notes/{id}", "/api/v1/projects/RT/notes/1", `{"body":"make deploy"}`, 200},
		{"PATCH /api/v1/projects/{key}/notes/{id}", "/api/v1/projects/RT/notes/1", `{"body":"x","expected_updated_at":"2020-01-01T00:00:00Z"}`, 409},
		{"PATCH /api/v1/projects/{key}/notes/{id}", "/api/v1/projects/RT/notes/x", `{"body":"x"}`, 400},
		{"PATCH /api/v1/projects/{key}/notes/{id}", "/api/v1/projects/RT/notes/999", `{"body":"x"}`, 404},
		{"POST /api/v1/projects/{key}/notes/{id}/archive", "/api/v1/projects/RT/notes/1/archive", `{"expected_updated_at":"2020-01-01T00:00:00Z"}`, 409},
		{"POST /api/v1/projects/{key}/notes/{id}/archive", "/api/v1/projects/RT/notes/1/archive", `{}`, 200},
		{"POST /api/v1/projects/{key}/notes/{id}/restore", "/api/v1/projects/RT/notes/1/restore", `{"expected_updated_at":"2020-01-01T00:00:00Z"}`, 409},
		{"POST /api/v1/projects/{key}/notes/{id}/restore", "/api/v1/projects/RT/notes/1/restore", `{}`, 200},
		{"POST /api/v1/projects/{key}/notes/{id}/restore", "/api/v1/projects/RT/notes/999/restore", `{}`, 404},
		{"POST /api/v1/notes", "/api/v1/notes", `{"title":"Global std","audience":"lead","pinned":true}`, 201}, // id 2
		{"GET /api/v1/notes", "/api/v1/notes", "", 200},
		{"PATCH /api/v1/notes/{id}", "/api/v1/notes/2", `{"body":"updated"}`, 200},
		{"PATCH /api/v1/notes/{id}", "/api/v1/notes/1", `{"body":"wrong-scope"}`, 404},
		{"POST /api/v1/projects/{key}/notes/{id}/mute", "/api/v1/projects/RT/notes/2/mute", `{}`, 200},
		{"POST /api/v1/projects/{key}/notes/{id}/unmute", "/api/v1/projects/RT/notes/2/unmute", `{}`, 200},
		{"POST /api/v1/notes/{id}/archive", "/api/v1/notes/2/archive", `{}`, 200},
		{"POST /api/v1/notes/{id}/restore", "/api/v1/notes/2/restore", `{}`, 200},
		{"POST /api/v1/notes/{id}/reset", "/api/v1/notes/999/reset", `{}`, 404},

		{"GET /api/v1/feedback", "", "", 200},
		{"POST /api/v1/tasks/{key}/review", "/api/v1/tasks/RT-1/review", `{"accept":true}`, 400},
		{"POST /api/v1/login", "", `{"token":"ptm_wrong"}`, 401},
		{"POST /api/v1/logout", "", `{}`, 200},
		{"GET /api/v1/nope", "", "", 404},
	}
	hit := map[string]bool{"GET /api/v1/events": true} // TestEventsStreamEndsOnClose
	for _, s := range steps {
		method, path, _ := strings.Cut(s.route, " ")
		if s.path != "" {
			path = s.path
		}
		code, _, errCode := fbReq(t, ts, method, path, s.body)
		if code != s.want {
			t.Errorf("%s %s %s: status %d %s, want %d", method, path, s.body, code, errCode, s.want)
		}
		hit[s.route] = true
	}

	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := regexp.MustCompile(`HandleFunc\("([A-Z]+ /api/[^"]+)"`).FindAllSubmatch(src, -1)
	if len(routes) < 40 {
		t.Fatalf("found only %d routes in server.go", len(routes))
	}
	for _, m := range routes {
		if !hit[string(m[1])] {
			t.Errorf("route %s is not tested", m[1])
		}
	}
}

func webServer(t *testing.T, web fstest.MapFS) (*Server, *httptest.Server) {
	t.Helper()
	conn := dbtest.Open(t, filepath.Join(t.TempDir(), "api.db"))
	srv := NewServer(store.NewLocal(conn), web)
	srv.noAuth = true
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

func TestEventsStreamEndsOnClose(t *testing.T) {
	srv, ts := webServer(t, nil)
	resp, err := ts.Client().Get(ts.URL + "/api/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := make(chan string, 64)
	go func() {
		defer close(lines)
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			lines <- sc.Text()
		}
	}()
	waitFor := func(want string) {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case l, open := <-lines:
				if !open {
					if want != "" {
						t.Fatalf("stream ended before %q", want)
					}
					return
				}
				if want != "" && strings.Contains(l, want) {
					return
				}
			case <-timeout:
				t.Fatalf("timed out waiting for %q", want)
			}
		}
	}
	waitFor("event: ready")
	if code, _, _ := fbReq(t, ts, "POST", "/api/v1/projects", `{"key":"EV","name":"Events"}`); code != 201 {
		t.Fatalf("create project: %d", code)
	}
	waitFor(`"key":"EV"`)
	srv.Broadcaster().Close()
	waitFor("") // the open stream ends, so shutdown does not hang on it
}

func TestStaticAndSPAFallback(t *testing.T) {
	_, ts := webServer(t, fstest.MapFS{
		"index.html": {Data: []byte("INDEX")},
		"js/app.js":  {Data: []byte("APP")},
	})
	for _, c := range []struct {
		method, path, body string
		code               int
	}{
		{"GET", "/", "INDEX", 200},
		{"GET", "/js/app.js", "APP", 200},
		{"GET", "/project/LOW", "INDEX", 200},
		{"GET", "/js/missing.js", "", 404},
		{"GET", "/js", "", 404},
		{"POST", "/", "", 405},
	} {
		req, _ := http.NewRequest(c.method, ts.URL+c.path, nil)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := bufio.NewReader(resp.Body).ReadString(0)
		resp.Body.Close()
		if resp.StatusCode != c.code || (c.body != "" && b != c.body) {
			t.Errorf("%s %s: %d %q, want %d %q", c.method, c.path, resp.StatusCode, b, c.code, c.body)
		}
	}
}
