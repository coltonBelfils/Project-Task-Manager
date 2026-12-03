package mcp

import (
	"encoding/json"
	"sync"
)

// recentCallLimit is how many tool calls a session remembers for feedback context.
const recentCallLimit = 20

// callRecord is what a session remembers about one tool call: never its arguments or reply,
// which may hold the user's task text, only its shape.
type callRecord struct {
	Tool       string `json:"tool"`
	OK         bool   `json:"ok"`
	ErrorCode  string `json:"error_code,omitempty"`
	Ms         int64  `json:"ms"`
	ReplyBytes int    `json:"reply_bytes"`
}

// session is the per-connection state of a Server. Over stdio one Server is one session;
// the stateless HTTP transport builds a Server per request, so there it covers one request.
type session struct {
	mu            sync.Mutex
	clientName    string
	clientVersion string
	protocol      string
	calls         int
	recent        []callRecord
	feedbackSent  int
	toolErrors    map[string]int // VALIDATION errors per tool, for the feedback nudge
	nudgedTools   map[string]bool
	endAskShown   bool
}

// clip keeps client-supplied identifiers within the feedback field limits.
func clip(v string, n int) string {
	r := []rune(v)
	if len(r) > n {
		return string(r[:n])
	}
	return v
}

func (s *session) setClient(name, version, protocol string) {
	name, version = clip(name, 100), clip(version, 100)
	s.mu.Lock()
	defer s.mu.Unlock()
	if name != "" {
		s.clientName = name
	}
	if version != "" {
		s.clientVersion = version
	}
	if protocol != "" {
		s.protocol = protocol
	}
}

// setClientIfUnknown names the client from a weaker source (an HTTP User-Agent) when the
// MCP initialize handshake did not.
func (s *session) setClientIfUnknown(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clientName == "" {
		s.clientName = clip(name, 100)
	}
}

func (s *session) client() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clientName, s.clientVersion
}

func (s *session) record(r callRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.recent = append(s.recent, r)
	if len(s.recent) > recentCallLimit {
		s.recent = s.recent[len(s.recent)-recentCallLimit:]
	}
}

// contextJSON is the automatic context attached to feedback: who the client is and the
// shape of its recent calls.
func (s *session) contextJSON() json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := map[string]any{"session_calls": s.calls}
	if s.protocol != "" {
		ctx["protocol_version"] = s.protocol
	}
	if len(s.recent) > 0 {
		ctx["recent_calls"] = append([]callRecord(nil), s.recent...)
	}
	b, _ := json.Marshal(ctx)
	return b
}
