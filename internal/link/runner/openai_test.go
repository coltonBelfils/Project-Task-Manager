package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "testkey-0123456789abcdef"

type gotRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCallID string          `json:"tool_call_id"`
		ToolCalls  []struct {
			ID           string          `json:"id"`
			ExtraContent json.RawMessage `json:"extra_content"`
		} `json:"tool_calls"`
	} `json:"messages"`
	Tools           []json.RawMessage `json:"tools"`
	ReasoningEffort string            `json:"reasoning_effort"`
	MaxTokens       int               `json:"max_tokens"`
	header          http.Header
	ctx             context.Context
}

func (g gotRequest) last() (role, content string) {
	m := g.Messages[len(g.Messages)-1]
	return m.Role, contentText(m.Content)
}

func (g gotRequest) hasMessage(role, substr string) bool {
	for _, m := range g.Messages {
		if m.Role == role && strings.Contains(contentText(m.Content), substr) {
			return true
		}
	}
	return false
}

// mockAPI answers chat requests with handle(n, request) where n counts from 1.
func mockAPI(t *testing.T, handle func(n int, req gotRequest, w http.ResponseWriter)) (*httptest.Server, *int32) {
	t.Helper()
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var req gotRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req.header = r.Header.Clone()
		req.ctx = r.Context()
		handle(int(atomic.AddInt32(&n, 1)), req, w)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func reply(w http.ResponseWriter, content string, calls ...string) {
	msg := map[string]any{"role": "assistant", "content": content}
	if content == "" {
		msg["content"] = nil
	}
	if len(calls) > 0 {
		var tcs []map[string]any
		for i := 0; i+1 < len(calls); i += 2 {
			tcs = append(tcs, map[string]any{
				"id": fmt.Sprintf("c%d", i), "type": "function",
				"function": map[string]any{"name": calls[i], "arguments": calls[i+1]},
			})
		}
		msg["tool_calls"] = tcs
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model":   "served-model",
		"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": msg}},
		"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 10, "prompt_tokens_details": map[string]any{"cached_tokens": 40}},
	})
}

func newTestRunner(base string) *OpenAICompatRunner {
	r := NewOpenAICompatRunner(map[string]OpenAIProvider{
		"testprov": {Provider: "testprov", BaseURL: base + "/v1", KeyEnv: "TESTPROV_API_KEY", Headers: map[string]string{"X-Title": "ptm"}},
		"local":    {Provider: "local", BaseURL: "http://127.0.0.1:1/v1"},
	})
	r.LookupKey = func(env string) (string, bool) {
		if env == "TESTPROV_API_KEY" {
			return testKey, true
		}
		return "", false
	}
	r.RetryBase = time.Millisecond
	return r
}

func launchWait(t *testing.T, r *OpenAICompatRunner, spec LaunchSpec) RunStatus {
	t.Helper()
	h, err := r.Launch(context.Background(), spec)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := r.Wait(ctx, h)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	return st
}

func assertNoKey(t *testing.T, st RunStatus) {
	t.Helper()
	b, _ := json.Marshal(st)
	if strings.Contains(string(b), testKey) {
		t.Fatalf("API key leaked into status: %s", b)
	}
}

func TestOpenAIChatModeUsageAndHeaders(t *testing.T) {
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		if got := req.header.Get("Authorization"); got != "Bearer "+testKey {
			t.Errorf("Authorization = %q", got)
		}
		if req.header.Get("X-Title") != "ptm" {
			t.Errorf("preset header missing")
		}
		if req.Model != "m1" || len(req.Tools) != 0 || req.ReasoningEffort != "low" || req.MaxTokens != 50 {
			t.Errorf("request = %+v", req)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "m1-2026",
			"choices": []any{map[string]any{"message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "pong"}}}}},
			"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 3, "prompt_tokens_details": map[string]any{"cached_tokens": 2}, "cost": 0.25},
		})
	})
	r := newTestRunner(srv.URL)
	st := launchWait(t, r, LaunchSpec{Provider: "testprov", Model: "m1", Prompt: "ping",
		Options: map[string]string{OptMode: "chat", OptReasoningEffort: "low", OptMaxTokens: "50"}})
	if st.State != StateSucceeded || st.Excerpt != "pong" {
		t.Fatalf("status = %+v", st)
	}
	u := st.Usage
	if u == nil || u.InputTokens != 10 || u.CachedTokens != 2 || u.OutputTokens != 3 || u.Requests != 1 ||
		u.Model != "m1" || u.Provider != "testprov" || u.Effort != "low" || u.CostUSD == nil || *u.CostUSD != 0.25 {
		t.Fatalf("usage = %+v", u)
	}
}

