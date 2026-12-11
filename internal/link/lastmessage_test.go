package link

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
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
