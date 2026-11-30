package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestResolveRequiresExplicitByUser(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cli.db")
	if code, _, raw := runCLI(t, dbPath, "project", "create", "R", "--key", "RS"); code != model.ExitOK {
		t.Fatal(raw)
	}
	if code, _, raw := runCLI(t, dbPath, "-p", "RS", "add", "Decide", "--for", "user", "--kind", "decision"); code != model.ExitOK {
		t.Fatal(raw)
	}
	if code, _, raw := runCLI(t, dbPath, "-p", "RS", "resolve", "RS-1", "--resolution", "agent guess"); code != model.ExitGuardrail {
		t.Fatalf("resolve without --by-user as agent: want exit 5, got %d (%s)", code, raw)
	}
	if code, _, raw := runCLI(t, dbPath, "-p", "RS", "resolve", "RS-1", "--by-user", "--resolution", "user said A"); code != model.ExitOK {
		t.Fatalf("resolve --by-user: %d %s", code, raw)
	}
}

func TestDeleteWarnsAboutDependents(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cli.db")
	runCLI(t, dbPath, "project", "create", "D", "--key", "DL")
	runCLI(t, dbPath, "-p", "DL", "add", "Pre")
	runCLI(t, dbPath, "-p", "DL", "add", "Post", "--depends-on", "DL-1")
	code, env, raw := runCLI(t, dbPath, "--json", "-p", "DL", "delete", "DL-1")
	if code != model.ExitOK || len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "DL-2") {
		t.Fatalf("want warning naming DL-2, got code=%d %s", code, raw)
	}
}
