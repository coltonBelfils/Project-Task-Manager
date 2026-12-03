package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// MigrationSet is an ordered set of NNN_name.sql migrations in Dir of FS. The main ptm
// database uses the embedded set in this package; other databases (such as the separate
// feedback database) bring their own and open with OpenSet.
type MigrationSet struct {
	FS  fs.FS
	Dir string
}

var mainMigrations = MigrationSet{FS: migrationsFS, Dir: "migrations"}

// Journal modes accepted by Options.JournalMode.
const (
	JournalWAL      = "wal"
	JournalDelete   = "delete"
	JournalTruncate = "truncate"
	JournalPersist  = "persist"
)

// ValidJournalModes lists the journal modes Options.JournalMode accepts.
var ValidJournalModes = []string{JournalWAL, JournalDelete, JournalTruncate, JournalPersist}

// Options tunes how Open configures the SQLite connection.
type Options struct {
	// JournalMode is the SQLite journal mode: wal (default), delete, truncate or persist.
	// WAL needs shared memory between processes on one host, so it does not work on network
	// filesystems (NFS, Amazon EFS); use a rollback-journal mode such as delete there.
	JournalMode string
}

// NormalizeJournalMode lowercases and validates a journal mode; empty means wal.
func NormalizeJournalMode(mode string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		return JournalWAL, nil
	}
	for _, v := range ValidJournalModes {
		if m == v {
			return m, nil
		}
	}
	return "", fmt.Errorf("invalid journal mode %q (valid: %s)", mode, strings.Join(ValidJournalModes, ", "))
}

// Open opens (or creates) the SQLite database with WAL, foreign keys, and busy timeout enabled,
// and applies any pending embedded migrations.
func Open(dbPath string) (*sql.DB, error) {
	return OpenWithOptions(dbPath, Options{})
}

// OpenWithOptions is Open with a configurable journal mode.
func OpenWithOptions(dbPath string, opts Options) (*sql.DB, error) {
	mode, err := NormalizeJournalMode(opts.JournalMode)
	if err != nil {
		return nil, err
	}
	return openDB(dbPath, mode, mainMigrations, ensureDBDir)
}

// OpenSet opens (or creates) a SQLite database configured like the main ptm database and
// applies the given migration set to it instead of the main schema.
func OpenSet(dbPath string, opts Options, set MigrationSet) (*sql.DB, error) {
	mode, err := NormalizeJournalMode(opts.JournalMode)
	if err != nil {
		return nil, err
	}
	return openDB(dbPath, mode, set, ensureDBDir)
}

func openDB(dbPath, journalMode string, set MigrationSet, ensureDirFn func(string, os.FileMode) (error, error)) (*sql.DB, error) {
	var dirPermErr error
	// SQLite URIs (file:...) and :memory: are not plain paths: filepath.Dir would create a
	// bogus "file:" directory under the cwd, so leave them to SQLite.
	if isPlainPath(dbPath) {
		var err error
		dirPermErr, err = ensureDirFn(filepath.Dir(dbPath), 0o755)
		if err != nil {
			return nil, err
		}
	}

	dsn := buildDSN(dbPath, journalMode)
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Serialize writes cleanly within a single process while WAL handles cross-process readers/writers.
	conn.SetMaxOpenConns(1)

	// fail wraps an open-time error with the underlying permission problem, when there is
	// one, so the CLI can report FORBIDDEN with a --db hint instead of a bare SQLite error.
	fail := func(prefix string, err error) (*sql.DB, error) {
		_ = conn.Close()
		if cause := permissionCause(dbPath, dirPermErr); cause != nil {
			return nil, fmt.Errorf("cannot access db %s: %w (sqlite: %w)", dbPath, cause, err)
		}
		if prefix != "" {
			return nil, fmt.Errorf("%s: %w", prefix, err)
		}
		return nil, err
	}

	if err := pingWithBusyRetry(conn, 5*time.Second); err != nil {
		return fail("ping sqlite", err)
	}
	if err := applyPragmas(conn, journalMode); err != nil {
		return fail("", err)
	}
	if err := migrateWithBackup(conn, set, dbPath, 0); err != nil {
		return fail("", err)
	}
	return conn, nil
}

// isPlainPath reports whether dbPath is a filesystem path rather than :memory: or a URI.
func isPlainPath(dbPath string) bool {
	return dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:")
}

