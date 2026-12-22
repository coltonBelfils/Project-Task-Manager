package link

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

func TestStopHookCarriesLastAssistantMessage(t *testing.T) {
	raw := `{"hook_event_name":"Stop","session_id":"s1","cwd":"/tmp","last_assistant_message":"done {\"band\":5}"}`
	req, _, ok := parseHookAt("claude", "TM", []byte(raw), time.Now())
	if !ok || req.Event != evStop || req.LastMessage != `done {"band":5}` {
		t.Fatalf("stop: %+v ok=%v", req, ok)
	}
	raw = `{"hook_event_name":"PostToolUse","session_id":"s1","cwd":"/tmp","last_assistant_message":"x"}`
	if req, _, _ := parseHookAt("claude", "TM", []byte(raw), time.Now()); req.LastMessage != "" {
		t.Fatalf("only a stop carries it: %+v", req)
	}
}

func TestLastClaudeText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	lines := []string{
		`{"type":"user","message":{"content":"go"}}`,
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"earlier"}]}}`,
		`{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"Report."}]}}`,
		`{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","name":"x"}]}}`,
		`{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"{\"band\":5}"}]}}`,
		`{"type":"assistant","isSidechain":true,"message":{"id":"m3","content":[{"type":"text","text":"subagent"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result"}]}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := lastClaudeText(path); got != "Report.\n\n{\"band\":5}" {
		t.Fatalf("last text: %q", got)
	}
	if got := lastClaudeText(filepath.Join(t.TempDir(), "missing.jsonl")); got != "" {
		t.Fatalf("missing transcript: %q", got)
	}
}

func TestLastMessageOnlyForDispatchedSessions(t *testing.T) {
	d := &Daemon{}
	req := Request{Event: evStop, Provider: "claude", LastMessage: "token sk-abcdefghijklmnop then {\"band\":5}"}
	if got := d.lastMessage(&session{}, req); got != "" {
		t.Fatalf("an undispatched session sent its message: %q", got)
	}
	got := d.lastMessage(&session{dispatch: &model.AgentDispatch{}}, req)
	if !strings.Contains(got, `{"band":5}`) || strings.Contains(got, "sk-abcdefghijklmnop") {
		t.Fatalf("dispatched message: %q", got)
	}
	big := strings.Repeat("line of text\n", 5000) + `{"band":5}`
	if got := d.lastMessage(&session{dispatch: &model.AgentDispatch{}}, Request{Provider: "claude", LastMessage: big}); len(got) > maxLastMessage || !strings.HasSuffix(got, `{"band":5}`) {
		t.Fatalf("cut message: %d bytes, tail %q", len(got), got[len(got)-20:])
	}
}

func TestAntigravityStopCarriesTranscriptPath(t *testing.T) {
	raw := `{"hookEventName":"Stop","conversationId":"c1","cwd":"/tmp","terminationReason":"MODEL_STOPPED","transcriptPath":"/x/transcript_full.jsonl"}`
	req, _, ok := parseHookAt("antigravity", "TM", []byte(raw), time.Now())
	if !ok || req.Event != evStop || req.Transcript != "/x/transcript_full.jsonl" {
		t.Fatalf("stop: %+v ok=%v", req, ok)
	}
}

// Record shapes as Antigravity writes them to transcript_full.jsonl.
const (
	agyUser     = `{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"go"}`
	agyOldReply = `{"source":"MODEL","type":"PLANNER_RESPONSE","content":"earlier turn","thinking":"t"}`
	agyNarrate  = `{"source":"MODEL","type":"PLANNER_RESPONSE","content":"Looking.","tool_calls":[{"name":"view_file"}]}`
	agyCall     = `{"source":"MODEL","type":"PLANNER_RESPONSE","thinking":"private","tool_calls":[{"name":"view_file"}]}`
	agyResult   = `{"source":"MODEL","type":"GENERIC","content":"file contents PLANNER_RESPONSE"}`
	agyReply    = `{"source":"MODEL","type":"PLANNER_RESPONSE","content":"{\"band\":5}","thinking":"private"}`
	agyNotice   = `{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"notice"}`
)

func agyTranscript(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLastAgyText(t *testing.T) {
	before := []string{agyUser, agyOldReply, agyUser, agyNarrate, agyResult, agyCall, agyResult}
	for name, c := range map[string]struct {
		lines []string
		text  string
		done  bool
	}{
		"final reply":           {append(before[:len(before):len(before)], agyReply, agyNotice), `{"band":5}`, true},
		"reply not written yet": {before, "Looking.", false},
		"nothing said yet":      {[]string{agyUser, agyOldReply, agyUser}, "", false},
	} {
		if text, done := lastAgyText(agyTranscript(t, c.lines...)); text != c.text || done != c.done {
			t.Errorf("%s: %q %v", name, text, done)
		}
	}
	if text, done := lastAgyText(filepath.Join(t.TempDir(), "missing.jsonl")); text != "" || done {
		t.Errorf("missing transcript: %q %v", text, done)
	}
}

func TestAntigravityLastMessageWaitsForTheReply(t *testing.T) {
	d := &Daemon{}
	s := &session{dispatch: &model.AgentDispatch{}}
	path := agyTranscript(t, agyUser, agyCall, agyResult)
	written := make(chan error, 1)
	time.AfterFunc(150*time.Millisecond, func() {
		written <- os.WriteFile(path, []byte(agyUser+"\n"+agyCall+"\n"+agyResult+"\n"+agyReply+"\n"), 0o600)
	})
	got := d.lastMessage(s, Request{Event: evStop, Provider: "antigravity", Transcript: path})
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if got != `{"band":5}` {
		t.Fatalf("message: %q", got)
	}
}

// A turn may end while ptm-link is still registering its session. A dispatched run's report
// then still holds the final message; any other session's message stays on the machine (PTM-947).
func TestLastMessageOfATurnThatEndsDuringTheJoin(t *testing.T) {
	for name, dispatched := range map[string]bool{"dispatched": true, "not dispatched": false} {
		t.Run(name, func(t *testing.T) {
			joining, release := make(chan struct{}, 8), make(chan struct{})
			var mu sync.Mutex
			var ends []model.TeamEvent
			w := newWorld(t, func(d *Daemon) {
				target, err := url.Parse(strings.TrimSuffix(d.Client.Server, "/mcp"))
				if err != nil {
					t.Fatal(err)
				}
				proxy := httputil.NewSingleHostReverseProxy(target)
				proxy.FlushInterval = -1
				srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v1/team/join":
						joining <- struct{}{}
						<-release
					case "/v1/team/event":
						body, _ := io.ReadAll(r.Body)
						r.Body = io.NopCloser(bytes.NewReader(body))
						var ev model.TeamEvent
						if json.Unmarshal(body, &ev) == nil && ev.State == model.AgentIdle {
							mu.Lock()
							ends = append(ends, ev)
							mu.Unlock()
						}
					}
					proxy.ServeHTTP(rw, r)
				}))
				t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
				d.Client.Server = srv.URL + "/mcp"
			})
			ctx := context.Background()
			w.claude("one", "Stop", `,"last_assistant_message":"verdict: approve"`)
			<-joining
			if dispatched {
				tk, err := w.st.CreateTask(ctx, store.CreateTaskInput{ProjectKey: "TM", Title: "Dispatched"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := w.st.JoinTeam(ctx, model.JoinRequest{Project: "TM", Name: "cedar"}); err != nil {
					t.Fatal(err)
				}
				if _, err := w.st.CreateDispatchRun(ctx, model.NewDispatchRun{ProjectKey: "TM", TaskKey: tk.Key, Machine: "pi", Adapter: "t3",
					Provider: "claude", Model: "claude-haiku-5-5", Effort: "low", AgentName: "cedar"}); err != nil {
					t.Fatal(err)
				}
				if _, err := w.st.BindAgentSession(ctx, model.BindSessionRequest{Agent: "cedar", SessionKey: "t3:one"}); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			w.until("the turn's end is reported", func() bool { mu.Lock(); defer mu.Unlock(); return len(ends) > 0 })
			mu.Lock()
			defer mu.Unlock()
			want := ""
			if dispatched {
				want = "verdict: approve"
			}
			if ends[0].LastMessage != want {
				t.Fatalf("reported %+v, want the message %q", ends[0], want)
			}
		})
	}
}
