package cli

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"ptm/internal/model"
	"ptm/internal/remote"
	"ptm/internal/store"
)

func TestCLIExportImportLocalAndRemote(t *testing.T) {
	srcDB := filepath.Join(t.TempDir(), "src.db")
	dstDB := filepath.Join(t.TempDir(), "dst.db")
	expDir := filepath.Join(t.TempDir(), ".ptm")

	code, _, raw := runCLI(t, srcDB, "--json", "project", "create", "Export CLI", "--key", "EXC")
	if code != model.ExitOK {
		t.Fatalf("project create: %s", raw)
	}
	code, _, raw = runCLI(t, srcDB, "--json", "-p", "EXC", "add", "Task A")
	if code != model.ExitOK {
		t.Fatalf("add: %s", raw)
	}
	code, _, raw = runCLI(t, srcDB, "--json", "-p", "EXC", "note", "add", "Pinned note", "--pin")
	if code != model.ExitOK {
		t.Fatalf("note add: %s", raw)
	}

	code, env, raw := runCLI(t, srcDB, "--json", "-p", "EXC", "export", "--dir", expDir)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("export failed: code=%d raw=%s", code, raw)
	}

	// Import into dstDB.
	code, env, raw = runCLI(t, dstDB, "--json", "import", "--dir", expDir)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("import failed: code=%d raw=%s", code, raw)
	}

	// Re-import without --force fails with conflict.
	code, _, raw = runCLI(t, dstDB, "--json", "import", "--dir", expDir)
	if code != model.ExitConflict {
		t.Fatalf("expected ExitConflict without --force, got %d (%s)", code, raw)
	}

	// Re-import with --force succeeds.
	code, env, raw = runCLI(t, dstDB, "--json", "import", "--dir", expDir, "--force", "--path", "")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("import --force failed: code=%d raw=%s", code, raw)
	}

	// Re-export from dstDB and verify identical bytes.
	expDir2 := filepath.Join(t.TempDir(), ".ptm2")
	code, env, raw = runCLI(t, dstDB, "--json", "-p", "EXC", "export", "--dir", expDir2)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("re-export failed: code=%d raw=%s", code, raw)
	}
	for _, f := range []string{"project.json", "tasks.jsonl", "notes.jsonl"} {
		b1, _ := os.ReadFile(filepath.Join(expDir, f))
		b2, _ := os.ReadFile(filepath.Join(expDir2, f))
		if !bytes.Equal(b1, b2) {
			t.Fatalf("%s differs after CLI round-trip:\n%s\n---\n%s", f, b1, b2)
		}
	}

	// Remote import and export against remote.App.
	remDB := filepath.Join(t.TempDir(), "remote.db")
	adminTok, err := store.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	remApp, err := remote.New(remote.Config{
		DBPath: remDB,
		Bootstrap: &remote.Bootstrap{
			Handle:      "admin",
			TokenSHA256: store.HashToken(adminTok),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer remApp.Close()

	ts := httptest.NewServer(remApp.Handler())
	defer ts.Close()
	t.Setenv("PTM_REMOTE_TOKEN", adminTok)

	code, env, raw = runCLI(t, filepath.Join(t.TempDir(), "unused.db"), "--json", "import", "--dir", expDir, "--remote", ts.URL)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("remote import failed: code=%d raw=%s", code, raw)
	}

	expDirRem := filepath.Join(t.TempDir(), ".ptm-rem")
	code, env, raw = runCLI(t, filepath.Join(t.TempDir(), "unused.db"), "--json", "-p", "EXC", "export", "--dir", expDirRem, "--remote", ts.URL)
	if code != model.ExitOK || !env.OK {
		t.Fatalf("remote export failed: code=%d raw=%s", code, raw)
	}
	b1, _ := os.ReadFile(filepath.Join(expDir, "tasks.jsonl"))
	bRem, _ := os.ReadFile(filepath.Join(expDirRem, "tasks.jsonl"))
	if !bytes.Equal(b1, bRem) {
		t.Fatalf("remote tasks.jsonl differs:\n%s\n---\n%s", b1, bRem)
	}
}
