package link

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"ptm/internal/link/runner"
)

// Before ptm-link restarts into an update it drains: it takes no new script.run or
// runner.launch commands and waits for the work a restart would lose (PTM-449).

const (
	// DefaultDrainCap is the longest an update waits for running work. It is above the
	// runners' default 30 minute timeout, so only a run given longer is cut short.
	DefaultDrainCap = 35 * time.Minute
	// DefaultDrainSettle is how long ptm-link must stay idle after it had to wait, so the
	// server can follow a collected result with its next command (verify.run, runner.deliver).
	DefaultDrainSettle = 5 * time.Second
	// drainReportGrace is how long a finished run's result is worth waiting for the server to
	// collect; it asks every dispatch tick (15s).
	drainReportGrace = 2 * time.Minute
	drainPoll        = 50 * time.Millisecond
	// drainCancelWait bounds stopping what is left after the cap, and posting its results.
	drainCancelWait = runner.KillGrace + 12*time.Second
)

// inflightCommand is a link command that has not reported its result yet.
type inflightCommand struct {
	kind    string
	what    string
	started bool // it has its slot
	cancel  context.CancelFunc
}

// busy names what a restart would interrupt or lose now.
func (d *Daemon) busy() []string {
	d.cmdMu.Lock()
	var out []string
	for _, c := range d.inflight {
		out = append(out, c.what)
	}
	d.cmdMu.Unlock()
	sort.Strings(out)
	for _, r := range d.allRunners() {
		if dr, ok := r.(runner.Drainer); ok {
			out = append(out, dr.Busy(drainReportGrace)...)
		}
	}
	return out
}

// Drain refuses new script.run and runner.launch commands from now on and returns once a
// restart would lose nothing. After DrainCap it cancels what is still running. It also
// returns when ctx ends.
func (d *Daemon) Drain(ctx context.Context) {
	d.cmdMu.Lock()
	d.draining = true
	d.cmdMu.Unlock()

	left := d.busy()
	if len(left) == 0 {
		return
	}
	limit, settle := d.DrainCap, d.DrainSettle
	if limit <= 0 {
		limit = DefaultDrainCap
	}
	if settle <= 0 {
		settle = DefaultDrainSettle
	}
	deadline := time.After(limit)
	tick := time.NewTicker(drainPoll)
	defer tick.Stop()
	var logged []string
	var idleSince time.Time
	for {
		switch {
		case len(left) == 0:
			if idleSince.IsZero() {
				idleSince = time.Now()
			}
			if time.Since(idleSince) >= settle {
				return
			}
		default:
			idleSince = time.Time{}
			if !slices.Equal(left, logged) {
				logged = left
				d.Logf("update: waiting for %s", strings.Join(left, ", "))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline:
			d.cancelBusy(ctx)
			return
		case <-tick.C:
		}
		left = d.busy()
	}
}

// cancelBusy stops the commands and runs still going after the drain cap, so that no child
// process outlives the restart, and gives their results a moment to reach the server.
func (d *Daemon) cancelBusy(ctx context.Context) {
	d.Logf("update: still busy after the cap; cancelling %s", strings.Join(d.busy(), ", "))
	ctx, stop := context.WithTimeout(ctx, drainCancelWait)
	defer stop()
	d.cmdMu.Lock()
	for _, c := range d.inflight {
		c.cancel()
	}
	d.cmdMu.Unlock()
	for _, r := range d.allRunners() {
		if dr, ok := r.(runner.Drainer); ok {
			dr.CancelActive(ctx)
		}
	}
	for {
		d.cmdMu.Lock()
		n := len(d.inflight)
		d.cmdMu.Unlock()
		if n == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(drainPoll):
		}
	}
}