// permissionCause returns the permission error behind a failed open, or nil: the directory
// check from ensureDBDir, an unreadable or read-only database file, or, when the file does
// not exist yet, a directory we cannot create it in.
func permissionCause(dbPath string, dirPermErr error) error {
	if dirPermErr != nil {
		return dirPermErr
	}
	if !isPlainPath(dbPath) || strings.Contains(dbPath, "?") {
		return nil
	}
	_, statErr := os.Stat(dbPath)
	switch {
	case errors.Is(statErr, fs.ErrPermission):
		return statErr
	case statErr == nil:
		f, err := os.OpenFile(dbPath, os.O_RDWR, 0)
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return err
			}
			return nil
		}
		_ = f.Close()
	case errors.Is(statErr, fs.ErrNotExist):
		f, err := os.CreateTemp(filepath.Dir(dbPath), ".ptm-access-*")
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return fmt.Errorf("cannot create %s: %w", dbPath, err)
			}
			return nil
		}
		_ = f.Close()
		_ = os.Remove(f.Name())
	}
	return nil
}

// pingWithBusyRetry opens the first connection, retrying while SQLite reports BUSY. The DSN's
// journal_mode pragma has to upgrade a shared lock to an exclusive one on a database that is
// not yet in WAL mode; when another process is doing the same, SQLite returns SQLITE_BUSY at
// once instead of calling the busy handler (it would deadlock), so busy_timeout does not help.
func pingWithBusyRetry(conn *sql.DB, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	delay := 5 * time.Millisecond
	for {
		err := conn.Ping()
		if err == nil || !isBusyErr(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(delay)
		if delay < 200*time.Millisecond {
			delay *= 2
		}
	}
}

func isBusyErr(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

func ensureDBDir(dir string, perm os.FileMode) (permErr error, err error) {
	return ensureDBDirWith(dir, perm, os.Stat, os.Lstat, os.Mkdir)
}

// ensureDBDirWith ensures dir exists while avoiding os.MkdirAll's misleading EEXIST return
// when stat/lstat on an existing directory is denied by a sandbox or filesystem permissions.
func ensureDBDirWith(
	dir string,
	perm os.FileMode,
	statFn, lstatFn func(string) (os.FileInfo, error),
	mkdirFn func(string, os.FileMode) error,
) (permErr error, err error) {
	dir = filepath.Clean(dir)

	info, statErr := statFn(dir)
	if statErr == nil {
		if info.IsDir() {
			return nil, nil
		}
		return nil, fmt.Errorf("db directory %s is not a directory", dir)
	}
	if errors.Is(statErr, fs.ErrPermission) {
		// Directory may already exist even though stat is denied (e.g. sandboxed ~/.local/share/ptm);
		// defer to SQLite to open the database directly and report this permission error if it fails.
		return statErr, nil
	}
	if !errors.Is(statErr, fs.ErrNotExist) {
		return nil, fmt.Errorf("check db directory %s: %w", dir, statErr)
	}

	if linfo, lerr := lstatFn(dir); lerr == nil && linfo.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("db directory %s is a broken symlink", dir)
	}

	var parentPermErr error
	if parent := filepath.Dir(dir); parent != dir {
		var parentErr error
		parentPermErr, parentErr = ensureDBDirWith(parent, perm, statFn, lstatFn, mkdirFn)
		if parentErr != nil {
			return nil, parentErr
		}
	}

	mkErr := mkdirFn(dir, perm)
	if mkErr == nil {
		return nil, nil
	}
	if errors.Is(mkErr, fs.ErrExist) {
		info2, statErr2 := statFn(dir)
		if statErr2 == nil {
			if info2.IsDir() {
				return nil, nil
			}
			return nil, fmt.Errorf("db directory %s is not a directory", dir)
		}
		if errors.Is(statErr2, fs.ErrPermission) {
			return statErr2, nil
		}
	}
	if parentPermErr != nil && !errors.Is(mkErr, fs.ErrPermission) {
		return nil, fmt.Errorf("create db directory %s: %w (%w)", dir, parentPermErr, mkErr)
	}
	return nil, fmt.Errorf("create db directory %s: %w", dir, mkErr)
}

// synchronousFor returns NORMAL for WAL (durable enough there) and FULL for rollback
// journals, where NORMAL can lose the last transactions on power loss.
func synchronousFor(journalMode string) string {
	if journalMode == JournalWAL {
		return "NORMAL"
	}
	return "FULL"
}

func buildDSN(dbPath, journalMode string) string {
	sep := "?"
	if strings.Contains(dbPath, "?") {
		sep = "&"
	}
	return dbPath + sep + "_pragma=journal_mode(" + strings.ToUpper(journalMode) + ")&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)&_pragma=synchronous(" + synchronousFor(journalMode) + ")&_txlock=immediate"
}

func applyPragmas(conn *sql.DB, journalMode string) error {
	pragmas := []string{
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA synchronous = " + synchronousFor(journalMode) + ";",
	}
	for _, p := range pragmas {
		if _, err := conn.Exec(p); err != nil {
			return fmt.Errorf("apply pragma %q: %w", p, err)
		}
	}
	// Journal mode changes fail silently on :memory:, so run it best-effort for in-memory tests.
	_, _ = conn.Exec("PRAGMA journal_mode = " + strings.ToUpper(journalMode) + ";")
	return nil
}

type migrationFile struct {
	version int
	name    string
	sql     string
}

const maxMigrationBackups = 5

// Migrate runs all embedded SQL migrations that have not yet been recorded in schema_migrations.
func Migrate(conn *sql.DB) error {
	return migrateWithBackup(conn, mainMigrations, "", 0)
}

// migrateTo applies pending migrations up to and including maxVersion (0 means all).
func migrateTo(conn *sql.DB, maxVersion int) error {
	return migrateWithBackup(conn, mainMigrations, "", maxVersion)
}

func allowNewerSchema() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("PTM_ALLOW_NEWER_SCHEMA")))
	return v == "1" || v == "true" || v == "yes"
}

