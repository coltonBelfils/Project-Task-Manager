// Package pi_test checks the files that install ptm's services on the machine that hosts it.
package pi_test

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func python(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	return p
}

// backup runs ptm-backup.py on dir and returns its output and exit code.
func backup(t *testing.T, dir string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(python(t), append([]string{"ptm-backup.py", "--data-dir", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if _, ok := err.(*exec.ExitError); err != nil && !ok {
		t.Fatal(err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

func makeDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		"PRAGMA journal_mode=WAL",
		"CREATE TABLE t(id INTEGER PRIMARY KEY, body TEXT)",
		"CREATE INDEX t_body ON t(body)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<2000) INSERT INTO t(body) SELECT printf('row %d of the test database', i) FROM n",
		"PRAGMA wal_checkpoint(TRUNCATE)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
}

// damage overwrites pages in the middle of a database, leaving its header readable.
func damage(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xA5}, 3*4096), 5*4096); err != nil {
		t.Fatal(err)
	}
}

func backups(t *testing.T, dir, name string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "backups", name+"-[0-9]*.db.gz"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestBackupCanBeRestored(t *testing.T) {
	dir := t.TempDir()
	makeDB(t, filepath.Join(dir, "ptm.db"))
	if out, code := backup(t, dir); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	files := backups(t, dir, "ptm")
	if len(files) != 1 {
		t.Fatalf("backups = %v", files)
	}
	f, err := os.Open(files[0])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "restored.db")
	out, err := os.Create(restored)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, zr); err != nil {
		t.Fatal(err)
	}
	out.Close()
	db, err := sql.Open("sqlite", restored)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil || n != 2000 {
		t.Fatalf("rows = %d, %v", n, err)
	}
	if fi, _ := os.Stat(files[0]); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600: a backup holds every project's tasks", fi.Mode().Perm())
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "backups")); len(left) != 1 {
		t.Errorf("temporary files were left behind: %v", left)
	}
}

func TestCorruptBackupIsReportedAndKeepsTheLastGoodOne(t *testing.T) {
	dir := t.TempDir()
	makeDB(t, filepath.Join(dir, "ptm.db"))
	makeDB(t, filepath.Join(dir, "ptm-feedback.db"))
	if out, code := backup(t, dir); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	good := backups(t, dir, "ptm")
	// The last good backup is older than the 14 days backups are kept.
	old := time.Now().Add(-20 * 24 * time.Hour)
	aged := filepath.Join(dir, "backups", "ptm-"+old.Format("20060102-150405")+".db.gz")
	if err := os.Rename(good[0], aged); err != nil {
		t.Fatal(err)
	}
	for _, f := range backups(t, dir, "ptm-feedback") {
		os.Remove(f)
	}

	damage(t, filepath.Join(dir, "ptm.db"))
	out, code := backup(t, dir)
	if code == 0 || !strings.Contains(out, "ptm.db") || !strings.Contains(out, "FAILED") {
		t.Errorf("a corrupt backup must be reported: exit %d: %s", code, out)
	}
	if got := backups(t, dir, "ptm"); len(got) != 1 || got[0] != aged {
		t.Errorf("only the last good backup should be there, got %v", got)
	}
	if got := backups(t, dir, "ptm-feedback"); len(got) != 1 {
		t.Errorf("the other database must still be backed up, got %v", got)
	}

	out, code = backup(t, dir, "--status")
	if code == 0 || !strings.Contains(out, "ptm.db: last good backup 20d") || !strings.Contains(out, "TOO OLD") {
		t.Errorf("status must say how old the last good backup is: exit %d: %s", code, out)
	}
}

func TestStatusAndPruning(t *testing.T) {
	dir := t.TempDir()
	makeDB(t, filepath.Join(dir, "ptm.db"))
	if out, code := backup(t, dir, "--status"); code == 0 || !strings.Contains(out, "no good backup") {
		t.Errorf("no backup yet: exit %d: %s", code, out)
	}
	bdir := filepath.Join(dir, "backups")
	if err := os.MkdirAll(bdir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-20 * 24 * time.Hour).Format("20060102-150405")
	for _, f := range []string{"ptm-" + old + ".db.gz", "ptm-pre-032-20260101.db", "mine-" + old + ".db.gz"} {
		if err := os.WriteFile(filepath.Join(bdir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, code := backup(t, dir); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if out, code := backup(t, dir, "--status"); code != 0 || !strings.Contains(out, "ptm.db: last good backup 0h") {
		t.Errorf("fresh backup: exit %d: %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(bdir, "ptm-"+old+".db.gz")); !os.IsNotExist(err) {
		t.Error("a backup past 14 days must go once there is a newer good one")
	}
	for _, f := range []string{"ptm-pre-032-20260101.db", "mine-" + old + ".db.gz"} {
		if _, err := os.Stat(filepath.Join(bdir, f)); err != nil {
			t.Errorf("a file the script did not make was removed: %v", err)
		}
	}
}

// install runs install.sh with a temporary home and a systemctl that only records its calls.
func install(t *testing.T, home string) (string, string, int) {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "calls")
	stub := "#!/bin/sh\necho \"$*\" >> '" + log + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "install.sh")
	cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":" + os.Getenv("PATH")}
	out, err := cmd.CombinedOutput()
	if _, ok := err.(*exec.ExitError); err != nil && !ok {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(log)
	return string(out), string(calls), cmd.ProcessState.ExitCode()
}

func TestInstall(t *testing.T) {
	home := t.TempDir()
	conf := filepath.Join(home, ".config/ptm/server.env")

	out, calls, code := install(t, home)
	if code == 0 || !strings.Contains(out, conf) || calls != "" {
		t.Fatalf("without settings it must write a template and change no service: exit %d, calls %q: %s", code, calls, out)
	}
	if fi, err := os.Stat(conf); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("template: %v %v", fi, err)
	}
	if _, _, code := install(t, home); code == 0 {
		t.Fatal("a template nobody filled in must still be refused")
	}

	settings := "PTM_LISTEN_HOST=100.64.0.9\nPTM_PUBLIC_URL=https://pi.example.ts.net:8443\n"
	if err := os.WriteFile(conf, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	out, calls, code = install(t, home)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, f := range []string{".local/bin/ptm-backup.py", ".config/systemd/user/ptm-mcp.service", ".config/systemd/user/ptm-web.service",
		".config/systemd/user/ptm-backup.service", ".config/systemd/user/ptm-backup.timer"} {
		if _, err := os.Stat(filepath.Join(home, f)); err != nil {
			t.Error(err)
		}
	}
	if !strings.Contains(calls, "daemon-reload") || strings.Contains(calls, "restart") {
		t.Errorf("it must reload the units and leave running services alone: %q", calls)
	}
	if got, _ := os.ReadFile(conf); string(got) != settings {
		t.Errorf("the settings were changed: %s", got)
	}
}
