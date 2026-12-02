// Package remote serves ptm's MCP tools over HTTP for hosted deployments (ptm mcp --http,
// AWS Lambda): bearer-token auth, an Origin allowlist, a health check, and admin endpoints to
// download a snapshot of the database or replace it with an uploaded one.
package remote

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"ptm/internal/db"
	"ptm/internal/mcp"
	"ptm/internal/store"
)

const (
	// MinTokenLength is the shortest bearer token New accepts.
	MinTokenLength = 16
	// MaxUploadBytes caps a compressed PUT /admin/db body. AWS Lambda Function URLs reject
	// payloads above 6 MB anyway; SQLite files compress well, so this covers large databases.
	MaxUploadBytes = 64 << 20
	// MaxRestoredDBBytes caps the decompressed size of an uploaded database.
	MaxRestoredDBBytes = 512 << 20
)

// Config configures a remote App.
type Config struct {
	DBPath      string
	JournalMode string
	// Tokens are the accepted bearer tokens (several allow rotation). Required unless AllowNoAuth.
	Tokens []string
	// AllowNoAuth disables bearer auth: only for loopback-only listeners.
	AllowNoAuth bool
	// AllowedOrigins lists browser Origins allowed to call the server. Requests without an
	// Origin header (CLIs, agents, server-side connectors) are always allowed.
	AllowedOrigins []string
	MCP            mcp.Options
	// Logger receives one line per request; nil disables request logging.
	Logger *log.Logger
}

// App is the HTTP application. It owns the database connection and reopens it when the file
// is replaced (by a restore here or on another instance sharing the same filesystem).
type App struct {
	cfg       Config
	tokenSums [][sha256.Size]byte

	mu     sync.RWMutex
	conn   *sql.DB
	srv    *mcp.Server
	dbFile os.FileInfo
}

// ParseTokens splits a comma- or whitespace-separated token list, dropping empty entries.
func ParseTokens(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\t' || r == '\r'
	})
	return slices.DeleteFunc(fields, func(s string) bool { return s == "" })
}

// New validates cfg and opens the database.
func New(cfg Config) (*App, error) {
	if strings.TrimSpace(cfg.DBPath) == "" {
		return nil, errors.New("remote: DBPath is required")
	}
	if len(cfg.Tokens) == 0 && !cfg.AllowNoAuth {
		return nil, errors.New("remote: at least one bearer token is required (set PTM_MCP_TOKENS)")
	}
	a := &App{cfg: cfg}
	for _, tok := range cfg.Tokens {
		if len(tok) < MinTokenLength {
			return nil, fmt.Errorf("remote: bearer tokens must be at least %d characters", MinTokenLength)
		}
		a.tokenSums = append(a.tokenSums, sha256.Sum256([]byte(tok)))
	}
	if err := a.open(); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *App) open() error {
	conn, err := db.OpenWithOptions(a.cfg.DBPath, db.Options{JournalMode: a.cfg.JournalMode})
	if err != nil {
		return fmt.Errorf("open database %s: %w", a.cfg.DBPath, err)
	}
	info, err := os.Stat(a.cfg.DBPath)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("stat database %s: %w", a.cfg.DBPath, err)
	}
	a.conn = conn
	a.dbFile = info
	a.srv = mcp.NewServer(store.New(conn), a.cfg.MCP)
	return nil
}

// Close closes the database connection.
func (a *App) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conn == nil {
		return nil
	}
	err := a.conn.Close()
	a.conn = nil
	return err
}

// refreshIfReplaced reopens the database when the file at DBPath is no longer the one this
// App has open, so a warm instance never keeps serving a database another instance replaced.
func (a *App) refreshIfReplaced() error {
	info, err := os.Stat(a.cfg.DBPath)
	if err != nil {
		return fmt.Errorf("stat database: %w", err)
	}
	a.mu.RLock()
	same := a.dbFile != nil && os.SameFile(info, a.dbFile)
	a.mu.RUnlock()
	if same {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if info2, err := os.Stat(a.cfg.DBPath); err == nil && a.dbFile != nil && os.SameFile(info2, a.dbFile) {
		return nil
	}
	if a.conn != nil {
		_ = a.conn.Close()
		a.conn = nil
	}
	return a.open()
}

// Handler returns the HTTP routes:
//
//	GET  /healthz   unauthenticated liveness check
//	POST /mcp       MCP Streamable HTTP endpoint (auth)
//	GET  /admin/db  gzip-compressed consistent snapshot of the database (auth)
//	PUT  /admin/db  replace the database with a gzip-compressed SQLite file (auth;
//	                ?replace=1 is required when the current database has projects)
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.Handle("/mcp", a.guard(http.HandlerFunc(a.serveMCP)))
	mux.Handle("GET /admin/db", a.guard(http.HandlerFunc(a.serveBackup)))
	mux.Handle("PUT /admin/db", a.guard(http.HandlerFunc(a.serveRestore)))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not found: the MCP endpoint is POST /mcp")
	})
	return a.logRequests(mux)
}

func (a *App) serveMCP(w http.ResponseWriter, r *http.Request) {
	if err := a.refreshIfReplaced(); err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	a.srv.HTTPHandler().ServeHTTP(w, r)
}