func loadMigrations() ([]migrationFile, error) {
	return loadMigrationSet(mainMigrations)
}

func loadMigrationSet(set MigrationSet) ([]migrationFile, error) {
	entries, err := fs.ReadDir(set.FS, set.Dir)
	if err != nil {
		return nil, fmt.Errorf("read migrations: %w", err)
	}

	var migrations []migrationFile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		parts := strings.SplitN(e.Name(), "_", 2)
		ver, err := strconv.Atoi(parts[0])
		if err != nil {
			return nil, fmt.Errorf("invalid migration filename %q: %w", e.Name(), err)
		}
		content, err := fs.ReadFile(set.FS, path.Join(set.Dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", e.Name(), err)
		}
		migrations = append(migrations, migrationFile{
			version: ver,
			name:    e.Name(),
			sql:     string(content),
		})
	}
	sort.Slice(migrations, func(i, j int) bool {
		return migrations[i].version < migrations[j].version
	})
	return migrations, nil
}

func migrateWithBackup(conn *sql.DB, set MigrationSet, dbPath string, maxVersion int) error {
	if _, err := conn.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL);`); err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}

	migrations, err := loadMigrationSet(set)
	if err != nil {
		return err
	}

	applied := make(map[int]bool)
	currentVer := 0
	rows, err := conn.Query(`SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("query schema_migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan schema_migrations: %w", err)
		}
		applied[v] = true
		if v > currentVer {
			currentVer = v
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate schema_migrations: %w", err)
	}
	_ = rows.Close()

	if maxVersion == 0 && len(migrations) > 0 {
		highestEmbedded := migrations[len(migrations)-1].version
		if currentVer > highestEmbedded && !allowNewerSchema() {
			return fmt.Errorf(
				"database schema version %d is newer than this ptm binary (supports up to %d); upgrade ptm or set PTM_ALLOW_NEWER_SCHEMA=1 to override",
				currentVer, highestEmbedded,
			)
		}
	}

	hasPending := false
	for _, m := range migrations {
		if maxVersion > 0 && m.version > maxVersion {
			break
		}
		if !applied[m.version] {
			hasPending = true
			break
		}
	}

	if hasPending && currentVer > 0 {
		if err := backupBeforeMigrate(conn, dbPath, currentVer); err != nil {
			return err
		}
	}

	for _, m := range migrations {
		if maxVersion > 0 && m.version > maxVersion {
			break
		}
		if applied[m.version] {
			continue
		}
		if err := applyMigration(conn, m); err != nil {
			return err
		}
	}
	return nil
}

func cleanBackupDBPath(dbPath string) string {
	p := strings.TrimSpace(dbPath)
	if p == "" || p == ":memory:" || strings.HasPrefix(p, "file:") {
		return ""
	}
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		p = p[:idx]
	}
	return p
}

