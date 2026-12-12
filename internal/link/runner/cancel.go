package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"ptm/internal/model"
)

// Why a dispatch run is stopped (runner.cancel's reason, PTM-427). The stop message an agent
// gets names it, so a worker never reports a failover as the user's cancel.
const (
	StopUser          = model.StopUser          // the user cancelled the run
	StopRateLimit     = model.StopRateLimit     // ptm fails over: the model hit a rate limit
	StopProviderError = model.StopProviderError // ptm fails over: the provider returned an error
	StopRedirect      = model.StopRedirect      // the user sent the task to another band or model
	StopEscalation    = model.StopEscalation    // ptm moves the task to a stronger model
	StopSetupFailed   = model.StopSetupFailed   // ptm could not set the run up (its worktree)
)

// stopTail ends every stop message.
const stopTail = " Stop work immediately: make no further edits and end your turn."

// CancelStopText is what an agent in a session the user cancelled is told.
const CancelStopText = "Dispatch run cancelled by the user." + stopTail

// StopText is what an agent in a soft-stopped session is told, for one of the Stop* reasons.
// An empty or unknown reason (such as one recorded before reasons existed) reads as the
// user's cancel.
func StopText(reason string) string {
	switch reason {
	case StopRateLimit:
		return "ptm stopped this dispatch run: the model hit a rate limit, and ptm is failing over to another model, which continues from your committed work." + stopTail
	case StopProviderError:
		return "ptm stopped this dispatch run: the model's provider returned an error, and ptm is failing over to another model, which continues from your committed work." + stopTail
	case StopRedirect:
		return "ptm stopped this dispatch run: the user redirected the task to another model, which continues from your committed work." + stopTail
	case StopSetupFailed:
		return "ptm stopped this dispatch run: it could not set up the run's worktree (a missing or wrong checkout), so this work could never merge." + stopTail
	case StopEscalation:
		return "ptm stopped this dispatch run: the task was escalated to a stronger model, which continues from your committed work." + stopTail
	}
	return CancelStopText
}

// cancelRetention bounds how long a cancelled session is remembered.
const cancelRetention = 7 * 24 * time.Hour

// CancelRegistry records sessions whose dispatch run was soft-stopped (CancelSoftHookStop).
// It is a small JSON file so that `ptm-link hook`, a separate short-lived process, can deny
// a cancelled session's edits even when the ptm-link daemon is not running.
type CancelRegistry struct {
	Path string
	now  func() time.Time
}

type cancelEntry struct {
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
}

// DefaultCancelPath is $XDG_STATE_HOME/ptm/link-cancelled.json, or ~/.local/state/ptm/...
func DefaultCancelPath() string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "ptm", "link-cancelled.json")
}

// NewCancelRegistry returns a registry at path, or at DefaultCancelPath when path is "".
func NewCancelRegistry(path string) *CancelRegistry {
	if path == "" {
		path = DefaultCancelPath()
	}
	return &CancelRegistry{Path: path, now: time.Now}
}

func (r *CancelRegistry) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// Mark records that sessionKey (e.g. "t3:<threadId>") was cancelled.
func (r *CancelRegistry) Mark(sessionKey, reason string) error {
	if sessionKey = strings.TrimSpace(sessionKey); sessionKey == "" {
		return errors.New("cancel registry: empty session key")
	}
	return r.update(func(m map[string]cancelEntry) {
		m[sessionKey] = cancelEntry{Reason: TailExcerpt(reason, 240), At: r.clock().UTC()}
	})
}

// Clear forgets sessionKey (for example when a run is retried in the same thread).
func (r *CancelRegistry) Clear(sessionKey string) error {
	return r.update(func(m map[string]cancelEntry) { delete(m, sessionKey) })
}

// Cancelled reports whether sessionKey was cancelled, and why. A missing or unreadable file
// means nothing is cancelled.
func (r *CancelRegistry) Cancelled(sessionKey string) (bool, string) {
	if r == nil || r.Path == "" || sessionKey == "" {
		return false, ""
	}
	m := r.read()
	e, ok := m[sessionKey]
	if !ok || r.clock().Sub(e.At) > cancelRetention {
		return false, ""
	}
	return true, e.Reason
}

func (r *CancelRegistry) read() map[string]cancelEntry {
	m := map[string]cancelEntry{}
	b, err := os.ReadFile(r.Path)
	if err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

// update rewrites the file under an exclusive lock, dropping expired entries.
func (r *CancelRegistry) update(fn func(map[string]cancelEntry)) error {
	if r.Path == "" {
		return errors.New("cancel registry: no path")
	}
	if err := os.MkdirAll(filepath.Dir(r.Path), 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(r.Path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	m := r.read()
	now := r.clock()
	for k, e := range m {
		if now.Sub(e.At) > cancelRetention {
			delete(m, k)
		}
	}
	fn(m)
	b, _ := json.Marshal(m)
	tmp := r.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, r.Path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
