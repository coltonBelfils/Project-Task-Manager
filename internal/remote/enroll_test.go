package remote

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/link"
	"ptm/internal/model"
)

func TestRemoteEnrollmentEndpoints(t *testing.T) {
	dir := t.TempDir()
	app := newApp(t, filepath.Join(dir, "ptm.db"), func(c *Config) {
		c.WebURL = "https://ptm-web.example.ts.net"
		c.TrustProxy = true
	})
	h := app.Handler()
	bob := newUser(t, h, "bob")

	// Start enrollment unauthenticated.
	rec := doFrom(t, h, "127.0.0.1:50000", "POST", "/v1/link/enroll",
		strings.NewReader(`{"machine":"MacBookAir","os":"darwin","arch":"arm64"}`),
		map[string]string{"Content-Type": "application/json", "X-Forwarded-For": "100.98.197.29"})
	if rec.Code != 201 {
		t.Fatalf("enroll: %d %s", rec.Code, rec.Body)
	}
	var startEnv struct {
		OK   bool                        `json:"ok"`
		Data model.StartEnrollmentResult `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &startEnv); err != nil {
		t.Fatal(err)
	}
	start := startEnv.Data
	if start.ApproveURL != "https://ptm-web.example.ts.net/inbox?enroll="+start.UserCode {
		t.Fatalf("unexpected approve_url: %q", start.ApproveURL)
	}

	// Non-admin cannot list, approve, or deny.
	if r := do(t, h, "GET", "/v1/link/enrollments", nil, auth(bob)); r.Code != 403 {
		t.Fatalf("bob list = %d %s", r.Code, r.Body)
	}
	if r := do(t, h, "POST", "/v1/link/enrollments/"+start.UserCode+"/approve", strings.NewReader(`{}`), auth(bob)); r.Code != 403 {
		t.Fatalf("bob approve = %d %s", r.Code, r.Body)
	}
	if r := do(t, h, "POST", "/v1/link/enrollments/"+start.UserCode+"/deny", nil, auth(bob)); r.Code != 403 {
		t.Fatalf("bob deny = %d %s", r.Code, r.Body)
	}

	// Admin lists and approves.
	if r := do(t, h, "GET", "/v1/link/enrollments", nil, auth(tokA)); r.Code != 200 || !strings.Contains(r.Body.String(), start.UserCode) {
		t.Fatalf("admin list = %d %s", r.Code, r.Body)
	}
	if r := do(t, h, "POST", "/v1/link/enrollments/"+start.UserCode+"/approve",
		strings.NewReader(`{"token_name":"mba"}`), auth(tokA)); r.Code != 200 {
		t.Fatalf("admin approve = %d %s", r.Code, r.Body)
	}

	// Unauth poll claims minted token once.
	poll := func() model.PollEnrollmentResult {
		t.Helper()
		r := do(t, h, "POST", "/v1/link/enroll/poll",
			strings.NewReader(`{"poll_token":"`+start.PollToken+`"}`),
			map[string]string{"Content-Type": "application/json"})
		if r.Code != 200 {
			t.Fatalf("poll: %d %s", r.Code, r.Body)
		}
		var env struct {
			Data model.PollEnrollmentResult `json:"data"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		return env.Data
	}
	first := poll()
	if first.Status != model.EnrollApproved || !strings.HasPrefix(first.Token, "ptm_") || first.TokenName != "mba" {
		t.Fatalf("first poll = %+v", first)
	}
	if second := poll(); second.Status != model.EnrollClaimed || second.Token != "" {
		t.Fatalf("second poll = %+v", second)
	}
	// Minted token works against /v1/me.
	if r := do(t, h, "GET", "/v1/me", nil, auth(first.Token)); r.Code != 200 {
		t.Fatalf("/v1/me with minted token = %d %s", r.Code, r.Body)
	}

	// Worker token cannot list/approve/deny enrollments.
	if _, isErr := mcpCall(t, h, tokA, "ptm_project", `{"action":"create","key":"EN","name":"Enroll"}`); isErr {
		t.Fatal("create project")
	}
	mcpCall(t, h, tokA, "ptm_add", `{"project":"EN","title":"Leaf"}`)
	wtRec := do(t, h, "POST", "/v1/users/me/tokens", strings.NewReader(`{"worker_task":"EN-1"}`), auth(tokA))
	var wtEnv struct {
		Data model.NewAPIToken `json:"data"`
	}
	_ = json.Unmarshal(wtRec.Body.Bytes(), &wtEnv)
	if r := do(t, h, "GET", "/v1/link/enrollments", nil, auth(wtEnv.Data.Token)); r.Code != 403 {
		t.Fatalf("worker list = %d %s", r.Code, r.Body)
	}
}

func TestLinkEnrollEndToEndAndInstallScriptForwardsArgs(t *testing.T) {
	dir := t.TempDir()
	linkDir := filepath.Join(dir, "link")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linkDir, "ptm-link-darwin-arm64"), []byte("bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	app := newApp(t, filepath.Join(dir, "ptm.db"), func(c *Config) {
		c.LinkDir = linkDir
		c.WebURL = "https://web.example"
	})
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()

	// install.sh forwards extra flags (e.g. sh -s -- --harness antigravity).
	if r := do(t, app.Handler(), "GET", "/link/install.sh", nil, nil); r.Code != 200 || !strings.Contains(r.Body.String(), `"$@"`) {
		t.Fatalf("install.sh missing $@: %d %s", r.Code, r.Body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	tok, handle, err := link.Enroll(ctx, srv.URL, "MacBookAir", 20*time.Millisecond, func(s model.StartEnrollmentResult) {
		go func() {
			defer close(done)
			time.Sleep(30 * time.Millisecond)
			if r := do(t, app.Handler(), "POST", "/v1/link/enrollments/"+s.UserCode+"/approve",
				strings.NewReader(`{"token_name":"mba-e2e"}`), auth(tokA)); r.Code != 200 {
				t.Errorf("approve failed: %d %s", r.Code, r.Body)
			}
		}()
	})
	<-done
	if err != nil || !strings.HasPrefix(tok, "ptm_") || handle == "" {
		t.Fatalf("Enroll failed: tok=%q handle=%q err=%v", tok, handle, err)
	}
	me, err := (link.Client{Server: srv.URL, Token: tok}).Me(ctx)
	if err != nil || me != handle {
		t.Fatalf("Me with enrolled token: %q %v (want %q)", me, err, handle)
	}
}
