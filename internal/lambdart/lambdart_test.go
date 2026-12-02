package lambdart

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func funcURLEvent(method, path, query, body string, b64 bool, headers map[string]string) Event {
	var ev Event
	ev.Version = "2.0"
	ev.RawPath = path
	ev.RawQueryString = query
	ev.Headers = headers
	ev.Body = body
	ev.IsBase64Encoded = b64
	ev.RequestContext.DomainName = "abc.lambda-url.us-east-1.on.aws"
	ev.RequestContext.HTTP.Method = method
	ev.RequestContext.HTTP.Path = path
	ev.RequestContext.HTTP.SourceIP = "203.0.113.7"
	return ev
}

func TestToRequest(t *testing.T) {
	ev := funcURLEvent("PUT", "/admin/db", "replace=1&x=y", base64.StdEncoding.EncodeToString([]byte{0x1f, 0x8b, 0x00}), true,
		map[string]string{"authorization": "Bearer t", "content-type": "application/gzip", "host": "ptm.example"})
	ev.Cookies = []string{"a=1", "b=2"}
	req, err := ToRequest(context.Background(), ev)
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != "PUT" || req.URL.Path != "/admin/db" || req.URL.Query().Get("replace") != "1" {
		t.Fatalf("bad request line: %s %s", req.Method, req.URL)
	}
	if req.Host != "ptm.example" || req.Header.Get("Authorization") != "Bearer t" || req.Header.Get("Cookie") != "a=1; b=2" {
		t.Fatalf("bad headers: host=%q %v", req.Host, req.Header)
	}
	body, _ := io.ReadAll(req.Body)
	if string(body) != "\x1f\x8b\x00" || req.ContentLength != 3 {
		t.Fatalf("body = %q len=%d", body, req.ContentLength)
	}
	if req.RemoteAddr != "203.0.113.7:0" {
		t.Fatalf("RemoteAddr = %q", req.RemoteAddr)
	}

	if _, err := ToRequest(context.Background(), Event{}); err == nil {
		t.Fatal("expected error for a non Function URL event")
	}
	bad := funcURLEvent("POST", "/", "", "%%%", true, nil)
	if _, err := ToRequest(context.Background(), bad); err == nil {
		t.Fatal("expected base64 error")
	}
}

func TestFromRecorder(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Add("Vary", "A")
			w.Header().Add("Vary", "B")
			http.SetCookie(w, &http.Cookie{Name: "c", Value: "1"})
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/bin":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write([]byte{0x1f, 0x8b, 0xff})
		case "/empty":
			w.WriteHeader(http.StatusAccepted)
		}
	})
	resp, err := Serve(context.Background(), h, funcURLEvent("GET", "/json", "", "", false, nil))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 201 || resp.Body != `{"ok":true}` || resp.IsBase64Encoded {
		t.Fatalf("json response = %+v", resp)
	}
	if resp.Headers["Vary"] != "A, B" || len(resp.Cookies) != 1 || resp.Cookies[0] != "c=1" {
		t.Fatalf("headers/cookies = %v %v", resp.Headers, resp.Cookies)
	}

	resp, _ = Serve(context.Background(), h, funcURLEvent("GET", "/bin", "", "", false, nil))
	if !resp.IsBase64Encoded || resp.Body != base64.StdEncoding.EncodeToString([]byte{0x1f, 0x8b, 0xff}) {
		t.Fatalf("binary response = %+v", resp)
	}
	resp, _ = Serve(context.Background(), h, funcURLEvent("POST", "/empty", "", "", false, nil))
	if resp.StatusCode != 202 || resp.Body != "" || resp.IsBase64Encoded {
		t.Fatalf("empty response = %+v", resp)
	}
}

// fakeRuntime emulates the Lambda Runtime API.
type fakeRuntime struct {
	mu        sync.Mutex
	events    [][]byte
	next      int
	responses map[string]Response
	errors    map[string]errorPayload
	initErr   *errorPayload
	done      chan struct{}
	want      int
}

