package link

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"sync"
	"time"

	"ptm/internal/model"
)

const (
	reportTries    = 3                // tries before an outage is assumed
	reportMaxTries = 20               // tries for a report the server keeps failing on, before it is dropped
	reportMaxWait  = 30 * time.Second // longest wait between tries during an outage
)

// outbox holds a session's reports until the server has them. One goroutine sends them, one at
// a time and in order: a report that is slow or repeated must not land after a newer one and
// bring back an old state (PTM-969).
type outbox struct {
	mu      sync.Mutex
	queue   []*outEvent
	sending bool
	kick    chan struct{} // a new report ends the wait between tries
}

type outEvent struct {
	ev    model.TeamEvent
	since time.Time
	// tried: the server may have recorded it, so its id and counts must stay as they are.
	tried bool
	// failed counts the tries the server answered with an internal error.
	failed int
}

func hasCounts(ev model.TeamEvent) bool { return ev.Telemetry != nil || len(ev.Usage) > 0 }

// report sends ev for session s, after the reports made before it. It carries the session's key,
// so an event the hook sent under a stray name that a bind has since retired still reaches the
// agent bound to the session. It never takes d.mu, so callers may hold it.
func (d *Daemon) report(ctx context.Context, s *session, ev model.TeamEvent) {
	d.enqueue(ctx, s, &outEvent{ev: ev, since: time.Now().UTC()})
}

func (d *Daemon) enqueue(ctx context.Context, s *session, e *outEvent) {
	if e.ev.SessionKey == "" {
		e.ev.SessionKey = s.key
	}
	if hasCounts(e.ev) && e.ev.ID == "" {
		e.ev.ID = rand.Text()
	}
	o := &s.out
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.kick == nil {
		o.kick = make(chan struct{}, 1)
	}
	o.queue = append(o.queue, e)
	if !o.sending {
		o.sending = true
		go d.sendReports(ctx, s)
		return
	}
	select {
	case o.kick <- struct{}{}:
	default:
	}
}

// sendReports sends s's reports until none is left.
func (d *Daemon) sendReports(ctx context.Context, s *session) {
	o := &s.out
	wait := d.reportRetry
	if wait <= 0 {
		wait = 2 * time.Second
	}
	tries := 0
	for {
		o.mu.Lock()
		if len(o.queue) == 0 || ctx.Err() != nil {
			o.sending = false
			o.mu.Unlock()
			return
		}
		e := o.queue[0]
		e.tried = true
		ev := e.ev
		o.mu.Unlock()

		var a model.Agent
		err := d.Client.call(ctx, "/v1/team/event", 10*time.Second, ev, &a)
		if err == nil {
			d.reported(ev, a)
		} else if ctx.Err() != nil {
			continue
		}
		var app *model.AppError
		refused := errors.As(err, &app)
		if refused && app.Code == model.ErrCodeGeneral {
			e.failed++
			refused = e.failed >= reportMaxTries
		}
		if err == nil || refused {
			if refused && hasCounts(ev) {
				if app.Code == model.ErrCodeNotFound {
					d.keepCounts(s, ev) // it left the team meanwhile: report them when it is back
				} else {
					d.Logf("report %s: token counts dropped: %v", ev.Agent, err)
				}
			}
			o.mu.Lock()
			o.queue = o.queue[1:]
			o.mu.Unlock()
			if d.waitingKept.Load() {
				d.saveWaiting()
			}
			tries = 0
			continue
		}

		if tries++; tries == reportTries {
			d.Logf("report %s: %v", ev.Agent, err)
		}
		if tries >= reportTries {
			o.mu.Lock()
			o.shed()
			o.mu.Unlock()
			d.saveWaiting()
		}
		select {
		case <-ctx.Done():
		case <-o.kick:
			// Something new to say: try soon, but not at once, or a busy session would call a
			// server that is down with every step.
			tries = min(tries, reportTries-1)
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		case <-time.After(min(wait<<min(max(tries-reportTries, 0), 10), reportMaxWait)):
		}
	}
}

// shed gives up on everything but the token counts, which nothing else would ever report again:
// a state is reported anew once the stream is back (handleLine). Counts that were never tried are
// added together.
func (o *outbox) shed() {
	var kept []*outEvent
	for _, e := range o.queue {
		if !hasCounts(e.ev) {
			continue
		}
		ev := countsOnly(e.ev)
		e.ev = ev
		if !e.tried && mergeCounts(kept, ev) {
			continue
		}
		kept = append(kept, e)
	}
	o.queue = kept
}

// mergeCounts adds ev's counts to one of kept that is of the same kind and agent and was not tried.
func mergeCounts(kept []*outEvent, ev model.TeamEvent) bool {
	for _, k := range kept {
		if k.tried || k.ev.Agent != ev.Agent || (k.ev.Telemetry == nil) != (ev.Telemetry == nil) || (len(k.ev.Usage) == 0) != (len(ev.Usage) == 0) {
			continue
		}
		if ev.Telemetry != nil {
			if k.ev.Model != ev.Model || k.ev.Telemetry.Model != ev.Telemetry.Model {
				continue
			}
			t := *k.ev.Telemetry
			t.DurationMs += ev.Telemetry.DurationMs
			t.InputTokens += ev.Telemetry.InputTokens
			t.OutputTokens += ev.Telemetry.OutputTokens
			t.CachedTokens += ev.Telemetry.CachedTokens
			t.CacheWriteTokens += ev.Telemetry.CacheWriteTokens
			k.ev.Telemetry = &t
		}
		k.ev.Usage = addUsage(k.ev.Usage, ev.Usage)
		return true
	}
	return false
}

// addUsage returns have with more added, one entry per provider, model and effort: the server
// takes a limited number of entries in one report.
func addUsage(have, more []model.UsageDelta) []model.UsageDelta {
	out := slices.Clone(have)
	for _, u := range more {
		i := slices.IndexFunc(out, func(o model.UsageDelta) bool {
			return o.Provider == u.Provider && o.Model == u.Model && o.Effort == u.Effort && o.CostUSD == nil && u.CostUSD == nil
		})
		if i < 0 {
			out = append(out, u)
			continue
		}
		out[i].InputTokens += u.InputTokens
		out[i].OutputTokens += u.OutputTokens
		out[i].CachedTokens += u.CachedTokens
		out[i].CacheWriteTokens += u.CacheWriteTokens
		out[i].Requests += u.Requests
	}
	return out
}

// keepCounts puts ev's token counts back with those the session reports when it next joins.
func (d *Daemon) keepCounts(s *session, ev model.TeamEvent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if own := d.sessions[s.key]; own != nil {
		s = own // s only resends what an earlier ptm-link kept
	}
	s.addPending(ev)
}

// reported notes that the server has ev's state.
func (d *Daemon) reported(ev model.TeamEvent, a model.Agent) {
	if ev.State == "" && !a.Dormant {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.sessions {
		switch {
		case s.name != ev.Agent && (a.Name == "" || s.name != a.Name):
		case a.Dormant && s.state == ev.State:
			s.dormantLocked() // its turn ended with no work left: it left the team
		case s.state == ev.State:
			s.synced = true
		}
	}
}
