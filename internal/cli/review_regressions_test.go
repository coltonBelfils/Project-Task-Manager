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

func TestErgonomicsCLICommands(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cli.db")
	must := func(args ...string) string {
		t.Helper()
		code, _, raw := runCLI(t, dbPath, args...)
		if code != model.ExitOK {
			t.Fatalf("%v: exit %d: %s", args, code, raw)
		}
		return raw
	}
	must("project", "create", "E", "--key", "EG")
	must("-p", "EG", "add", "Worker package")                             // EG-1
	must("-p", "EG", "add", "Domain", "--depends-on", "EG-1")             // EG-2
	must("-p", "EG", "add", "Domain model", "--parent", "EG-2")           // EG-3
	must("-p", "EG", "add", "Port the service to Go", "--files", "a.go")  // EG-4
	must("-p", "EG", "add", "Good algorithm", "--files", "internal/x.go") // EG-5

	out := must("-p", "EG", "why-blocked", "EG-3")
	if !strings.Contains(out, "inherited_dependency") || !strings.Contains(out, "via EG-2") || !strings.Contains(out, "EG-1") {
		t.Fatalf("why-blocked output missing the inherited chain:\n%s", out)
	}

	out = must("-p", "EG", "search", "go")
	if !strings.Contains(out, "EG-4") || strings.Contains(out, "EG-5") {
		t.Fatalf("word search should match EG-4 only:\n%s", out)
	}
	out = must("-p", "EG", "search", "go", "--match", "substring")
	if !strings.Contains(out, "EG-5") {
		t.Fatalf("substring search should match EG-5:\n%s", out)
	}

	out = must("-p", "EG", "block", "EG-4", "--reason", "after v2", "--review-after", "2000-01-01")
	if !strings.Contains(out, "Review after: 2000-01-01") {
		t.Fatalf("block should echo the review date:\n%s", out)
	}
	out = must("-p", "EG", "next")
	if !strings.Contains(out, "DUE FOR REVIEW") || !strings.Contains(out, "EG-4") {
		t.Fatalf("next should list EG-4 as due for review:\n%s", out)
	}
	if code, _, raw := runCLI(t, dbPath, "-p", "EG", "update", "EG-5", "--review-after", "2030-01-01"); code != model.ExitValidation {
		t.Fatalf("review date on an unblocked task should be rejected, got %d: %s", code, raw)
	}

	// Several ids complete in one transaction, in order.
	out = must("-p", "EG", "done", "EG-1", "EG-3", "--resolution", "batch")
	if !strings.Contains(out, "Completed EG-1") || !strings.Contains(out, "Completed EG-3") {
		t.Fatalf("multi-id done output:\n%s", out)
	}
	// A failing id rolls the whole call back.
	if code, _, raw := runCLI(t, dbPath, "-p", "EG", "done", "EG-5", "EG-99"); code == model.ExitOK {
		t.Fatalf("expected failure for unknown id, got ok: %s", raw)
	}
	out = must("-p", "EG", "show", "EG-5")
	if strings.Contains(out, "done") && !strings.Contains(out, "todo") {
		t.Fatalf("EG-5 should have been rolled back:\n%s", out)
	}
}

// PTM-67: a file ref containing a comma (e.g. a symbol list) must survive add and update intact.
func TestFileRefsKeepCommas(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cli.db")
	if code, _, raw := runCLI(t, dbPath, "project", "create", "F", "--key", "FR"); code != model.ExitOK {
		t.Fatal(raw)
	}
	code, env, raw := runCLI(t, dbPath, "--json", "-p", "FR", "add", "Comma refs", "--files", "a.go:X,Y", "--files", "b.go")
	if code != model.ExitOK {
		t.Fatal(raw)
	}
	if got := decodeTask(t, env.Data).FileRefs; strings.Join(got, "|") != "a.go:X,Y|b.go" {
		t.Fatalf("add: file refs = %q", got)
	}
	code, env, raw = runCLI(t, dbPath, "--json", "-p", "FR", "update", "FR-1", "--files", "c.go:A,B")
	if code != model.ExitOK {
		t.Fatal(raw)
	}
	if got := decodeTask(t, env.Data).FileRefs; len(got) != 1 || got[0] != "c.go:A,B" {
		t.Fatalf("update: file refs = %q", got)
	}
}
