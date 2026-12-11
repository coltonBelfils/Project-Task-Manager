package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// probeServer answers GET /v1/models: 200 with a model list for testKey, 401 otherwise.
func probeServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			// A provider may echo the bad key back; the probe must not repeat it.
			http.Error(w, `{"error":"invalid key `+r.Header.Get("Authorization")+`"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []map[string]any{
			{"id": "models/gemini-3.5-flash"}, {"id": "openai/gpt-oss-20b"}, {"id": "text-embedding-004"},
			{"id": "whisper-large-v3"}, {"id": "openai/gpt-oss-20b"}, {"id": "meta-llama/llama-guard-4-12b"},
		}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestProbeValidKeyReportsModelsAndCaches(t *testing.T) {
	var calls atomic.Int32
	srv := probeServer(t, &calls)
	r := newTestRunner(srv.URL)
	delete(r.Providers, "local")
	r.ProbeModels = true

	c := r.Capabilities(context.Background())
	if !c.Available || len(c.Providers) != 1 {
		t.Fatalf("capabilities = %+v", c)
	}
	p := c.Providers[0]
	if p.Provider != "testprov" || p.Status != ProbeOK || p.ModelsTotal != 2 || p.CheckedAt == nil ||
		strings.Join(p.Models, ",") != "gemini-3.5-flash,openai/gpt-oss-20b" {
		t.Fatalf("offering = %+v", p)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d", calls.Load())
	}
	// A second report is answered from the cache.
	if c2 := r.Capabilities(context.Background()); len(c2.Providers) != 1 || calls.Load() != 1 {
		t.Fatalf("second capabilities made %d calls: %+v", calls.Load(), c2)
	}
	// Past the interval, it probes again.
	r.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	r.Capabilities(context.Background())
	if calls.Load() != 2 {
		t.Fatalf("expired probe not repeated: %d calls", calls.Load())
	}
	// A changed key (for example an edited providers.env) re-probes at once.
	r.now = nil
	r.LookupKey = func(string) (string, bool) { return "sk-rotated-but-wrong", true }
	if c := r.Capabilities(context.Background()); c.Available || len(c.Providers) != 0 || calls.Load() != 3 {
		t.Fatalf("rotated key: calls %d caps %+v", calls.Load(), c)
	}
}

func TestProbeAuthFailedIsNotOfferedAndKeyNeverLeaks(t *testing.T) {
	var calls atomic.Int32
	srv := probeServer(t, &calls)
	const badKey = "gsk_badkey_abcdefghijklmnop0123456789"
	r := newTestRunner(srv.URL)
	r.Providers["nokey"] = OpenAIProvider{Provider: "nokey", BaseURL: srv.URL + "/v1", KeyEnv: "MISSING_API_KEY"}
	r.LookupKey = func(env string) (string, bool) {
		if env == "TESTPROV_API_KEY" {
			return badKey, true
		}
		return "", false
	}
	r.ProbeModels = true

	c := r.Capabilities(context.Background())
	for _, p := range c.Providers {
		if p.Provider == "testprov" || p.Provider == "nokey" {
			t.Fatalf("offered %s: %+v", p.Provider, c)
		}
	}
	probes := r.Probes(context.Background(), false)
	byName := map[string]ProviderProbe{}
	for _, p := range probes {
		byName[p.Provider] = p
	}
	if p := byName["testprov"]; p.Status != ProbeAuthFailed || p.HTTPStatus != 401 || len(p.Models) != 0 {
		t.Fatalf("testprov probe = %+v", p)
	}
	if p := byName["nokey"]; p.Status != ProbeNoKey || p.KeyEnv != "MISSING_API_KEY" {
		t.Fatalf("nokey probe = %+v", p)
	}
	if p := byName["local"]; p.Status != ProbeUnreachable {
		t.Fatalf("local probe = %+v", p)
	}
	// The key server saw it once per probe; the keyless provider was never called.
	if calls.Load() != 1 {
		t.Fatalf("calls = %d", calls.Load())
	}
	out, _ := json.Marshal(map[string]any{"caps": c, "probes": probes})
	if strings.Contains(string(out), badKey) || strings.Contains(string(out), "invalid key") {
		t.Fatalf("key or body leaked: %s", out)
	}
}

func TestProbeStatuses(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
		want string
	}{
		{http.StatusForbidden, "", ProbeAuthFailed},
		{http.StatusTooManyRequests, "", ProbeRateLimited},
		{http.StatusInternalServerError, "", ProbeError},
		{http.StatusOK, "not json", ProbeError},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.code)
			fmt.Fprint(w, tc.body)
		}))
		r := newTestRunner(srv.URL)
		delete(r.Providers, "local")
		p := r.Probes(context.Background(), true)[0]
		srv.Close()
		if p.Status != tc.want || p.HTTPStatus != tc.code {
			t.Errorf("%d: probe = %+v, want %s", tc.code, p, tc.want)
		}
		r.ProbeModels = true
		if offered := len(r.Capabilities(context.Background()).Providers) == 1; offered != (tc.want == ProbeRateLimited) {
			t.Errorf("%d: offered = %v", tc.code, offered)
		}
	}
}

func TestChatModelsCaps(t *testing.T) {
	var ids []string
	for i := 0; i < MaxProbeModels+10; i++ {
		ids = append(ids, fmt.Sprintf("m-%03d", i))
	}
	ids = append(ids, "nv-embedqa-e5-v5", "playai-tts", "dall-e-3", "", "z/model:free")
	models, total := chatModels(ids)
	if total != MaxProbeModels+11 || len(models) != MaxProbeModels || models[0] != "z/model:free" || models[1] != "m-000" {
		t.Fatalf("total %d models %d first %q", total, len(models), models[0])
	}
}
