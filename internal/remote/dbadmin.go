package remote

import (
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"ptm/internal/accounts"
	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

const (
	// MaxUploadBytes caps a compressed PUT /v1/admin/db body. AWS Lambda Function URLs reject
	// payloads above 6 MB anyway; SQLite files compress well, so this covers large databases.
	MaxUploadBytes = 64 << 20
	// MaxRestoredDBBytes caps the decompressed size of an uploaded database.
	MaxRestoredDBBytes = 512 << 20
)

func requireAdmin(u model.User) error {
	if !u.IsAdmin {
		return model.NewAppError(model.ErrCodeAccessDenied, "this action requires an admin", "")
	}
	return nil
}

// serveBackup streams a consistent gzip-compressed snapshot of the whole database, every
// user's data included. Admin only.
func (a *App) serveBackup(w http.ResponseWriter, r *http.Request) {
	if err := requireAdmin(principal(r.Context())); err != nil {
		a.writeErr(w, err)
		return
	}
	tmpDir, err := os.MkdirTemp("", "ptm-backup-")
	if err != nil {
		a.writeErr(w, err)
		return
	}
	defer os.RemoveAll(tmpDir)
	snap := filepath.Join(tmpDir, "ptm.db")
	if _, err := a.conn.ExecContext(r.Context(), `VACUUM INTO ?`, snap); err != nil {
		a.writeErr(w, fmt.Errorf("snapshot database: %w", err))
		return
	}
	f, err := os.Open(snap)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="ptm.db.gz"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	zw := gzip.NewWriter(w)
	if _, err := io.Copy(zw, f); err != nil {
		a.logf("backup: stream: %v", err)
		return
	}
	_ = zw.Close()
}

// RestoreResult is the data of a successful PUT /v1/admin/db.
type RestoreResult struct {
	Projects         int  `json:"projects"`
	Tasks            int  `json:"tasks"`
	Users            int  `json:"users"`
	ReplacedProjects int  `json:"replaced_projects"`
	ReplacedUsers    int  `json:"replaced_users"`
	CallerTokenValid bool `json:"caller_token_valid"`
}

func validation(format string, args ...any) error {
	return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf(format, args...), "")
}

// serveRestore replaces the whole database (all users, tokens and projects) with an uploaded
// gzip-compressed SQLite file. Admin only. It runs after guard released its read lock.
func (a *App) serveRestore(w http.ResponseWriter, r *http.Request) {
	caller := principal(r.Context())
	if err := requireAdmin(caller); err != nil {
		a.writeErr(w, err)
		return
	}
	zr, err := gzip.NewReader(http.MaxBytesReader(w, r.Body, MaxUploadBytes))
	if err != nil {
		a.writeErr(w, validation("body must be a gzip-compressed SQLite database: %v", err))
		return
	}
	defer zr.Close()

	// Write next to the live database so the final rename is atomic on the same filesystem.
	tmp, err := os.CreateTemp(filepath.Dir(a.cfg.DBPath), ".ptm-restore-*.db")
	if err != nil {
		a.writeErr(w, err)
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
			writeJSON(w, http.StatusRequestEntityTooLarge, errorBody(model.NewAppError(model.ErrCodeValidation,
				fmt.Sprintf("upload exceeds %d bytes", MaxUploadBytes), "")))
			return
		}
		a.writeErr(w, validation("read upload: %v", err))
		return
	}
	if closeErr != nil {
		a.writeErr(w, closeErr)
		return
	}
	if n > MaxRestoredDBBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, errorBody(model.NewAppError(model.ErrCodeValidation,
			fmt.Sprintf("database exceeds %d bytes", MaxRestoredDBBytes), "")))
		return
	}

	res, err := a.prepareUpload(r.Context(), tmpPath)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, errorBody(model.NewAppError(model.ErrCodeValidation, err.Error(), "")))
		return
	}

	if err := a.refreshIfReplaced(); err != nil {
		a.writeErr(w, err)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	// Refuse to silently discard data: anything beyond the built-in local user and the
	// caller's own account counts.
	if err := a.conn.QueryRowContext(r.Context(), `
		SELECT (SELECT COUNT(*) FROM projects),
		       (SELECT COUNT(*) FROM users WHERE id NOT IN (?, ?))`, store.LocalUserID, caller.ID).
		Scan(&res.ReplacedProjects, &res.ReplacedUsers); err != nil {
		a.writeErr(w, err)
		return
	}
	if (res.ReplacedProjects > 0 || res.ReplacedUsers > 0) && r.URL.Query().Get("replace") != "1" {
		a.writeErr(w, model.NewAppError(model.ErrCodeConflict,
			fmt.Sprintf("the hosted database already has %d project(s) and %d other user(s)", res.ReplacedProjects, res.ReplacedUsers),
			"retry with ?replace=1 to overwrite it, after downloading a backup with GET /v1/admin/db"))
		return
	}

	_ = a.conn.Close()
	a.conn = nil
	if err := os.Rename(tmpPath, a.cfg.DBPath); err != nil {
		openErr := a.open()
		a.writeErr(w, fmt.Errorf("replace database: %v (reopen: %v)", err, openErr))
		return
	}
	// Journal files belonged to the old database; a stale one must never be applied to the new file.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		_ = os.Remove(a.cfg.DBPath + suffix)
	}
	if err := a.open(); err != nil {
		a.writeErr(w, err)
		return
	}
	if a.cfg.AllowNoAuth {
		res.CallerTokenValid = true
	} else if _, err := a.accounts.Authenticate(r.Context(), accounts.BearerToken(r)); err == nil {
		res.CallerTokenValid = true
	}
	writeData(w, http.StatusOK, res)
}

// prepareUpload checks that path is an intact ptm database, then opens it with the normal
// options so pending migrations run, the configured journal mode is applied and the
// bootstrap admin exists before it goes live. Any failure leaves the live database untouched.
func (a *App) prepareUpload(ctx context.Context, path string) (RestoreResult, error) {
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("open upload: %w", err)
	}
	var integrity string
	err = raw.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity)
	if err != nil {
		_ = raw.Close()
		return RestoreResult{}, fmt.Errorf("upload is not a readable SQLite database: %w", err)
	}
	if integrity != "ok" {
		_ = raw.Close()
		return RestoreResult{}, fmt.Errorf("upload failed integrity_check: %s", integrity)
	}
	var tables int
	err = raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('projects', 'tasks', 'schema_migrations')`).Scan(&tables)
	_ = raw.Close()
	if err != nil {
		return RestoreResult{}, err
	}
	if tables != 3 {
		return RestoreResult{}, errors.New("upload is not a ptm database (missing projects, tasks or schema_migrations tables)")
	}

	conn, err := db.OpenWithOptions(path, db.Options{JournalMode: a.cfg.JournalMode})
	if err != nil {
		return RestoreResult{}, fmt.Errorf("migrate upload: %w", err)
	}
	defer conn.Close()
	if err := applyBootstrap(ctx, store.NewAccounts(conn), a.cfg.Bootstrap); err != nil {
		return RestoreResult{}, fmt.Errorf("upload is incompatible with this deployment: %w", err)
	}
	var res RestoreResult
	if err := conn.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM projects), (SELECT COUNT(*) FROM tasks), (SELECT COUNT(*) FROM users)`).
		Scan(&res.Projects, &res.Tasks, &res.Users); err != nil {
		return RestoreResult{}, err
	}
	return res, nil
}
