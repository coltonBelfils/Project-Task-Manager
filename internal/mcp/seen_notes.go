package mcp

import (
	"context"
	"fmt"
	"sync"
	"time"

	"ptm/internal/model"
	"ptm/internal/store"
)

// seenNotesTTL is how long a note counts as already read by an agent: about one working
// session. After that (or when the note changes) it is shown in full again.
const seenNotesTTL = 12 * time.Hour

// SeenNotes remembers which note versions each agent has been shown, so ptm_start and
// ptm_show full can return only the title of a pinned note ptm_next already gave in full
// (feedback #18: ~4 KB repeated on every start). Over HTTP every request gets a new Server,
// so one SeenNotes is shared through Options.
type SeenNotes struct {
	mu   sync.Mutex
	seen map[string]time.Time
	now  func() time.Time
}

// NewSeenNotes returns an empty cache.
func NewSeenNotes() *SeenNotes {
	return &SeenNotes{seen: map[string]time.Time{}, now: time.Now}
}

func seenKey(user int64, agent string, n model.Note) string {
	return fmt.Sprintf("%d|%s|%d|%s", user, agent, n.ID, n.UpdatedAt)
}

func (c *SeenNotes) has(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.seen[key]
	return ok && c.now().Sub(at) < seenNotesTTL
}

func (c *SeenNotes) mark(keys []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for k, at := range c.seen {
		if now.Sub(at) >= seenNotesTTL {
			delete(c.seen, k)
		}
	}
	for _, k := range keys {
		c.seen[k] = now
	}
}

// noteSeer answers, for the calling agent, whether a note was already shown, and records
// notes as shown. Without an agent name there is no session to remember: nothing is seen.
type noteSeer struct {
	cache *SeenNotes
	user  int64
	agent string
}

func (s *Server) noteSeer(ctx context.Context) noteSeer {
	return noteSeer{cache: s.opts.SeenNotes, user: s.store.UserID(), agent: store.AgentFrom(ctx)}
}

func (n noteSeer) active() bool { return n.cache != nil && n.agent != "" }

func (n noteSeer) seen(note model.Note) bool {
	return n.active() && n.cache.has(seenKey(n.user, n.agent, note))
}

func (n noteSeer) markShown(notes []model.Note) {
	if !n.active() || len(notes) == 0 {
		return
	}
	keys := make([]string, len(notes))
	for i, note := range notes {
		keys[i] = seenKey(n.user, n.agent, note)
	}
	n.cache.mark(keys)
}