// The provider echoes the name of what actually served the request: a dated snapshot
// (x-2025-01-01) or a prefixed id. The run was launched on a configured slug, which pricing
// and reports group by, so Inspect must report that slug, never the echoed name (PTM-457).
func TestOpenAIUsageKeepsConfiguredModelSlug(t *testing.T) {
	srv, _ := mockAPI(t, func(_ int, req gotRequest, w http.ResponseWriter) {
		if req.Model != "x" {
			t.Errorf("request model = %q, want the configured slug x", req.Model)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "x-2025-01-01",
			"choices": []any{map[string]any{"message": map[string]any{"content": "pong"}}},
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2},
		})
	})
	r := newTestRunner(srv.URL)
	st := launchWait(t, r, LaunchSpec{Provider: "testprov", Model: "x", Prompt: "ping",
		Options: map[string]string{OptMode: "chat"}})
	if st.State != StateSucceeded {
		t.Fatalf("status = %+v", st)
	}
	if u := st.Usage; u == nil || u.Model != "x" || u.Requests != 1 {
		t.Fatalf("usage = %+v, want Model x", u)
	}
}

func TestOpenAIWorkerLoopEditsWorktree(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		role, content := req.last()
		switch n {
		case 1:
			if req.Messages[0].Role != "system" || !req.hasMessage("user", "Change hello") || len(req.Tools) != 6 {
				t.Errorf("first request: %d messages, %d tools", len(req.Messages), len(req.Tools))
			}
			reply(w, "", "read_file", `{"path":"a.txt"}`)
		case 2:
			if role != "tool" || !strings.Contains(content, "hello world") {
				t.Errorf("read_file result = %q %q", role, content)
			}
			reply(w, "editing", "edit_file", `{"path":"a.txt","old_text":"hello","new_text":"goodbye"}`,
				"write_file", `{"path":"../evil.txt","content":"x"}`,
				"write_file", `{"path":"escape/evil.txt","content":"x"}`,
				"read_file", `{"path":".git/config"}`)
		case 3:
			if !req.hasMessage("tool", "edited a.txt") || !req.hasMessage("tool", "outside the worktree") ||
				!req.hasMessage("tool", "leads outside the worktree") || !req.hasMessage("tool", ".git is off limits") {
				t.Errorf("tool results missing: %+v", req.Messages)
			}
			reply(w, "", "write_file", `{"path":"sub/new.txt","content":"n"}`, "search", `{"pattern":"good.ye"}`)
		case 4:
			if !req.hasMessage("tool", "a.txt:1: goodbye world") {
				t.Errorf("search result missing")
			}
			reply(w, "", "finish", `{"outcome":"done","report":"replaced hello"}`)
		default:
			t.Errorf("unexpected request %d", n)
			reply(w, "?")
		}
	})
	r := newTestRunner(srv.URL)
	st := launchWait(t, r, LaunchSpec{Provider: "testprov", Model: "m", Prompt: "Change hello to goodbye in a.txt", RepoPath: dir})
	if st.State != StateSucceeded {
		t.Fatalf("status = %+v", st)
	}
	if !strings.Contains(st.Excerpt, "replaced hello") || !strings.Contains(st.Excerpt, "files: a.txt, sub/new.txt") {
		t.Fatalf("excerpt = %q", st.Excerpt)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(b) != "goodbye world\n" {
		t.Fatalf("a.txt = %q", b)
	}
	for _, p := range []string{filepath.Join(filepath.Dir(dir), "evil.txt"), filepath.Join(outside, "evil.txt")} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s was written outside the worktree", p)
		}
	}
	if u := st.Usage; u == nil || u.Requests != 4 || u.InputTokens != 240 || u.CachedTokens != 160 || u.OutputTokens != 40 {
		t.Fatalf("usage = %+v", st.Usage)
	}
}

