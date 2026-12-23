package link

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"ptm/internal/model"
)

// PTM-970: counts that wait for the server survive a restart of ptm-link, and are recorded once:
// those of a report whose reply was lost, those made during the outage, and those of a session
// that had not joined yet.
func TestWaitingCountsSurviveARestart(t *testing.T) {
	w := newWorld(t)
	w.claude("one", "SessionStart", "")
	a := w.name("one")
	const up, down, replyLost = 0, 1, 2
	var mode, failed atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		m := mode.Load()
		if m == up || r.URL.Path != "/v1/team/event" {
			w.app.Handler().ServeHTTP(rw, r)
			return
		}
		if m == replyLost {
			w.app.Handler().ServeHTTP(httptest.NewRecorder(), r)
		}
		failed.Add(1)
		rw.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	defer proxy.CloseClientConnections()

	state := filepath.Join(t.TempDir(), "link-usage.json")
	waiting := filepath.Join(filepath.Dir(state), "link-usage-waiting.json")
	start := func() (d *Daemon, ctx context.Context, socket string, stop func()) {
		dir, err := os.MkdirTemp("", "link")
		if err != nil {
			t.Fatal(err)
		}
		d = &Daemon{Client: Client{Server: proxy.URL, Token: w.d.Client.Token}, Machine: "mac", T3: w.t3, Logf: func(string, ...any) {},
			NoProviderProbe: true, UsageState: state, reportRetry: 5 * time.Millisecond, joinRetry: 5 * time.Millisecond}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		socket = filepath.Join(dir, "s", "l.sock")
		go func() { done <- d.Run(ctx, socket) }()
		stopped := false
		stop = func() {
			if stopped {
				return
			}
			stopped = true
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
			_ = os.RemoveAll(dir)
		}
		t.Cleanup(stop)
		w.until("ptm-link connects", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.online })
		return d, ctx, socket, stop
	}
	usage := func(tokens int64) []model.UsageDelta {
		return []model.UsageDelta{{Model: "claude-sonnet-5-5", OutputTokens: tokens, Requests: 1}}
	}

	d, ctx, _, stop := start()
	mode.Store(replyLost)
	one := &session{key: "t3:one", name: a}
	d.mu.Lock()
	d.sessions["t3:one"] = one
	d.sessions["t3:two"] = &session{key: "t3:two", pendingUsage: usage(1000)}
	d.mu.Unlock()
	d.report(ctx, one, model.TeamEvent{ID: "zz", Agent: a, Quiet: true, Usage: usage(1)}) // last on disk
	w.until("the reply is lost", func() bool { return failed.Load() > 0 })
	mode.Store(down)
	d.report(ctx, one, model.TeamEvent{Agent: a, Quiet: true, Usage: usage(10)})
	d.report(ctx, one, model.TeamEvent{Agent: a, Quiet: true, Usage: usage(100)})
	w.until("the counts are on disk before ptm-link stops", func() bool { _, err := os.Stat(waiting); return err == nil })
	stop()

	// A restart during the outage keeps them too.
	_, _, _, stop = start()
	stop()
	mode.Store(up)
	_, _, socket, stop := start()
	total := func() (n, requests int64) {
		rep, err := w.st.EfficiencyReport(context.Background(), "TM", false)
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range rep.Usage {
			n, requests = n+u.OutputTokens, requests+u.Requests
		}
		return n, requests
	}
	w.until("the reports arrive", func() bool { n, _ := total(); return n >= 111 })
	w.socket = socket
	// A hook gives up quickly when ptm-link is slow to answer, as on a loaded machine; the counts
	// then wait for the session's next one.
	var hooked time.Time
	w.until("the counts of the session that joins arrive", func() bool {
		if time.Since(hooked) > 2*time.Second {
			w.claude("two", "SessionStart", "")
			hooked = time.Now()
		}
		n, _ := total()
		return n >= 1111
	})
	w.until("nothing is left on disk", func() bool { _, err := os.Stat(waiting); return os.IsNotExist(err) })
	stop()
	if n, requests := total(); n != 1111 || requests != 4 {
		t.Fatalf("%d output tokens in %d requests, want 1111 in 4", n, requests)
	}
}

// PTM-987: counts made before a session joined arrive once, whether its join is lost on the way
// to the server or only the reply to it is.
func TestWaitingCountsArriveWhenAJoinGoesWrong(t *testing.T) {
	for name, recorded := range map[string]bool{"the join fails": false, "the reply is lost": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			var joins atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/team/join" || joins.Add(1) > 1 {
					w.app.Handler().ServeHTTP(rw, r)
					return
				}
				if recorded {
					w.app.Handler().ServeHTTP(httptest.NewRecorder(), r)
				}
				rw.WriteHeader(http.StatusBadGateway)
			}))
			defer proxy.Close()
			defer proxy.CloseClientConnections()
			dir, err := os.MkdirTemp("", "link")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			d := &Daemon{Client: Client{Server: proxy.URL, Token: w.d.Client.Token}, Machine: "mac", T3: w.t3, Logf: t.Logf,
				NoProviderProbe: true, reportRetry: 5 * time.Millisecond, joinRetry: 5 * time.Millisecond}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			w.socket = filepath.Join(dir, "s", "l.sock")
			go func() { done <- d.Run(ctx, w.socket) }()
			defer func() { cancel(); <-done }()
			w.until("ptm-link connects", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.online })
			d.mu.Lock()
			d.sessions["t3:two"] = &session{key: "t3:two", state: model.AgentBusy, pendingOut: 7,
				pendingUsage: []model.UsageDelta{{Model: "claude-sonnet-5-5", OutputTokens: 1000, Requests: 1}}}
			d.mu.Unlock()

			w.claude("two", "SessionStart", "")
			total := func() (n int64) {
				rep, err := w.st.EfficiencyReport(context.Background(), "TM", false)
				if err != nil {
					t.Fatal(err)
				}
				for _, u := range rep.Usage {
					n += u.OutputTokens
				}
				return n
			}
			w.until("the counts arrive", func() bool {
				if !recorded { // the session's next hook joins again
					w.claude("two", "PostToolUse", "")
				}
				return total() >= 1000
			})
			d.mu.Lock()
			s := d.sessions["t3:two"]
			left := hasCounts(s.pendingCounts())
			d.mu.Unlock()
			if n := total(); n != 1000 || left {
				t.Fatalf("%d output tokens, want 1000; still waiting: %v", n, left)
			}
		})
	}
}
