package link

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"ptm/internal/model"
)

// maxProgram caps the size of a downloaded ptm-link.
const maxProgram = 128 << 20

const updateTries = 3

var (
	updateRetry    = time.Minute
	errBadDownload = errors.New("bad download")
)

// Updater replaces the running ptm-link with the build the server offers, when it differs.
type Updater struct {
	Exe string // the running program, symlinks resolved
	// Refresh runs once the new program is in place, such as to let it set up its hooks.
	Refresh func(ctx context.Context, exe string) error
	// Drain, when set, runs after the program was replaced and before Done: it returns once
	// restarting would lose no work.
	Drain func(ctx context.Context)
	// Done is called after the program was replaced: ptm-link should restart.
	Done func()
	Logf func(string, ...any)

	mu   sync.Mutex
	own  string // hash of Exe, once known
	busy bool
}

// Build is the hash of the running program, or "" if it cannot be read.
func (u *Updater) Build() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.own == "" {
		u.own, _ = fileHash(u.Exe)
	}
	return u.own
}

// Offer starts an update to b, unless ptm-link already runs it or is updating.
func (u *Updater) Offer(ctx context.Context, c Client, b model.LinkBuild) {
	own := u.Build()
	u.mu.Lock()
	if own == "" || b.SHA256 == "" || b.SHA256 == own || u.busy {
		u.mu.Unlock()
		return
	}
	u.busy = true
	u.mu.Unlock()
	go func() {
		// The server offers a build once per connection, so a failed download is retried here.
		var err error
		for try := 0; try < updateTries; try++ {
			if try > 0 {
				u.Logf("update to %s failed: %v; trying again", short(b.SHA256), err)
				select {
				case <-ctx.Done():
				case <-time.After(time.Duration(try) * updateRetry):
				}
			}
			if ctx.Err() != nil {
				break
			}
			var app *model.AppError
			var status statusError
			if err = u.update(ctx, c, b); err == nil || errors.As(err, &app) || errors.As(err, &status) || errors.Is(err, errBadDownload) {
				break // only network trouble is worth another try
			}
		}
		if err != nil {
			u.mu.Lock()
			u.busy = false
			u.mu.Unlock()
			u.Logf("update to %s failed: %v", short(b.SHA256), err)
			return
		}
		// busy stays set: the restart is on its way, and a later build is offered again then.
		if u.Drain != nil {
			u.Drain(ctx)
			if ctx.Err() != nil {
				return // ptm-link is stopping anyway; it must not restart itself
			}
		}
		u.Logf("updated %s from %s to %s; restarting", u.Exe, short(own), short(b.SHA256))
		if u.Done != nil {
			u.Done()
		}
	}()
}

func (u *Updater) update(ctx context.Context, c Client, b model.LinkBuild) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	resp, err := c.request(ctx, "GET", "/link/"+b.File, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tmp, err := os.CreateTemp(filepath.Dir(u.Exe), ".ptm-link-update-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once it is renamed
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, maxProgram+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > maxProgram {
		return fmt.Errorf("%w: it is too large", errBadDownload)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != b.SHA256 {
		return fmt.Errorf("%w: its hash is %s, not %s", errBadDownload, short(got), short(b.SHA256))
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), u.Exe); err != nil {
		return err
	}
	u.mu.Lock()
	u.own = b.SHA256
	u.mu.Unlock()
	if u.Refresh != nil {
		if err := u.Refresh(ctx, u.Exe); err != nil {
			u.Logf("the new ptm-link could not refresh its hooks: %v", err)
		}
	}
	return nil
}

func fileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