// Gemini's OpenAI-compatible endpoint returns tool calls with
// extra_content.google.thought_signature and rejects the next request unless
// the assistant message echoes it back unchanged (PTM-406).
func TestOpenAIToolCallExtraContentRoundTrips(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const extra = `{"google":{"thought_signature":"c2lnLTEyMw=="}}`
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		switch n {
		case 1:
			msg := map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "c0", "type": "function", "extra_content": json.RawMessage(extra),
					"function": map[string]any{"name": "read_file", "arguments": `{"path":"a.txt"}`}},
				map[string]any{"id": "c1", "type": "function",
					"function": map[string]any{"name": "list_files", "arguments": `{}`}},
			}}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls", "message": msg}},
			})
		case 2:
			found := false
			for _, m := range req.Messages {
				if m.Role != "assistant" {
					continue
				}
				for _, tc := range m.ToolCalls {
					switch tc.ID {
					case "c0":
						found = true
						if string(tc.ExtraContent) != extra {
							t.Errorf("extra_content = %s, want %s", tc.ExtraContent, extra)
						}
					case "c1":
						if tc.ExtraContent != nil {
							t.Errorf("c1 gained extra_content %s", tc.ExtraContent)
						}
					}
				}
			}
			if !found {
				t.Errorf("assistant tool call c0 not echoed: %+v", req.Messages)
			}
			reply(w, "", "finish", `{"outcome":"done","report":"ok"}`)
		default:
			t.Errorf("unexpected request %d", n)
			reply(w, "?")
		}
	})
	st := launchWait(t, newTestRunner(srv.URL), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "read a.txt", RepoPath: dir})
	if st.State != StateSucceeded {
		t.Fatalf("status = %+v", st)
	}
}

func TestOpenAIWorkerEscalateAndNoFinish(t *testing.T) {
	dir := t.TempDir()
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		if req.Model == "esc" {
			reply(w, "", "finish", `{"outcome":"escalate","report":"tests need a database"}`)
			return
		}
		if len(req.Messages) > 2 && !req.hasMessage("user", "You have not called finish") {
			t.Errorf("no nudge before request %d", n)
		}
		reply(w, "I think it is done.")
	})
	r := newTestRunner(srv.URL)
	st := launchWait(t, r, LaunchSpec{Provider: "testprov", Model: "esc", Prompt: "p", RepoPath: dir})
	if st.State != StateFailed || st.Error != "the worker escalated" || !strings.Contains(st.Excerpt, "database") {
		t.Fatalf("escalate status = %+v", st)
	}
	st = launchWait(t, r, LaunchSpec{Provider: "testprov", Model: "chatty", Prompt: "p", RepoPath: dir})
	if st.State != StateFailed || !strings.Contains(st.Error, "without calling finish") || st.Usage.Requests != 3 {
		t.Fatalf("no-finish status = %+v", st)
	}
}

// Providers that leave tool_call.id out must not get a history in which two assistant
// messages carry the same id: the runner makes ids up once per run (PTM-456), so the second
// turn's history names the first turn's call uniquely and its tool messages answer it.
func TestOpenAISyntheticToolCallIDsUniqueAcrossTurns(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noID := func(w http.ResponseWriter, name, args string) {
		msg := map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": name, "arguments": args}},
		}}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls", "message": msg}},
		})
	}
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		switch n {
		case 1:
			noID(w, "read_file", `{"path":"a.txt"}`)
		case 2:
			// Turn 2's history: the assistant message carries one id, the tool message
			// answers it, and no other message reuses that id.
			var ids []string
			answered := map[string]int{}
			for _, m := range req.Messages {
				if m.Role == "assistant" {
					if len(m.ToolCalls) != 1 {
						t.Errorf("request 2: assistant message with %d tool calls", len(m.ToolCalls))
						continue
					}
					if id := m.ToolCalls[0].ID; id == "" {
						t.Error("request 2: the runner sent an empty tool_call id")
					} else {
						ids = append(ids, id)
					}
				}
				if m.Role == "tool" {
					if m.ToolCallID == "" {
						t.Error("request 2: a tool message with no tool_call_id")
					}
					answered[m.ToolCallID]++
					if !strings.Contains(contentText(m.Content), "hi") {
						t.Errorf("request 2: read_file answer = %q", contentText(m.Content))
					}
				}
			}
			if len(ids) != 1 {
				t.Fatalf("request 2: %d synthetic ids: %v", len(ids), ids)
			}
			if answered[ids[0]] != 1 {
				t.Errorf("request 2: id %s answered %d times (history: %+v)", ids[0], answered[ids[0]], req.Messages)
			}
			noID(w, "write_file", `{"path":"b.txt","content":"b"}`)
		case 3:
			// Turn 3's history: turn 1's and turn 2's ids are distinct and each answered once.
			var calls []string
			answered := map[string]int{}
			for _, m := range req.Messages {
				if m.Role == "assistant" {
					for _, tc := range m.ToolCalls {
						calls = append(calls, tc.ID)
					}
				}
				if m.Role == "tool" {
					answered[m.ToolCallID]++
				}
			}
			if len(calls) != 2 || calls[0] == "" || calls[0] == calls[1] {
				t.Fatalf("request 3: tool call ids = %v, want two distinct non-empty ids", calls)
			}
			for _, id := range calls {
				if answered[id] != 1 {
					t.Errorf("request 3: id %s answered %d times", id, answered[id])
				}
			}
			reply(w, "", "finish", `{"outcome":"done","report":"ids stayed unique"}`)
		default:
			t.Errorf("unexpected request %d", n)
			reply(w, "?")
		}
	})
	st := launchWait(t, newTestRunner(srv.URL), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "read a.txt", RepoPath: dir})
	if st.State != StateSucceeded {
		t.Fatalf("status = %+v", st)
	}
}

