package remote

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

// Closing the app while an MCP call waits on ptm-link used to deadlock for good: the call held
// the database lock and asked for it again while Close waited for it (PTM-826).
func TestCloseWhileMCPCallWaitsOnLink(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := app.Handler()
	ctx := context.Background()
	var me model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	st := store.ForUser(app.conn, me.ID)
	if _, err := st.CreateProject(ctx, store.CreateProjectInput{Key: "CL", Name: "Close"}); err != nil {
		t.Fatal(err)
	}
	callTool(t, h, "ptm_add", `{"project":"CL","title":"Waits on a PR"}`)
	callTool(t, h, "ptm_update", `{"project":"CL","task":"1","action":"block","wait_kind":"gh_pr","wait_target":"owner/repo#1"}`)
	defer app.linkOpen(me.ID, "pi", nil, false)() // a ptm-link that never answers

	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	called := make(chan struct{})
	go func() {
		defer close(called)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_next","arguments":{"project":"CL"}}}`)).WithContext(callCtx)
		for k, v := range auth(tokA) {
			req.Header.Set(k, v)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var n int
		if err := app.conn.QueryRow(`SELECT COUNT(*) FROM link_commands WHERE kind = ?`, model.LinkCmdWaitGH).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the call did not reach ptm-link")
		}
	}

	closed := make(chan error, 1)
	go func() { closed <- app.Close() }()
	time.Sleep(3 * linkCmdFallbackPollInterval) // the call polls the database meanwhile
	cancel()
	for what, done := range map[string]func() bool{
		"Close": func() bool {
			select {
			case err := <-closed:
				return err == nil
			case <-time.After(5 * time.Second):
				return false
			}
		},
		"the MCP call": func() bool {
			select {
			case <-called:
				return true
			case <-time.After(5 * time.Second):
				return false
			}
		},
	} {
		if !done() {
			t.Fatalf("%s did not finish", what)
		}
	}
}

// After Close every entry point reports an error; none may panic on a missing database.
func TestCallsAfterClose(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	h := app.Handler()
	var me model.User
	api(t, h, tokA, "GET", "/v1/me", "", 200, &me)
	defer app.linkOpen(me.ID, "pi", nil, false)()
	for i := 0; i < 2; i++ {
		if err := app.Close(); err != nil {
			t.Fatalf("Close %d: %v", i+1, err)
		}
	}
	for _, path := range []string{"/v1/me", "/v1/team/stream?machine=pi", "/v1/admin/db"} {
		if rec := do(t, h, "GET", path, nil, auth(tokA)); rec.Code != http.StatusInternalServerError {
			t.Errorf("GET %s after Close: %d %s", path, rec.Code, rec.Body)
		}
	}
	ctx := context.Background()
	errs := map[string]error{}
	_, errs["RunLinkCommand"] = app.RunLinkCommand(ctx, me.ID, "pi", model.LinkCommand{Kind: model.LinkCmdGitStatus})
	_, errs["mintRunWorkerToken"] = app.mintRunWorkerToken(ctx, me.ID, model.DispatchRun{ID: 1})
	_, errs["dispatchUsers"] = app.dispatchUsers(ctx)
	_, errs["requestUsers"] = app.requestUsers(ctx)
	errs["saveGone"] = app.saveGone(ctx, linkMachine{me.ID, "pi"})
	errs["loadGone"] = app.loadGone(ctx)
	_, errs["ActiveTokenCount"] = app.ActiveTokenCount(ctx)
	s := &teamStream{app: app, req: httptest.NewRequest("GET", "/", nil), user: me.ID, machine: "pi", sent: map[int64]int64{}}
	_, errs["team stream"] = s.collect(ctx)
	for what, err := range errs {
		if err == nil || errors.Is(err, context.Canceled) {
			t.Errorf("%s after Close: %v", what, err)
		}
	}
}

// The server waits longer for a commit or merge than ptm-link lets a git hook take (4 minutes).
func TestServerOutwaitsGitHooks(t *testing.T) {
	for _, kind := range []string{model.LinkCmdGitBranch, model.LinkCmdGitCommit, model.LinkCmdGitMerge, model.LinkCmdGitResume} {
		if got := defaultLinkCommandTimeoutSec(kind); got < 300 {
			t.Errorf("%s may take only %d s", kind, got)
		}
	}
}
