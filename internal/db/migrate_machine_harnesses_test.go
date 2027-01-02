package db

import (
	"path/filepath"
	"testing"
)

func TestMigration052MachineHarnesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre052.db")
	conn := openRawAt(t, path, 51)
	const now = "2026-12-31T00:00:00Z"
	mustExec(t, conn, `INSERT INTO machines(owner_id, name, os, arch, updated_at) VALUES (1, 'mac', 'darwin', 'arm64', ?)`, now)
	_ = conn.Close()

	conn2, err := Open(path)
	if err != nil {
		t.Fatalf("Open (migrate to latest): %v", err)
	}
	defer conn2.Close()

	var harnesses string
	if err := conn2.QueryRow(`SELECT harnesses_json FROM machines WHERE owner_id = 1 AND name = 'mac'`).Scan(&harnesses); err != nil {
		t.Fatalf("read harnesses_json: %v", err)
	}
	if harnesses != "[]" {
		t.Fatalf("harnesses_json = %q; want []", harnesses)
	}
}