// A resumed leg carries on the run's counter, so ids made up before the resume stay unique
// too (PTM-456).
func TestOpenAISyntheticToolCallIDsUniqueAcrossResumes(t *testing.T) {
	noID := func(w http.ResponseWriter, name, args string) {
		msg := map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": name, "arguments": args}},
		}}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls", "message": msg}},
		})
	}
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		// Every history must name each tool call once, with distinct non-empty ids.
		checkIDs := func(where string) {
			calls := []string{}
			answered := map[string]int{}
			for _, m := range req.Messages {
				if m.Role == "assistant" {
					for _, tc := range m.ToolCalls {
						calls = append(calls, tc.ID)
					}
				}
				if m.Role == "tool" {
					answered[m.ToolCallID]++
				}
			}
			seen := map[string]bool{}
			for _, id := range calls {
				if id == "" {
					t.Errorf("%s: an empty tool call id in the history", where)
				}
				if seen[id] {
					t.Errorf("%s: tool call id %s repeats in the history", where, id)
				}
				seen[id] = true
				if answered[id] != 1 {
					t.Errorf("%s: id %s answered %d times", where, id, answered[id])
				}
			}
		}
		switch n {
		case 1: // first leg, turn 1: an id-less tool call
			noID(w, "write_file", `{"path":"a.txt","content":"one"}`)
		case 2: // first leg, turn 2: finish
			reply(w, "", "finish", `{"outcome":"done","report":"first"}`)
		case 3: // resumed leg, turn 1: the first leg's id is still unique and answered
			checkIDs("resumed request")
			if !req.hasMessage("user", "go on") {
				t.Errorf("resumed request lacks the delivered message")
			}
			noID(w, "write_file", `{"path":"a.txt","content":"two"}`)
		case 4: // resumed leg, turn 2: both legs' ids, still distinct and each answered once
			checkIDs("second resumed request")
			reply(w, "", "finish", `{"outcome":"done","report":"still unique"}`)
		default:
			t.Errorf("unexpected request %d", n)
			reply(w, "?")
		}
	})
	r := newTestRunner(srv.URL)
	h, err := r.Launch(context.Background(), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if st, err := r.Wait(ctx, h); err != nil || st.State != StateSucceeded {
		t.Fatalf("first leg = %+v, %v", st, err)
	}
	if err := r.Deliver(ctx, h, "go on"); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if st, err := r.Wait(ctx, h); err != nil || st.State != StateSucceeded {
		t.Fatalf("resumed leg = %+v, %v", st, err)
	}
}

