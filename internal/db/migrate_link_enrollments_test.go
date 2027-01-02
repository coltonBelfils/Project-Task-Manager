package db

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMigration053LinkEnrollments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre053.db")
	conn := openRawAt(t, path, 52)
	_ = conn.Close()

	conn2, err := Open(path)
	if err != nil {
		t.Fatalf("Open (migrate to latest): %v", err)
	}
	defer conn2.Close()

	const now = "2027-01-02T00:00:00Z"
	const exp = "2027-01-02T00:10:00Z"
	mustExec(t, conn2, `INSERT INTO link_enrollments(user_code, poll_token_hash, machine, os, arch, client_addr, created_at, expires_at)
		VALUES ('ABCD-EFGH', ?, 'mba', 'darwin', 'arm64', '100.98.197.29', ?, ?)`, strings.Repeat("a", 64), now, exp)

	var status string
	if err := conn2.QueryRow(`SELECT status FROM link_enrollments WHERE user_code = 'ABCD-EFGH'`).Scan(&status); err != nil {
		t.Fatalf("read enrollment: %v", err)
	}
	if status != "pending" {
		t.Fatalf("status = %q; want pending", status)
	}
	if _, err := conn2.Exec(`INSERT INTO link_enrollments(user_code, poll_token_hash, machine, status, created_at, expires_at)
		VALUES ('JKLM-NPQR', ?, 'bad', 'bogus', ?, ?)`, strings.Repeat("b", 64), now, exp); err == nil {
		t.Fatal("expected CHECK constraint failure for invalid status")
	}
}
