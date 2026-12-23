package link

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/model"
)

// PTM-969: a slow or repeated report must not reach the server after a newer one.
func TestReportsArriveInOrder(t *testing.T) {
	var mu sync.Mutex
	var got []string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var ev model.TeamEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			rw.WriteHeader(http.StatusBadGateway) // repeated after the newer ones were made
			return
		}
		if ev.State == model.AgentRateLimited {
			time.Sleep(200 * time.Millisecond)
		}
		mu.Lock()
		got = append(got, ev.State)
		mu.Unlock()
		_, _ = io.WriteString(rw, `{"data":{"name":"fern"}}`)
	}))
	defer srv.Close()
	d := &Daemon{Client: Client{Server: srv.URL}, Logf: t.Logf, reportRetry: 10 * time.Millisecond}
	s := &session{key: "t3:one", name: "fern"}
	for _, state := range []string{model.AgentIdle, model.AgentRateLimited, model.AgentBusy} {
		d.report(context.Background(), s, model.TeamEvent{Agent: "fern", State: state})
	}
	want := strings.Join([]string{model.AgentIdle, model.AgentRateLimited, model.AgentBusy}, " ")
	var states string
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		mu.Lock()
		states = strings.Join(got, " ")
		mu.Unlock()
		if len(states) >= len(want) {
			break
		}
	}
	if states != want {
		t.Fatalf("the server got %q, want %q", states, want)
	}
}

// PTM-963: token counts reported during an outage arrive once the server is back, exactly once,
// also when the server had recorded a report and only its reply was lost.
func TestUsageSurvivesAnOutage(t *testing.T) {
	w := newWorld(t)
	w.claude("one", "SessionStart", "")
	a := w.name("one")

	const up, down, replyLost = 0, 1, 2
	var mu sync.Mutex
	mode, failed := replyLost, 0
	proxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		m := mode
		if m != up {
			failed++
		}
		mu.Unlock()
		if m == up {
			w.app.Handler().ServeHTTP(rw, r)
			return
		}
		if m == replyLost {
			w.app.Handler().ServeHTTP(httptest.NewRecorder(), r)
		}
		rw.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	set := func(m int) { mu.Lock(); defer mu.Unlock(); mode, failed = m, 0 }
	failures := func(n int) func() bool {
		return func() bool { mu.Lock(); defer mu.Unlock(); return failed >= n }
	}
	d := &Daemon{Client: Client{Server: proxy.URL, Token: w.d.Client.Token}, Logf: t.Logf, reportRetry: 5 * time.Millisecond}
	s := &session{key: "t3:one", name: a}
	report := func(tokens int64) {
		d.report(context.Background(), s, model.TeamEvent{Agent: a, Quiet: true, Usage: []model.UsageDelta{{Model: "claude-sonnet-5-5", OutputTokens: tokens, Requests: 1}}})
	}

	report(1)
	w.until("a report is repeated because its reply was lost", failures(5))
	set(down)
	for range 100 { // more than one report may carry
		report(10)
	}
	report(100)
	w.until("the outage lasts longer than the first tries", failures(5))
	set(up)

	w.until("all counts arrive", func() bool {
		s.out.mu.Lock()
		defer s.out.mu.Unlock()
		return len(s.out.queue) == 0 && !s.out.sending
	})
	rep, err := w.st.EfficiencyReport(context.Background(), "TM", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Usage) != 1 || rep.Usage[0].OutputTokens != 1101 || rep.Usage[0].Requests != 102 {
		t.Fatalf("usage after the outage: %+v, want 1101 output tokens in 102 requests", rep.Usage)
	}
}

// Counts for an agent that left the team during the outage wait for its next join.
func TestUsageOfAnAgentThatLeftIsKept(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(rw, `{"error":{"code":"`+model.ErrCodeNotFound+`","message":"no agent"}}`)
	}))
	defer srv.Close()
	d := &Daemon{Client: Client{Server: srv.URL}, Logf: t.Logf}
	s := &session{key: "t3:one", name: "fern"}
	d.report(context.Background(), s, model.TeamEvent{Agent: "fern", Quiet: true, Usage: []model.UsageDelta{{Model: "m", OutputTokens: 5}}})
	d.report(context.Background(), s, model.TeamEvent{Agent: "fern", Quiet: true, Telemetry: &model.TelemetryDelta{DurationMs: 9}})
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		d.mu.Lock()
		ok := len(s.pendingUsage) == 1 && s.pendingUsage[0].OutputTokens == 5 && s.pendingDur == 9
		d.mu.Unlock()
		if ok {
			return
		}
	}
	t.Fatal("the counts of an agent the server no longer knows are lost")
}
