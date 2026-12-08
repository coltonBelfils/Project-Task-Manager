package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"ptm/internal/store"
)

// ChangeEvent is pushed over SSE whenever data changes via the API or an external CLI process.
type ChangeEvent struct {
	Source    string `json:"source"` // "api" | "external"
	Action    string `json:"action,omitempty"`
	Key       string `json:"key,omitempty"`
	Client    string `json:"client,omitempty"` // X-PTM-Client of the page that made the change
	Timestamp string `json:"ts"`
	UserID    int64  `json:"-"` // deliver only to this user; 0 means everyone
}

// Broadcaster fans out SSE change events to all connected browser clients.
type Broadcaster struct {
	mu      sync.Mutex
	closed  bool
	clients map[chan []byte]int64 // subscriber's user ID
}

func NewBroadcaster() *Broadcaster {
	return &Broadcaster{
		clients: make(map[chan []byte]int64),
	}
}

func (b *Broadcaster) Subscribe(userID int64) chan []byte {
	ch := make(chan []byte, 16)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		close(ch)
		return ch
	}
	b.clients[ch] = userID
	b.mu.Unlock()
	return ch
}

func (b *Broadcaster) Unsubscribe(ch chan []byte) {
	b.mu.Lock()
	if _, ok := b.clients[ch]; ok {
		delete(b.clients, ch)
		close(ch)
	}
	b.mu.Unlock()
}

// ClientCount returns the number of currently subscribed SSE clients.
func (b *Broadcaster) ClientCount() int {
	b.mu.Lock()
	n := len(b.clients)
	b.mu.Unlock()
	return n
}

// Close closes all active SSE client channels so Shutdown does not hang.
func (b *Broadcaster) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for ch := range b.clients {
		delete(b.clients, ch)
		close(ch)
	}
}

func (b *Broadcaster) Publish(ev ChangeEvent) {
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	for ch, userID := range b.clients {
		if ev.UserID != 0 && ev.UserID != userID {
			continue
		}
		select {
		case ch <- payload:
		default:
			// Drop slow client event rather than blocking writers.
		}
	}
}

// publish broadcasts a change made by request r, tagged with the page that sent it so that
// page can skip its own echo.
func (s *Server) publish(r *http.Request, ev ChangeEvent) {
	if id := r.Header.Get("X-PTM-Client"); len(id) <= 64 {
		ev.Client = id
	}
	ev.UserID = s.st(r).UserID()
	s.broadcaster.Publish(ev)
}

// StartDataVersionPoller polls SQLite PRAGMA data_version every 400ms and publishes
// an "external" ChangeEvent whenever another process (such as the CLI) commits a write.
func StartDataVersionPoller(ctx context.Context, st *store.Store, b *Broadcaster) {
	lastVer, err := st.DataVersion(ctx)
	if err != nil {
		lastVer = 0
	}
	ticker := time.NewTicker(400 * time.Millisecond)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if b.ClientCount() == 0 {
					continue
				}
				ver, err := st.DataVersion(ctx)
				if err != nil {
					continue
				}
				if ver != lastVer {
					lastVer = ver
					b.Publish(ChangeEvent{Source: "external", Action: "db_sync"})
				}
			}
		}
	}()
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "SSE_UNSUPPORTED", "streaming unsupported", "")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := s.broadcaster.Subscribe(s.st(r).UserID())
	defer s.broadcaster.Unsubscribe(ch)

	// Send initial connected ping.
	_, _ = fmt.Fprintf(w, "event: ready\ndata: {\"ok\":true}\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case payload, open := <-ch:
			if !open {
				return
			}
			_, _ = fmt.Fprintf(w, "event: change\ndata: %s\n\n", payload)
			flusher.Flush()
		case <-keepalive.C:
			// A revoked token must not keep receiving events.
			if !s.noAuth {
				if _, err := s.authenticate(r, requestToken(r)); err != nil {
					return
				}
			}
			_, _ = fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}