func newFakeRuntime(want int, events ...[]byte) (*fakeRuntime, *httptest.Server) {
	f := &fakeRuntime{events: events, responses: map[string]Response{}, errors: map[string]errorPayload{}, done: make(chan struct{}), want: want}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /2018-06-01/runtime/invocation/next", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if f.next >= len(f.events) {
			f.mu.Unlock()
			<-r.Context().Done()
			return
		}
		ev := f.events[f.next]
		f.next++
		id := fmt.Sprintf("req-%d", f.next)
		f.mu.Unlock()
		w.Header().Set("Lambda-Runtime-Aws-Request-Id", id)
		w.Header().Set("Lambda-Runtime-Deadline-Ms", strconv.FormatInt(time.Now().Add(time.Minute).UnixMilli(), 10))
		_, _ = w.Write(ev)
	})
	mux.HandleFunc("POST /2018-06-01/runtime/invocation/{id}/response", func(w http.ResponseWriter, r *http.Request) {
		var resp Response
		_ = json.NewDecoder(r.Body).Decode(&resp)
		f.record(func() { f.responses[r.PathValue("id")] = resp })
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST /2018-06-01/runtime/invocation/{id}/error", func(w http.ResponseWriter, r *http.Request) {
		var e errorPayload
		_ = json.NewDecoder(r.Body).Decode(&e)
		f.record(func() { f.errors[r.PathValue("id")] = e })
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST /2018-06-01/runtime/init/error", func(w http.ResponseWriter, r *http.Request) {
		var e errorPayload
		_ = json.NewDecoder(r.Body).Decode(&e)
		f.record(func() { f.initErr = &e })
		w.WriteHeader(http.StatusAccepted)
	})
	return f, httptest.NewServer(mux)
}

func (f *fakeRuntime) record(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
	if len(f.responses)+len(f.errors) == f.want {
		close(f.done)
	}
}

func TestRuntimeRunLoop(t *testing.T) {
	ok, _ := json.Marshal(funcURLEvent("POST", "/echo", "", `{"x":1}`, false, map[string]string{"content-type": "application/json"}))
	panicEv, _ := json.Marshal(funcURLEvent("GET", "/panic", "", "", false, nil))
	notURL := []byte(`{"hello":"world"}`)
	garbage := []byte(`not json`)

	f, srv := newFakeRuntime(4, ok, panicEv, notURL, garbage)
	defer srv.Close()

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/panic" {
			panic("boom")
		}
		if _, ok := r.Context().Deadline(); !ok {
			t.Error("request context has no deadline")
		}
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})

	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- NewRuntime(strings.TrimPrefix(srv.URL, "http://"), nil).Run(ctx, h) }()

	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for invocations")
	}
	cancel()
	if err := <-runErr; err != nil {
		t.Fatalf("Run returned %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if r := f.responses["req-1"]; r.StatusCode != 200 || r.Body != `{"x":1}` {
		t.Fatalf("req-1 response = %+v", r)
	}
	for _, id := range []string{"req-2", "req-3", "req-4"} {
		if e, ok := f.errors[id]; !ok || e.ErrorType != "Runtime.HandlerError" {
			t.Fatalf("%s error = %+v (present %v)", id, e, ok)
		}
	}
	if !strings.Contains(f.errors["req-2"].ErrorMessage, "boom") {
		t.Fatalf("panic error message = %q", f.errors["req-2"].ErrorMessage)
	}
}

func TestRuntimeInitError(t *testing.T) {
	f, srv := newFakeRuntime(0)
	defer srv.Close()
	rt := NewRuntime(strings.TrimPrefix(srv.URL, "http://"), nil)
	if err := rt.InitError(context.Background(), fmt.Errorf("no token")); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.initErr == nil || f.initErr.ErrorMessage != "no token" || f.initErr.ErrorType != "Runtime.InitError" {
		t.Fatalf("init error = %+v", f.initErr)
	}
}

func TestRuntimeNextErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("x") == "" {
			w.WriteHeader(http.StatusOK) // missing request id header
		}
	}))
	defer srv.Close()
	rt := NewRuntime(strings.TrimPrefix(srv.URL, "http://"), nil)
	if err := rt.Run(context.Background(), http.NotFoundHandler()); err == nil || !strings.Contains(err.Error(), "Request-Id") {
		t.Fatalf("Run error = %v", err)
	}
}
