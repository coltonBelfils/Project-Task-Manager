package cli

import (
	"bytes"
	"encoding/json"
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

	decodeImport := func(label string, data json.RawMessage) model.ImportResult {
		t.Helper()
		var res model.ImportResult
		if err := json.Unmarshal(data, &res); err != nil {
			t.Fatalf("%s: decode: %v", label, err)
		}
		return res
	}

	// --dry-run without --force previews the conflict instead of failing, and writes nothing.
	code, _, raw = runCLI(t, dstDB, "--json", "-p", "EXC", "add", "Only in dst")
	if code != model.ExitOK {
		t.Fatalf("add in dst: %s", raw)
	}
	code, env, raw = runCLI(t, dstDB, "--json", "import", "--dir", expDir, "--dry-run")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("import --dry-run failed: code=%d raw=%s", code, raw)
	}
	dry := decodeImport("dry run", env.Data)
	if !dry.DryRun || !dry.RequiresForce || len(dry.Replaced) != 1 || dry.Replaced[0].Counts.Tasks != 2 || dry.Imported.Tasks != 1 {
		t.Fatalf("dry run result: %s", raw)
	}
	code, _, raw = runCLI(t, dstDB, "--json", "-p", "EXC", "show", "EXC-2")
	if code != model.ExitOK {
		t.Fatalf("dry run deleted EXC-2: %s", raw)
	}
	code, _, out := runCLI(t, dstDB, "import", "--dir", expDir, "--force", "--dry-run")
	if code != model.ExitOK || !bytes.Contains([]byte(out), []byte("Would delete existing project EXC")) || !bytes.Contains([]byte(out), []byte("Nothing was written.")) {
		t.Fatalf("human dry run output: %s", out)
	}

	// Re-import with --force succeeds and reports what it removed.
	code, env, raw = runCLI(t, dstDB, "--json", "import", "--dir", expDir, "--force", "--path", "")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("import --force failed: code=%d raw=%s", code, raw)
	}
	forced := decodeImport("force", env.Data)
	if forced.DryRun || forced.Key != "EXC" || len(forced.Replaced) != 1 || forced.Replaced[0].Counts.Tasks != 2 {
		t.Fatalf("force result: %s", raw)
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

	// Remote dry run into an empty server reports the import and creates nothing.
	code, env, raw = runCLI(t, filepath.Join(t.TempDir(), "unused.db"), "--json", "import", "--dir", expDir, "--remote", ts.URL, "--dry-run")
	if code != model.ExitOK || !env.OK {
		t.Fatalf("remote dry run failed: code=%d raw=%s", code, raw)
	}
	if res := decodeImport("remote dry run", env.Data); !res.DryRun || res.Imported.Tasks != 1 || len(res.Replaced) != 0 {
		t.Fatalf("remote dry run result: %s", raw)
	}
	code, _, raw = runCLI(t, filepath.Join(t.TempDir(), "unused.db"), "--json", "-p", "EXC", "export", "--dir", filepath.Join(t.TempDir(), "x"), "--remote", ts.URL)
	if code == model.ExitOK {
		t.Fatalf("remote dry run created the project: %s", raw)
	}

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
