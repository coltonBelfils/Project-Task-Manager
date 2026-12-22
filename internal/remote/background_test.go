package remote

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"ptm/internal/dispatch"
)

// Work handed over while the server stops either ends before stopDispatch returns, so before
// the database closes, or never starts (PTM-951).
func TestNoBackgroundWorkAfterTheServerStopped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ptm.db")
	for range 40 {
		app := newApp(t, path)
		var stopped, late atomic.Bool
		note := func() {
			if stopped.Load() {
				late.Store(true)
			}
		}
		ready, ended := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(ended)
			close(ready)
			for range 300 {
				app.background(1, "test", func(context.Context, *dispatch.Orchestrator) error { return nil }, note, note)
			}
		}()
		<-ready
		app.stopDispatch()
		stopped.Store(true)
		<-ended
		app.disp().wg.Wait()
		if late.Load() {
			t.Fatal("background work ran after the server stopped")
		}
		if err := app.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A sweep the stopping server refuses does not leave its user marked as being swept (PTM-839).
func TestARefusedSweepIsNotLeftRunning(t *testing.T) {
	app := newApp(t, filepath.Join(t.TempDir(), "ptm.db"))
	app.stopDispatch()
	app.sweep(1, false, "test", func(context.Context, *dispatch.Orchestrator) error { return nil })
	d := app.disp()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.sweeping) != 0 {
		t.Fatalf("still sweeping: %v", d.sweeping)
	}
}