func TestClassifyAPIError(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	hdr := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i+1 < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}
	cases := []struct {
		name        string
		status      int
		h           http.Header
		body        string
		cat         string
		rateLimited bool
		transient   bool
		retryAfter  time.Duration
	}{
		{"429 retry-after", 429, hdr("Retry-After", "7"), `{"error":{"message":"Rate limit reached","type":"rate_limit_exceeded"}}`, "rate_limit", true, false, 7 * time.Second},
		{"429 groq reset header", 429, hdr("X-Ratelimit-Reset-Tokens", "1m30s", "X-Ratelimit-Reset-Requests", "2s"), `{"error":{"message":"Rate limit reached for model on tokens per minute (TPM)"}}`, "rate_limit", true, false, 90 * time.Second},
		{"429 quota", 429, nil, `{"error":{"message":"You exceeded your current quota","type":"insufficient_quota"}}`, "quota_exceeded", true, false, 0},
		{"429 gemini exhausted", 429, nil, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded for metric"}}`, "quota_exceeded", true, false, 0},
		{"413 tpm overflow", 413, nil, `{"error":{"message":"Request too large for model: Limit 8000, Requested 9500","type":"tokens","code":"rate_limit_exceeded"}}`, "request_too_large", true, false, 0},
		{"402 payment", 402, nil, `{"error":{"message":"Insufficient credits"}}`, "billing_error", true, false, 0},
		{"zai 1302", 429, nil, `{"error":{"code":"1302","message":"High concurrency usage"}}`, "concurrency_limit", true, true, 0},
		{"zai 1305 numeric", 429, nil, `{"error":{"code":1305,"message":"busy"}}`, "concurrency_limit", true, true, 0},
		{"openrouter 200 error", 200, hdr("X-RateLimit-Reset", fmt.Sprint(now.Add(time.Minute).UnixMilli())), `{"error":{"code":429,"message":"Rate limit exceeded: free-models-per-min"}}`, "rate_limit", true, false, time.Minute},
		{"500", 500, nil, `{"error":{"message":"internal"}}`, "server_error", false, true, 0},
		{"503", 503, nil, `upstream unavailable`, "overloaded", false, true, 0},
		{"401", 401, nil, `{"error":{"message":"Invalid API key"}}`, "auth_error", false, false, 0},
		{"410 eol model", 410, nil, `{"error":"model is end of life"}`, "model_not_found", false, false, 0},
		{"cloudflare daily", 429, nil, `{"errors":[{"code":4006,"message":"you have used up your daily free allocation of 10,000 neurons"}]}`, "quota_exceeded", true, false, 0},
		{"400", 400, nil, `{"error":{"message":"bad field"}}`, "bad_request", false, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := c.h
			if h == nil {
				h = http.Header{}
			}
			e := classifyAPIError(c.status, h, []byte(c.body), now, Redact)
			if e.Category != c.cat || e.RateLimited != c.rateLimited || e.Transient != c.transient || e.RetryAfter != c.retryAfter {
				t.Fatalf("got %+v", e)
			}
		})
	}
}

func TestOpenAIRateLimitStopsRunWithResumeAtAndNoKey(t *testing.T) {
	srv, n := mockAPI(t, func(_ int, _ gotRequest, w http.ResponseWriter) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(429)
		fmt.Fprintf(w, `{"error":{"message":"limit for key %s reached; Authorization: Bearer %s"}}`, testKey, testKey)
	})
	r := newTestRunner(srv.URL)
	before := time.Now()
	st := launchWait(t, r, LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: t.TempDir()})
	if st.State != StateRateLimited || !strings.HasPrefix(st.Error, "rate_limit (HTTP 429)") {
		t.Fatalf("status = %+v", st)
	}
	resume, err := time.Parse(time.RFC3339, st.ResumeAt)
	if err != nil || resume.Before(before.Add(59*time.Minute)) || resume.After(time.Now().Add(61*time.Minute)) {
		t.Fatalf("resume_at = %q", st.ResumeAt)
	}
	if atomic.LoadInt32(n) != 1 {
		t.Fatalf("a long Retry-After was retried in the run: %d requests", *n)
	}
	assertNoKey(t, st)
}

