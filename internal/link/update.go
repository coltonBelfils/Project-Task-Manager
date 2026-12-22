package link

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"ptm/internal/link/runner"
	"ptm/internal/model"
)

// maxProgram caps the size of a downloaded ptm-link.
const maxProgram = 128 << 20

const updateTries = 3

// PreviousSuffix, added to the program's path, names the copy of the program that the last
// update replaced: the way back from a build that runs but does not work.
const PreviousSuffix = ".previous"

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

	mu      sync.Mutex
	own     string // hash of Exe, once known
	refused string // hash of an offered build that does not run here
	busy    bool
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
	if own == "" || b.SHA256 == "" || b.SHA256 == own || b.SHA256 == u.refused || u.busy {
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
	// A program that does not even start would be restarted forever by the service manager,
	// and never connect to be offered a fixed build.
	if err := runs(ctx, tmp.Name()); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		u.mu.Lock()
		u.refused = b.SHA256
		u.mu.Unlock()
		return fmt.Errorf("%w: it does not run on this computer: %v", errBadDownload, err)
	}
	if err := keepPrevious(u.Exe); err != nil {
		return fmt.Errorf("could not keep a copy of the running program: %w", err)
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

// runs checks that the program at path starts on this computer, with a command every
// ptm-link has and that changes nothing.
func runs(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for try := 0; ; try++ {
		out, err := exec.CommandContext(ctx, path, "help").CombinedOutput()
		if errors.Is(err, syscall.ETXTBSY) && try < 20 {
			// A command started while the download was being written still holds it open.
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if err != nil {
			return errors.New(strings.TrimSpace(err.Error() + ": " + runner.TailExcerpt(string(out), 500)))
		}
		return nil
	}
}

// keepPrevious saves the program at exe beside it, as exe + PreviousSuffix, replacing the
// copy an earlier update left.
func keepPrevious(exe string) error {
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".ptm-link-update-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once it is renamed
	defer tmp.Close()
	old, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer old.Close()
	if _, err := io.Copy(tmp, old); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), exe+PreviousSuffix)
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
