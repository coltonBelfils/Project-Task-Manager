package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"weak"
)

// core is the database handle that Store and Accounts work on, and the one place where their
// transactions begin and end.
type core struct {
	db *sql.DB
	// writes counts the committed write transactions of every core on db (WriteVersion).
	writes *atomic.Int64
}

func newCore(db *sql.DB) core { return core{db: db, writes: writesOf(db)} }

// tx runs fn in a transaction (nil opts: one that may write), commits it if fn succeeds and
// rolls it back if not.
func (c core) tx(ctx context.Context, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	tx, err := c.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if opts == nil {
		c.writes.Add(1)
	}
	return nil
}

// dbWrites holds the write counter of each open database handle. Stores are made per request,
// so the counter belongs to the handle they share. An entry goes when its handle does.
var dbWrites sync.Map // weak.Pointer[sql.DB] -> *atomic.Int64

func writesOf(db *sql.DB) *atomic.Int64 {
	key := weak.Make(db)
	if n, ok := dbWrites.Load(key); ok {
		return n.(*atomic.Int64)
	}
	n, loaded := dbWrites.LoadOrStore(key, new(atomic.Int64))
	if !loaded && db != nil {
		runtime.AddCleanup(db, func(key weak.Pointer[sql.DB]) { dbWrites.Delete(key) }, key)
	}
	return n.(*atomic.Int64)
}

// WriteVersion moves each time a transaction that could write is committed through this
// process's database handle, whichever user's Store or Accounts made it. DataVersion is its counterpart
// for other connections: SQLite's data_version never moves for a connection's own commits. A
// cache of what the store returned is current while neither has moved. Writes made straight on
// the handle (when a token was last used, database administration) are not counted.
func (s *Store) WriteVersion() int64 {
	return s.writes.Load()
}

// Tx is a store transaction bound to the principal. Every resolver, listing and write inside
// the store package receives a *Tx, so ownership scoping and attribution travel with the
// transaction and cannot be skipped by a caller.
type Tx struct {
	*sql.Tx
	userID int64
	// ruleFlagged collects the tasks flagged by completion rules in this transaction.
	ruleFlagged []string
	// graph caches loadGraphTx until the next write.
	graph *graphSnapshot
}

// ExecContext runs a write, which makes the cached task graph out of date.
func (tx *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	tx.graph = nil
	return tx.Tx.ExecContext(ctx, query, args...)
}

// jsonList encodes values for "IN (SELECT value FROM json_each(?))", which takes a list of any
// length as one parameter instead of hitting SQLite's variable limit.
func jsonList[T any](values []T) string {
	if len(values) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(values) // ids and keys always encode
	return string(b)
}

func idList(ids []int64) string { return jsonList(ids) }

// UserID returns the principal the transaction acts as.
func (tx *Tx) UserID() int64 {
	return tx.userID
}

// DB returns the underlying *sql.DB handle.
func (s *Store) DB() *sql.DB {
	return s.db
}

// DataVersion returns SQLite's PRAGMA data_version, which increments whenever
// another connection commits changes to the database.
func (s *Store) DataVersion(ctx context.Context) (int64, error) {
	var v int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA data_version;`).Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

// withTx runs fn in a write transaction. The DSN sets _txlock=immediate, so the write lock
// is taken at BEGIN and concurrent writers in other processes wait out busy_timeout instead
// of failing with SQLITE_BUSY when a deferred read lock cannot be upgraded.
func (s *Store) withTx(ctx context.Context, fn func(*Tx) error) error {
	return s.runTx(ctx, nil, fn)
}

// withReadTx runs fn in a deferred (read) transaction for a consistent snapshot without
// taking the write lock.
func (s *Store) withReadTx(ctx context.Context, fn func(*Tx) error) error {
	return s.runTx(ctx, &sql.TxOptions{ReadOnly: true}, fn)
}

// sharedTxKey carries an outer write transaction in a context so that store calls made
// with that context join it instead of opening their own (see RunInTx).
type sharedTxKey struct{}

func (s *Store) runTx(ctx context.Context, opts *sql.TxOptions, fn func(*Tx) error) error {
	if tx, ok := ctx.Value(sharedTxKey{}).(*Tx); ok && tx != nil {
		// Join the caller's transaction; it owns commit and rollback.
		if tx.userID != s.userID {
			return fmt.Errorf("store: cannot join a transaction of user %d as user %d", tx.userID, s.userID)
		}
		return fn(tx)
	}
	rec := effectsRecorderFrom(ctx)
	if opts != nil {
		rec = nil // a read has no effects
	}
	var before, after effectsSnapshot
	err := s.tx(ctx, opts, func(sqlTx *sql.Tx) (err error) {
		tx := &Tx{Tx: sqlTx, userID: s.userID}
		if rec != nil {
			if before, err = snapshotForEffectsTx(ctx, tx); err != nil {
				return err
			}
		}
		if err := fn(tx); err != nil || rec == nil {
			return err
		}
		after, err = snapshotForEffectsTx(ctx, tx)
		return err
	})
	if err == nil && rec != nil {
		rec.add(diffEffects(before, after))
	}
	return err
}

// RunInTx runs fn inside a single write transaction. Store methods called with the context
// passed to fn join that transaction, so a sequence of ordinary store calls (each with its own
// guardrails) commits or rolls back as one unit.
func (s *Store) RunInTx(ctx context.Context, fn func(ctx context.Context) error) error {
	return s.withTx(ctx, func(tx *Tx) error {
		return fn(context.WithValue(ctx, sharedTxKey{}, tx))
	})
}

type rowScanner interface {
	Scan(dest ...any) error
}
