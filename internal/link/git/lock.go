package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"ptm/internal/projpath"
)

// ptm-link runs several git commands at once, and git itself refuses rather than waits when two
// processes change the same ref, index or worktree list. So every operation that changes a
// repository holds its lock: a channel between this process's goroutines, and a file lock on
// <git common dir>/ptm/repo.lock between processes.

// repoTurns has a one-slot channel for each repository's common dir. It belongs to the process,
// not to an Engine: ptm-link makes a new Engine for each command.
var repoTurns sync.Map

const lockPoll = 50 * time.Millisecond

// repoLock is the lock an operation holds on a repository. The operations it calls find it in
// their context and share it.
type repoLock struct {
	dir  string
	turn chan struct{}
	file *os.File // nil where the file system has no file locks
	held bool
}

type repoLockKey struct{}

// lockRepo takes the lock of the repository that dir belongs to, waiting for it until ctx ends.
// The caller must call unlock, and pass the returned context on. If dir is in no repository it
// locks nothing: the operation itself reports that.
func (e *Engine) lockRepo(ctx context.Context, dir string) (_ context.Context, unlock func(), err error) {
	if dir = projpath.Resolve(dir); dir == "" {
		return ctx, func() {}, nil
	}
	common, err := e.commonDir(ctx, dir)
	if err != nil {
		return ctx, func() {}, nil
	}
	if l, _ := ctx.Value(repoLockKey{}).(*repoLock); l != nil && l.held && l.dir == common {
		return ctx, func() {}, nil
	}
	turn, _ := repoTurns.LoadOrStore(common, make(chan struct{}, 1))
	l := &repoLock{dir: common, turn: turn.(chan struct{})}
	if err := l.acquire(ctx); err != nil {
		return ctx, func() {}, err
	}
	return context.WithValue(ctx, repoLockKey{}, l), l.release, nil
}

// withoutRepoLock runs f with the lock that ctx carries given up, and takes it again before it
// returns. The repository may have changed in between.
func withoutRepoLock(ctx context.Context, f func(ctx context.Context) error) error {
	l, _ := ctx.Value(repoLockKey{}).(*repoLock)
	if l == nil || !l.held {
		return f(ctx)
	}
	l.release()
	err := f(context.WithValue(ctx, repoLockKey{}, (*repoLock)(nil)))
	return errors.Join(err, l.acquire(ctx))
}

func (l *repoLock) acquire(ctx context.Context) error {
	busy := func() error {
		return &Error{Code: ErrRepoBusy, Message: fmt.Sprintf("another git operation of ptm still holds %s", l.dir), Hint: "try again", Err: ctx.Err()}
	}
	select {
	case l.turn <- struct{}{}:
	case <-ctx.Done():
		return busy()
	}
	file, err := lockFile(ctx, filepath.Join(l.dir, "ptm", "repo.lock"))
	if err != nil {
		<-l.turn
		if ctx.Err() != nil {
			return busy()
		}
		return err
	}
	l.file, l.held = file, true
	return nil
}

func (l *repoLock) release() {
	if !l.held {
		return
	}
	l.held = false
	if l.file != nil {
		_ = l.file.Close() // gives the file lock up
		l.file = nil
	}
	<-l.turn
}

// lockFile locks the file at path, creating it if needed. The system gives the lock up when the
// file is closed or the process ends, so a crash leaves nothing behind.
func lockFile(ctx context.Context, path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, nil // no file locks here, as on some network drives
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(lockPoll):
		}
	}
}
