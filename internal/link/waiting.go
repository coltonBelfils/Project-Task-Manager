package link

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ptm/internal/model"
)

// Token counts the server has not got yet are kept on disk while it cannot be reached, and when
// ptm-link stops: the usage tracker never reads them again (PTM-970).

// waitingLife is how long kept counts are worth sending. The server forgets the ids of recorded
// reports after a week, and could count an older one twice.
const waitingLife = 6 * 24 * time.Hour

// waitingCounts are counts of one session: a report that may have been tried, or without an id
// what waits for the session to join.
type waitingCounts struct {
	Since time.Time       `json:"since"`
	Event model.TeamEvent `json:"event"`
}

func countsOnly(ev model.TeamEvent) model.TeamEvent {
	return model.TeamEvent{ID: ev.ID, Agent: ev.Agent, SessionKey: ev.SessionKey, Model: ev.Model,
		Telemetry: ev.Telemetry, Usage: ev.Usage, Quiet: true}
}

func (d *Daemon) waitingPath() string {
	if d.UsageState == "" {
		return ""
	}
	return strings.TrimSuffix(d.UsageState, ".json") + "-waiting.json"
}

// saveWaiting writes the counts that still wait to disk. The caller holds neither d.mu nor an
// outbox's lock.
func (d *Daemon) saveWaiting() {
	path := d.waitingPath()
	if path == "" {
		return
	}
	d.waitingMu.Lock()
	defer d.waitingMu.Unlock()
	var all []waitingCounts
	d.mu.Lock()
	for _, l := range d.restored {
		all = append(all, l...)
	}
	sessions := slices.Clone(d.resending)
	for _, s := range d.sessions {
		sessions = append(sessions, s)
	}
	for _, s := range sessions {
		if ev := s.pendingCounts(); hasCounts(ev) {
			all = append(all, waitingCounts{Since: time.Now().UTC().Truncate(time.Hour), Event: ev})
		}
		s.out.mu.Lock()
		for _, e := range s.out.queue {
			if hasCounts(e.ev) {
				all = append(all, waitingCounts{Since: e.since, Event: countsOnly(e.ev)})
			}
		}
		s.out.mu.Unlock()
	}
	d.mu.Unlock()
	slices.SortFunc(all, func(a, b waitingCounts) int {
		return strings.Compare(a.Event.SessionKey+" "+a.Event.ID, b.Event.SessionKey+" "+b.Event.ID)
	})
	var text []byte
	if len(all) > 0 {
		var err error
		if text, err = json.Marshal(all); err != nil {
			return
		}
	}
	if bytes.Equal(text, d.waitingText) {
		return
	}
	var err error
	if len(text) == 0 {
		err = os.Remove(path)
	} else if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
		if err = os.WriteFile(path+".tmp", text, 0o600); err == nil {
			err = os.Rename(path+".tmp", path)
		}
	}
	if err != nil && !os.IsNotExist(err) {
		d.Logf("keep token counts: %v", err)
		return
	}
	d.waitingText = text
	d.waitingKept.Store(len(text) > 0)
}

// loadWaiting sends the reports an earlier ptm-link could not, and keeps the rest until their
// session is seen again.
func (d *Daemon) loadWaiting(ctx context.Context) {
	path := d.waitingPath()
	if path == "" {
		return
	}
	text, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var all []waitingCounts
	if err := json.Unmarshal(text, &all); err != nil {
		d.Logf("token counts kept in %s cannot be read: %v", path, err)
		return
	}
	d.waitingMu.Lock()
	d.waitingText = text
	d.waitingKept.Store(true)
	d.waitingMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.restored = map[string][]waitingCounts{}
	byKey := map[string]*session{}
	for _, w := range all {
		key := w.Event.SessionKey
		if time.Since(w.Since) > waitingLife || !hasCounts(w.Event) {
			continue
		}
		if w.Event.ID == "" {
			d.restored[key] = append(d.restored[key], w)
			continue
		}
		s := byKey[key]
		if s == nil {
			s = &session{key: key}
			byKey[key] = s
			d.resending = append(d.resending, s)
		}
		d.enqueue(ctx, s, &outEvent{ev: w.Event, since: w.Since, tried: true})
	}
}

// adoptWaitingLocked gives a session that is seen again the counts kept for it.
func (d *Daemon) adoptWaitingLocked(ctx context.Context, s *session) {
	kept := d.restored[s.key]
	if len(kept) == 0 {
		return
	}
	delete(d.restored, s.key)
	for _, w := range kept {
		s.addPending(w.Event)
	}
	d.sendPendingLocked(ctx, s)
}

// sendPendingLocked sends the counts that waited for s to join, once it has a name. join sends
// them itself; a session that got its name from the server's list of agents (ptm-link was
// restarted, or the reply to its join was lost) never joins, so nothing else would (PTM-987).
func (d *Daemon) sendPendingLocked(ctx context.Context, s *session) {
	ev := s.pendingCounts()
	if s.name == "" || !hasCounts(ev) {
		return
	}
	ev.Agent = s.name
	s.pendingUsage = nil
	s.pendingIn, s.pendingOut, s.pendingCached, s.pendingDur = 0, 0, 0, 0
	d.report(ctx, s, ev)
}

// pendingCounts are the counts that wait for s to join.
func (s *session) pendingCounts() model.TeamEvent {
	ev := model.TeamEvent{SessionKey: s.key, Usage: s.pendingUsage, Quiet: true}
	if s.pendingIn > 0 || s.pendingOut > 0 || s.pendingCached > 0 || s.pendingDur > 0 {
		ev.Telemetry = &model.TelemetryDelta{DurationMs: s.pendingDur, InputTokens: s.pendingIn, OutputTokens: s.pendingOut, CachedTokens: s.pendingCached}
	}
	return ev
}

func (s *session) addPending(ev model.TeamEvent) {
	s.pendingUsage = addUsage(s.pendingUsage, ev.Usage)
	if t := ev.Telemetry; t != nil {
		s.pendingIn += t.InputTokens
		s.pendingOut += t.OutputTokens
		s.pendingCached += t.CachedTokens
		s.pendingDur += t.DurationMs
	}
}