func backupBeforeMigrate(conn *sql.DB, dbPath string, oldVersion int) error {
	cleanPath := cleanBackupDBPath(dbPath)
	if cleanPath == "" {
		return nil
	}
	// Skip empty/0-byte databases.
	info, err := os.Stat(cleanPath)
	if err != nil || info.Size() == 0 {
		return nil
	}

	backupPath := fmt.Sprintf("%s.bak-v%d", cleanPath, oldVersion)
	// A unique temp file per process: concurrent first opens of an old database would
	// otherwise VACUUM INTO the same path and fail. VACUUM INTO accepts an empty file.
	tmpFile, err := os.CreateTemp(filepath.Dir(cleanPath), filepath.Base(backupPath)+".*.tmp")
	if err != nil {
		return fmt.Errorf("backup database before migration: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()

	escaped := strings.ReplaceAll(tmpPath, "'", "''")
	if _, err := conn.Exec(fmt.Sprintf("VACUUM INTO '%s'", escaped)); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("backup database before migration: %w", err)
	}
	if err := os.Rename(tmpPath, backupPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("finalize migration backup %s: %w", backupPath, err)
	}
	pruneMigrationBackups(cleanPath, maxMigrationBackups)
	return nil
}

func pruneMigrationBackups(cleanPath string, keep int) {
	if keep <= 0 {
		return
	}
	prefix := cleanPath + ".bak-v"
	matches, err := filepath.Glob(prefix + "*")
	if err != nil || len(matches) <= keep {
		return
	}
	type bakEntry struct {
		path string
		ver  int
	}
	var entries []bakEntry
	for _, m := range matches {
		verStr := strings.TrimPrefix(m, prefix)
		v, err := strconv.Atoi(verStr)
		if err != nil {
			continue
		}
		entries = append(entries, bakEntry{path: m, ver: v})
	}
	if len(entries) <= keep {
		return
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].ver > entries[j].ver
	})
	for _, e := range entries[keep:] {
		_ = os.Remove(e.path)
	}
}

// foreignKeysOffMarker as the first line of a migration runs it with foreign_keys=OFF, which
// SQLite requires to rebuild a table that other tables reference. PRAGMA foreign_keys is a
// no-op inside a transaction, so it is switched on a pinned connection around the transaction,
// and PRAGMA foreign_key_check must come back clean before the migration commits.
const foreignKeysOffMarker = "-- ptm:foreign-keys-off"

func applyMigration(conn *sql.DB, m migrationFile) (err error) {
	ctx := context.Background()
	c, err := conn.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migration %s: acquire connection: %w", m.name, err)
	}
	defer c.Close()

	fkOff := strings.HasPrefix(strings.TrimSpace(m.sql), foreignKeysOffMarker)
	if fkOff {
		if _, err := c.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
			return fmt.Errorf("migration %s: disable foreign keys: %w", m.name, err)
		}
		defer func() {
			if _, onErr := c.ExecContext(ctx, `PRAGMA foreign_keys = ON`); onErr != nil && err == nil {
				err = fmt.Errorf("migration %s: re-enable foreign keys: %w", m.name, onErr)
			}
		}()
	}

	// BEGIN IMMEDIATE (via _txlock) serializes concurrent first-run migrations across
	// processes; the applied check happens inside the transaction so a second process
	// skips a migration the first one just committed.
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %s: %w", m.name, err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, m.version).Scan(&exists); err != nil {
		return fmt.Errorf("check migration %d: %w", m.version, err)
	}
	if exists > 0 {
		return tx.Rollback()
	}
	if _, err := tx.ExecContext(ctx, m.sql); err != nil {
		return fmt.Errorf("execute migration %s: %w", m.name, err)
	}
	if fkOff {
		if err := foreignKeyCheckTx(ctx, tx); err != nil {
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`, m.version, now); err != nil {
		return fmt.Errorf("record migration %s: %w", m.name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %s: %w", m.name, err)
	}
	return nil
}

func foreignKeyCheckTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("foreign_key_check: %w", err)
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var table, parent string
		var rowid sql.NullInt64
		var fkid int
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return fmt.Errorf("foreign_key_check: %w", err)
		}
		problems = append(problems, fmt.Sprintf("%s row %d -> %s", table, rowid.Int64, parent))
		if len(problems) >= 10 {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("foreign key violations after migration: %s", strings.Join(problems, "; "))
	}
	return nil
}