func TestOpenAIRetriesTransientAndConcurrency(t *testing.T) {
	srv, n := mockAPI(t, func(n int, _ gotRequest, w http.ResponseWriter) {
		switch n {
		case 1:
			w.WriteHeader(500)
			fmt.Fprint(w, `{"error":{"message":"oops"}}`)
		case 2:
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"code":"1302","message":"concurrency"}}`)
		default:
			reply(w, "ok")
		}
	})
	r := newTestRunner(srv.URL)
	st := launchWait(t, r, LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", Options: map[string]string{OptMode: "chat"}})
	if st.State != StateSucceeded || atomic.LoadInt32(n) != 3 || st.Usage.Requests != 1 {
		t.Fatalf("status = %+v after %d requests", st, *n)
	}

	srv2, _ := mockAPI(t, func(int, gotRequest, http.ResponseWriter) {})
	srv2.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(502)
		fmt.Fprint(w, "bad gateway")
	})
	r2 := newTestRunner(srv2.URL)
	r2.MaxRetries = 1
	st = launchWait(t, r2, LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", Options: map[string]string{OptMode: "chat"}})
	if st.State != StateFailed || !strings.Contains(st.Error, "server_error (HTTP 502)") {
		t.Fatalf("status = %+v", st)
	}
}

func TestOpenAIHardCancelAndTimeout(t *testing.T) {
	arrived := make(chan struct{}, 4)
	srv, _ := mockAPI(t, func(_ int, req gotRequest, w http.ResponseWriter) {
		arrived <- struct{}{}
		select { // only the client giving up ends this
		case <-req.ctx.Done():
		case <-time.After(30 * time.Second):
			t.Error("the client never gave up")
		}
	})
	r := newTestRunner(srv.URL)
	h, err := r.Launch(context.Background(), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	<-arrived
	if st, _ := r.Inspect(context.Background(), h); st.State != StateRunning {
		t.Fatalf("in flight state = %+v", st)
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.Cancel(ctx, h, ""); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("cancel took %s", time.Since(start))
	}
	if st, _ := r.Inspect(context.Background(), h); st.State != StateCancelled {
		t.Fatalf("after cancel = %+v", st)
	}
	if err := r.Deliver(context.Background(), h, "more"); err == nil {
		t.Fatal("Deliver to a finished run succeeded")
	}

	st := launchWait(t, r, LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: t.TempDir(), TimeoutSec: 1})
	if st.State != StateTimedOut {
		t.Fatalf("timeout status = %+v", st)
	}
}

func TestOpenAIDeliverReachesModel(t *testing.T) {
	release := make(chan struct{})
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		if n == 1 {
			<-release
			reply(w, "", "list_files", `{}`)
			return
		}
		if !req.hasMessage("user", "also update the README") {
			t.Errorf("delivered message missing from request %d", n)
		}
		reply(w, "", "finish", `{"outcome":"done","report":"ok"}`)
	})
	r := newTestRunner(srv.URL)
	h, err := r.Launch(context.Background(), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Deliver(context.Background(), h, "also update the README"); err != nil {
		t.Fatal(err)
	}
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if st, err := r.Wait(ctx, h); err != nil || st.State != StateSucceeded {
		t.Fatalf("status = %+v, %v", st, err)
	}
}

// A worker run that called finish "done" resumes when ptm delivers a verify failure: same
// handle, same conversation (finish answered), the failure as a new user message (PTM-437).
func TestOpenAIDeliverResumesFinishedWorker(t *testing.T) {
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		switch n {
		case 1:
			reply(w, "", "write_file", `{"path":"a.txt","content":"one"}`, "finish", `{"outcome":"done","report":"first"}`)
		case 2:
			if !req.hasMessage("user", "ptm verification failed") {
				t.Errorf("resumed request lacks the verify failure")
			}
			if !req.hasMessage("tool", "Finish received") || !req.hasMessage("user", "the task prompt") {
				t.Errorf("resumed request lost the conversation")
			}
			answered := map[string]bool{}
			for _, m := range req.Messages {
				if m.Role == "tool" {
					answered[m.ToolCallID] = true
				}
				for _, tc := range m.ToolCalls {
					defer func(id string) {
						if !answered[id] {
							t.Errorf("tool call %s has no answer", id)
						}
					}(tc.ID)
				}
			}
			reply(w, "", "finish", `{"outcome":"done","report":"second"}`)
		default:
			t.Errorf("unexpected request %d", n)
			reply(w, "", "finish", `{"outcome":"done","report":"extra"}`)
		}
	})
	r := newTestRunner(srv.URL)
	h, err := r.Launch(context.Background(), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "the task prompt", RepoPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if st, err := r.Wait(ctx, h); err != nil || st.State != StateSucceeded || !strings.Contains(st.Excerpt, "first") {
		t.Fatalf("first leg = %+v, %v", st, err)
	}
	if err := r.Deliver(ctx, h, "ptm verification failed (attempt 1 of 3)"); err != nil {
		t.Fatalf("Deliver to a finished worker: %v", err)
	}
	st, err := r.Wait(ctx, h)
	if err != nil || st.State != StateSucceeded || !strings.Contains(st.Excerpt, "second") || !strings.Contains(st.Excerpt, "a.txt") {
		t.Fatalf("resumed leg = %+v, %v", st, err)
	}
	if st.Usage == nil || st.Usage.Requests != 2 {
		t.Fatalf("usage across legs = %+v", st.Usage)
	}

	// A failed (escalated) worker does not resume.
	srv2, _ := mockAPI(t, func(_ int, _ gotRequest, w http.ResponseWriter) {
		reply(w, "", "finish", `{"outcome":"escalate","report":"cannot"}`)
	})
	r2 := newTestRunner(srv2.URL)
	h2, err := r2.Launch(context.Background(), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := r2.Wait(ctx, h2); st.State != StateFailed {
		t.Fatalf("escalated = %+v", st)
	}
	if err := r2.Deliver(ctx, h2, "try again"); err == nil {
		t.Fatal("Deliver resumed an escalated run")
	}
}

func TestOpenAILaunchValidationAndBaseURLOverride(t *testing.T) {
	var gotAuth atomic.Value
	srv, _ := mockAPI(t, func(_ int, req gotRequest, w http.ResponseWriter) {
		gotAuth.Store(req.header.Get("Authorization"))
		reply(w, "local ok")
	})
	r := newTestRunner("http://127.0.0.1:1")
	bad := []LaunchSpec{
		{Provider: "nope", Model: "m", Prompt: "p"},
		{Provider: "testprov", Prompt: "p"},
		{Provider: "testprov", Model: "m"},
		{Provider: "testprov", Model: "m", Prompt: "p", Options: map[string]string{OptMode: "chat", OptBaseURL: srv.URL + "/v1"}},
		{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: filepath.Join(t.TempDir(), "missing")},
	}
	for i, spec := range bad {
		if _, err := r.Launch(context.Background(), spec); err == nil {
			t.Errorf("bad spec %d launched", i)
		}
	}
	r.LookupKey = func(string) (string, bool) { return "", false }
	if _, err := r.Launch(context.Background(), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", Options: map[string]string{OptMode: "chat"}}); err == nil {
		t.Error("launched without a key")
	}
	st := launchWait(t, r, LaunchSpec{Provider: "local", Model: "llama", Prompt: "p", Options: map[string]string{OptMode: "chat", OptBaseURL: srv.URL + "/v1"}})
	if st.State != StateSucceeded || gotAuth.Load() != "" {
		t.Fatalf("local override: %+v auth=%q", st, gotAuth.Load())
	}
}

func TestOpenAICapabilities(t *testing.T) {
	r := newTestRunner("http://127.0.0.1:1")
	r.Providers["nokey"] = OpenAIProvider{Provider: "nokey", BaseURL: "https://x/v1", KeyEnv: "MISSING_API_KEY"}
	c := r.Capabilities(context.Background())
	if !c.Available || c.Adapter != AdapterOpenAICompat || c.CancelMode != CancelHardKill || len(c.Providers) != 2 ||
		c.Providers[0].Provider != "local" || c.Providers[1].Provider != "testprov" {
		t.Fatalf("capabilities = %+v", c)
	}
	if st, _ := r.Inspect(context.Background(), Handle{Adapter: AdapterOpenAICompat, ExternalID: "gone"}); st.State != StateMissing {
		t.Fatalf("unknown handle = %+v", st)
	}
}

func TestWorktreeToolsRunCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FOO_API_KEY", "should-not-leak")
	var guarded [][]string
	var mu sync.Mutex
	r := &OpenAICompatRunner{CommandGuard: func(argv []string) error {
		mu.Lock()
		guarded = append(guarded, argv)
		mu.Unlock()
		if argv[0] == "rm" {
			return errors.New("destructive")
		}
		return nil
	}, UnconfinedCommands: true}
	w, err := newWorktreeTools(dir, r)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := w.call(context.Background(), "run_command", `{"argv":["sh","-c","echo key=${FOO_API_KEY:-none}; pwd; exit 3"]}`)
	if !strings.Contains(out, "exit 3") || !strings.Contains(out, "key=none") || strings.Contains(out, "should-not-leak") {
		t.Fatalf("run_command output = %q", out)
	}
	if real, _ := filepath.EvalSymlinks(dir); !strings.Contains(out, real) && !strings.Contains(out, dir) {
		t.Fatalf("command did not run in the worktree: %q", out)
	}
	out, _ = w.call(context.Background(), "run_command", `{"argv":["rm","-rf","."]}`)
	if !strings.Contains(out, "refused: destructive") {
		t.Fatalf("rm output = %q", out)
	}
	if len(guarded) != 2 {
		t.Fatalf("guard saw %v", guarded)
	}

	noCmd, _ := newWorktreeTools(dir, &OpenAICompatRunner{})
	if len(noCmd.definitions()) != 6 {
		t.Fatal("run_command offered without a guard")
	}
	if out, _ := noCmd.call(context.Background(), "run_command", `{"argv":["true"]}`); !strings.Contains(out, "not available") {
		t.Fatalf("unguarded run_command = %q", out)
	}
}

func TestWorktreeToolsReadAndEdit(t *testing.T) {
	dir := t.TempDir()
	var sb strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&sb, "line %d\n", i)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	w, _ := newWorktreeTools(dir, &OpenAICompatRunner{})
	out, _ := w.call(context.Background(), "read_file", `{"path":"f.txt","start_line":5,"max_lines":2}`)
	if out != "line 5\nline 6\n\n[lines 5-6 of 30; read on with start_line 7]" {
		t.Fatalf("read_file = %q", out)
	}
	out, _ = w.call(context.Background(), "edit_file", `{"path":"f.txt","old_text":"line 1","new_text":"L1"}`)
	if !strings.Contains(out, "occurs") {
		t.Fatalf("ambiguous edit = %q", out)
	}
	out, _ = w.call(context.Background(), "edit_file", `{"path":"f.txt","old_text":"line 30\n","new_text":"end\n"}`)
	if !strings.HasPrefix(out, "edited") {
		t.Fatalf("edit = %q", out)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "f.txt")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("edit changed mode to %v", fi.Mode().Perm())
	}
	if out, _ := w.call(context.Background(), "nope", `{}`); !strings.Contains(out, "unknown tool") {
		t.Fatalf("unknown tool = %q", out)
	}
	if out, _ := w.call(context.Background(), "read_file", `{"path":"/etc/passwd"}`); !strings.Contains(out, "outside the worktree") {
		t.Fatalf("absolute path = %q", out)
	}
}

// A message that arrives while the run's last request is being answered is read when the run
// resumes, before the message that resumes it (PTM-458).
func TestOpenAIDeliverKeepsMessageQueuedAsTheLegEnded(t *testing.T) {
	asked, release := make(chan struct{}), make(chan struct{})
	srv, _ := mockAPI(t, func(n int, req gotRequest, w http.ResponseWriter) {
		if n == 1 {
			close(asked)
			<-release
		} else {
			var users []string
			for _, m := range req.Messages {
				if m.Role == "user" {
					users = append(users, contentText(m.Content))
				}
			}
			if n != 2 || len(users) != 3 || users[1] != "queued late" || users[2] != "verification failed" {
				t.Errorf("request %d has user messages %q", n, users)
			}
		}
		reply(w, "", "finish", `{"outcome":"done","report":"ok"}`)
	})
	r := newTestRunner(srv.URL)
	h, err := r.Launch(context.Background(), LaunchSpec{Provider: "testprov", Model: "m", Prompt: "p", RepoPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	<-asked
	if err := r.Deliver(ctx, h, "queued late"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if st, err := r.Wait(ctx, h); err != nil || st.State != StateSucceeded {
		t.Fatalf("first leg = %+v, %v", st, err)
	}
	if err := r.Deliver(ctx, h, "verification failed"); err != nil {
		t.Fatal(err)
	}
	if st, err := r.Wait(ctx, h); err != nil || st.State != StateSucceeded || st.Usage == nil || st.Usage.Requests != 2 {
		t.Fatalf("resumed leg = %+v, %v", st, err)
	}
}