// guard enforces the Origin allowlist and bearer-token auth.
func (a *App) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && !slices.Contains(a.cfg.AllowedOrigins, origin) {
			writeError(w, http.StatusForbidden, fmt.Sprintf("origin %q is not allowed", origin))
			return
		}
		if !a.cfg.AllowNoAuth && !a.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ptm"`)
			writeError(w, http.StatusUnauthorized, "missing or invalid bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) authorized(r *http.Request) bool {
	scheme, tok, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(tok)))
	match := 0
	for _, want := range a.tokenSums {
		match |= subtle.ConstantTimeCompare(sum[:], want[:])
	}
	return match == 1
}

func (a *App) serveBackup(w http.ResponseWriter, r *http.Request) {
	if err := a.refreshIfReplaced(); err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	tmpDir, err := os.MkdirTemp("", "ptm-backup-")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer os.RemoveAll(tmpDir)
	snap := filepath.Join(tmpDir, "ptm.db")

	a.mu.RLock()
	_, err = a.conn.ExecContext(r.Context(), `VACUUM INTO ?`, snap)
	a.mu.RUnlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("snapshot database: %v", err))
		return
	}
	f, err := os.Open(snap)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="ptm.db.gz"`)
	w.WriteHeader(http.StatusOK)
	zw := gzip.NewWriter(w)
	if _, err := io.Copy(zw, f); err != nil {
		return
	}
	_ = zw.Close()
}

func (a *App) serveRestore(w http.ResponseWriter, r *http.Request) {
	zr, err := gzip.NewReader(http.MaxBytesReader(w, r.Body, MaxUploadBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("body must be a gzip-compressed SQLite database: %v", err))
		return
	}
	defer zr.Close()

	// Write next to the live database so the final rename is atomic on the same filesystem.
	dir := filepath.Dir(a.cfg.DBPath)
	tmp, err := os.CreateTemp(dir, ".ptm-restore-*.db")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	tmpPath := tmp.Name()
	defer func() {
		for _, p := range []string{tmpPath, tmpPath + "-wal", tmpPath + "-shm", tmpPath + "-journal"} {
			_ = os.Remove(p)
		}
	}()
	n, err := io.Copy(tmp, io.LimitReader(zr, MaxRestoredDBBytes+1))
	closeErr := tmp.Close()
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("upload exceeds %d bytes", MaxUploadBytes))
			return
		}
		writeError(w, http.StatusBadRequest, fmt.Sprintf("read upload: %v", err))
		return
	}
	if closeErr != nil {
		writeError(w, http.StatusInternalServerError, closeErr.Error())
		return
	}
	if n > MaxRestoredDBBytes {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("database exceeds %d bytes", MaxRestoredDBBytes))
		return
	}

	counts, err := validateUpload(r.Context(), tmpPath, a.cfg.JournalMode)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	if err := a.refreshIfReplaced(); err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	var existing int
	if err := a.conn.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM projects`).Scan(&existing); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if existing > 0 && r.URL.Query().Get("replace") != "1" {
		writeError(w, http.StatusConflict, fmt.Sprintf("the hosted database already has %d project(s); retry with ?replace=1 to overwrite it (download a backup first with GET /admin/db)", existing))
		return
	}

	_ = a.conn.Close()
	a.conn = nil
	if err := os.Rename(tmpPath, a.cfg.DBPath); err != nil {
		openErr := a.open()
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("replace database: %v (reopen: %v)", err, openErr))
		return
	}
	// Journal files belonged to the old database; a stale one must never be applied to the new file.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		_ = os.Remove(a.cfg.DBPath + suffix)
	}
	if err := a.open(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "projects": counts.projects, "tasks": counts.tasks, "replaced_projects": existing})
}

type dbCounts struct{ projects, tasks int }

// validateUpload checks that path is an intact ptm database, then opens it with the normal
// options so pending migrations run and the configured journal mode is applied before it goes live.
func validateUpload(ctx context.Context, path, journalMode string) (dbCounts, error) {
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		return dbCounts{}, fmt.Errorf("open upload: %w", err)
	}
	var integrity string
	err = raw.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity)
	if err != nil {
		_ = raw.Close()
		return dbCounts{}, fmt.Errorf("upload is not a readable SQLite database: %w", err)
	}
	if integrity != "ok" {
		_ = raw.Close()
		return dbCounts{}, fmt.Errorf("upload failed integrity_check: %s", integrity)
	}
	var tables int
	err = raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('projects', 'tasks', 'schema_migrations')`).Scan(&tables)
	_ = raw.Close()
	if err != nil {
		return dbCounts{}, err
	}
	if tables != 3 {
		return dbCounts{}, errors.New("upload is not a ptm database (missing projects, tasks or schema_migrations tables)")
	}

	conn, err := db.OpenWithOptions(path, db.Options{JournalMode: journalMode})
	if err != nil {
		return dbCounts{}, fmt.Errorf("migrate upload: %w", err)
	}
	defer conn.Close()
	var c dbCounts
	if err := conn.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM projects), (SELECT COUNT(*) FROM tasks)`).Scan(&c.projects, &c.tasks); err != nil {
		return dbCounts{}, err
	}
	return c, nil
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (a *App) logRequests(next http.Handler) http.Handler {
	if a.cfg.Logger == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		a.cfg.Logger.Printf("%s %s %d %s", r.Method, r.URL.Path, rec.status, time.Since(start).Round(time.Millisecond))
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}
