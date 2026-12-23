package link

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"ptm/internal/link/runner"
)

// The server sends a runner.launch again when it got no answer. If ptm-link was killed after it
// started the worker, only this record keeps the repeat from starting a second one (PTM-918).

// ErrCodeLaunchInterrupted answers a launch that ptm-link began before it was killed: whether its
// worker runs is not known, so none is started.
const ErrCodeLaunchInterrupted = "LAUNCH_INTERRUPTED"

// launchesKept is how long a launch is remembered. A run's launch stays open while the server is
// down, so this is longer than any likely outage.
const launchesKept = 14 * 24 * time.Hour

// launchLog is the record of begun launches: launches.json next to the saved runs.
type launchLog struct {
	d    *Daemon
	path string // "" keeps no record
}

type begunLaunch struct {
	At     time.Time      `json:"at"`
	Handle *runner.Handle `json:"handle,omitempty"` // nil until the launch has returned
}

func (d *Daemon) launches() launchLog {
	if d.RunStateDir == "" {
		return launchLog{d: d}
	}
	return launchLog{d: d, path: filepath.Join(d.RunStateDir, "launches.json")}
}

// read returns the launches begun lately. The caller holds d.launchMu.
func (l launchLog) read() (map[string]begunLaunch, error) {
	all := map[string]begunLaunch{}
	b, err := os.ReadFile(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, err
	}
	for id, b := range all {
		if time.Since(b.At) > launchesKept {
			delete(all, id)
		}
	}
	return all, nil
}

func (l launchLog) known(id string) bool {
	if l.path == "" {
		return false
	}
	l.d.launchMu.Lock()
	defer l.d.launchMu.Unlock()
	all, err := l.read()
	_, ok := all[id]
	return err == nil && ok
}

// set records a launch; nil forgets it.
func (l launchLog) set(id string, b *begunLaunch) error {
	l.d.launchMu.Lock()
	defer l.d.launchMu.Unlock()
	all, err := l.read()
	if err != nil {
		all = map[string]begunLaunch{} // unreadable: start over
	}
	delete(all, id)
	if b != nil {
		all[id] = *b
	}
	raw, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return runner.WriteFileAtomic(l.path, raw)
}

// once runs launch for the command id unless it was begun before; then it returns the handle of
// that time. A launch that fails has started nothing and may be tried again.
func (l launchLog) once(id string, launch func() (runner.Handle, error)) (runner.Handle, error) {
	if l.path == "" || id == "" {
		return launch()
	}
	l.d.launchMu.Lock()
	all, err := l.read()
	l.d.launchMu.Unlock()
	if err != nil {
		l.d.Logf("launch record: %v", err)
	}
	if b, ok := all[id]; ok {
		if b.Handle == nil {
			return runner.Handle{}, newCmdError(ErrCodeLaunchInterrupted,
				"ptm-link on "+l.d.Machine+" was stopped while it started this worker, so it is not known whether it runs; no second one was started",
				"Look for the worker on that machine before you dispatch the task again.")
		}
		return *b.Handle, nil
	}
	begun := begunLaunch{At: time.Now().UTC()}
	if err := l.set(id, &begun); err != nil {
		l.d.Logf("launch record: %v", err) // the launch matters more than the record
	}
	h, err := launch()
	if err != nil {
		if err := l.set(id, nil); err != nil {
			l.d.Logf("launch record: %v", err)
		}
		return h, err
	}
	begun.Handle = &h
	if err := l.set(id, &begun); err != nil {
		l.d.Logf("launch record: %v", err)
	}
	return h, nil
}
