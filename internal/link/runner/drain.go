package runner

import (
	"context"
	"sort"
	"time"
)

// Drainer is a Runner whose runs live in ptm-link's process, so restarting ptm-link would
// lose them. ptm-link drains these before it restarts into an update (PTM-449). A runner
// whose work outlives the process, such as a T3 thread, does not implement it.
type Drainer interface {
	Runner
	// Busy names the runs a restart would lose now: those still going, and those that
	// finished less than grace ago and whose result Inspect has not reported yet.
	Busy(grace time.Duration) []string
	// CancelActive stops every run still going and waits (up to ctx) for them to stop.
	CancelActive(ctx context.Context)
}

var (
	_ Drainer = (*ScriptRunner)(nil)
	_ Drainer = (*OpenAICompatRunner)(nil)
)

// Busy implements Drainer.
func (r *ScriptRunner) Busy(grace time.Duration) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for id, run := range r.runs {
		switch {
		case run.finished.IsZero():
			out = append(out, "script run "+id)
		case !run.reported && r.now().Sub(run.finished) < grace:
			out = append(out, "unreported result of script run "+id)
		}
	}
	sort.Strings(out)
	return out
}

// CancelActive implements Drainer.
func (r *ScriptRunner) CancelActive(ctx context.Context) {
	r.mu.Lock()
	var active []*scriptRun
	for _, run := range r.runs {
		if run.finished.IsZero() {
			active = append(active, run)
		}
	}
	r.mu.Unlock()
	for _, run := range active {
		run.cancel()
	}
	for _, run := range active {
		select {
		case <-run.done:
		case <-ctx.Done():
			return
		}
	}
}

// Busy implements Drainer.
func (r *OpenAICompatRunner) Busy(grace time.Duration) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for id, run := range r.runs {
		run.mu.Lock()
		switch {
		case !closed(run.done):
			out = append(out, r.adapter()+" run "+id)
		case !run.reported && r.clock().Sub(run.finished) < grace:
			out = append(out, "unreported result of "+r.adapter()+" run "+id)
		}
		run.mu.Unlock()
	}
	sort.Strings(out)
	return out
}

// CancelActive implements Drainer.
func (r *OpenAICompatRunner) CancelActive(ctx context.Context) {
	r.mu.Lock()
	var active []string
	for id, run := range r.runs {
		if done, _ := run.current(); !closed(done) {
			active = append(active, id)
		}
	}
	r.mu.Unlock()
	for _, id := range active {
		_ = r.Cancel(ctx, Handle{Adapter: r.adapter(), ExternalID: id}, "")
	}
}
