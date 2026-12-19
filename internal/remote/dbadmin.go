package remote

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"ptm/internal/model"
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

func validation(format string, args ...any) error {
	return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf(format, args...), "")
}
