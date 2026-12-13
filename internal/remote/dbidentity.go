package remote

import (
	"os"
	"sync"
	"time"
)

// DBIdentityWatch reports when the SQLite file at path is no longer the file a server has
// open. A restore that renames a new file over the old one (PUT /v1/admin/db, dbadmin.go)
// gives the new file a different inode, so a single os.Stat of path compared with the open
// file's FileInfo via os.SameFile is enough to catch the swap. The watcher is safe for
// concurrent use.
type DBIdentityWatch struct {
	mu sync.Mutex

	path string
	// openFile is a read-only handle on the database the server has open; its inode is the
	// identity the current path is compared against. os.File is safe for concurrent Stat.
	openFile *os.File
	// checkEvery rate-limits os.Stat: a replacement is rare and each check is a syscall, so
	// checks inside the interval answer "unchanged" without touching the filesystem.
	checkEvery time.Duration
	// clock lets tests make the rate limit expire; nil means time.Now.
	now func() time.Time
	// lastStat is when path was really stat-ed (zero means never).
	lastStat time.Time
	// same is the cached result of the last real comparison.
	same bool
}

// NewDBIdentityWatch watches path against the file the server already has open. checkEvery
// bounds how often the filesystem is consulted; a zero or negative value means always check.
// The caller keeps openFile open: the watcher only Stats it. When openFile cannot be stat-ed
// (or is nil) every check reports "changed", so a server that lost its handle reopens.
// now lets a test make the rate limit expire early; nil means time.Now.
func NewDBIdentityWatch(path string, openFile *os.File, checkEvery time.Duration, now func() time.Time) *DBIdentityWatch {
	return &DBIdentityWatch{
		path:       path,
		openFile:   openFile,
		checkEvery: checkEvery,
		now:        now,
	}
}

// Replaced reports whether path now refers to a different file than openFile. Results are
// cached for checkEvery; a fresh check is one os.Stat plus one os.SameFile.
func (w *DBIdentityWatch) Replaced() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	if w.now != nil {
		now = w.now()
	}
	if w.checkEvery > 0 && !w.lastStat.IsZero() && now.Sub(w.lastStat) < w.checkEvery {
		return !w.same
	}
	w.lastStat = now
	if w.openFile == nil {
		w.same = false
		return true
	}
	info, err := w.openFile.Stat()
	if err != nil {
		// The handle is gone or unusable: the server is serving a database it cannot
		// identify, so treat it as replaced.
		w.same = false
		return true
	}
	cur, err := os.Stat(w.path)
	if err != nil {
		// The path is gone: the file was renamed away, or not yet replaced. Either way the
		// open handle is not the file at path any more.
		w.same = false
		return true
	}
	w.same = os.SameFile(info, cur)
	return !w.same
}

// Exists reports whether a file is at path now (a restore may be between its rename and its
// cleanup, or the path may have been renamed away).
func (w *DBIdentityWatch) Exists() bool {
	_, err := os.Stat(w.path)
	return err == nil
}

// Rebind adopts the file now at path as the open database. It returns false, changing
// nothing, when there is no file there yet.
func (w *DBIdentityWatch) Rebind() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	f, err := os.Open(w.path)
	if err != nil {
		return false
	}
	if w.openFile != nil {
		_ = w.openFile.Close()
	}
	w.openFile, w.same, w.lastStat = f, true, time.Time{}
	return true
}

// Close releases the handle on the database file.
func (w *DBIdentityWatch) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.openFile != nil {
		_ = w.openFile.Close()
		w.openFile = nil
	}
}
