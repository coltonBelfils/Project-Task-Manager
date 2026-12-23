package cli

import (
	"encoding/json"
	"io"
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
	// PTM-78: as an agent, refused (exit 4, CONFLICT naming DL-2) without --force.
	code, env, raw := runCLI(t, dbPath, "--json", "-p", "DL", "delete", "DL-1")
	if code != model.ExitConflict || env.Error == nil || env.Error.Code != model.ErrCodeConflict || !strings.Contains(env.Error.Message, "DL-2") {
		t.Fatalf("agent delete without --force: want exit 4 CONFLICT naming DL-2, got code=%d %s", code, raw)
	}
	code, env, raw = runCLI(t, dbPath, "--json", "-p", "DL", "delete", "DL-1", "--force")
	if code != model.ExitOK || len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "DL-2") {
		t.Fatalf("want warning naming DL-2, got code=%d %s", code, raw)
	}
	// A user needs no --force and still gets the warning.
	runCLI(t, dbPath, "-p", "DL", "add", "Pre2")
	runCLI(t, dbPath, "-p", "DL", "add", "Post2", "--depends-on", "DL-3")
	code, env, raw = runCLI(t, dbPath, "--json", "--actor", "user", "-p", "DL", "delete", "DL-3")
	if code != model.ExitOK || len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "DL-4") {
		t.Fatalf("user delete: want warning naming DL-4, got code=%d %s", code, raw)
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

// PTM-153: CLI writes to an archived project exit 5 with PROJECT_ARCHIVED; --unarchive restores them.
func TestArchivedProjectRefusesWritesCLI(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cli.db")
	if code, _, raw := runCLI(t, dbPath, "project", "create", "A", "--key", "AR"); code != model.ExitOK {
		t.Fatal(raw)
	}
	runCLI(t, dbPath, "-p", "AR", "add", "Before")
	if code, _, raw := runCLI(t, dbPath, "project", "archive", "AR"); code != model.ExitOK {
		t.Fatal(raw)
	}
	for _, args := range [][]string{
		{"-p", "AR", "add", "After"},
		{"-p", "AR", "done", "AR-1", "--resolution", "x"},
		{"-p", "AR", "comment", "AR-1", "hello"},
		{"-p", "AR", "note", "add", "A note"},
	} {
		code, env, raw := runCLI(t, dbPath, append([]string{"--json"}, args...)...)
		if code != model.ExitGuardrail || env.Error == nil || env.Error.Code != model.ErrCodeProjectArchived || !strings.Contains(env.Error.Hint, "archived: false") {
			t.Fatalf("%v: want exit 5 PROJECT_ARCHIVED with unarchive hint, got code=%d %s", args, code, raw)
		}
	}
	if code, _, raw := runCLI(t, dbPath, "project", "archive", "AR", "--unarchive"); code != model.ExitOK {
		t.Fatal(raw)
	}
	if code, _, raw := runCLI(t, dbPath, "-p", "AR", "add", "After unarchive"); code != model.ExitOK {
		t.Fatalf("add after unarchive: %s", raw)
	}
}

// PTM-81: list/update --priority have no real default, so help must not claim "(default 2)".
func TestPriorityFilterHelpHasNoDefault(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cli.db")
	root := NewApp(io.Discard, io.Discard, nil).NewRootCmd()
	for _, name := range []string{"list", "update"} {
		cmd, _, err := root.Find([]string{name})
		if err != nil {
			t.Fatal(err)
		}
		usage := cmd.Flags().FlagUsages()
		if !strings.Contains(usage, "--priority") {
			t.Fatalf("%s: no --priority flag in %q", name, usage)
		}
		for _, line := range strings.Split(usage, "\n") {
			if strings.Contains(line, "--priority") && strings.Contains(line, "(default") {
				t.Fatalf("%s --help: %q", name, line)
			}
		}
	}
	runCLI(t, dbPath, "project", "create", "P", "--key", "PR")
	runCLI(t, dbPath, "-p", "PR", "add", "Low", "--priority", "3")
	runCLI(t, dbPath, "-p", "PR", "add", "High", "--priority", "0")
	code, env, raw := runCLI(t, dbPath, "--json", "-p", "PR", "list")
	var tasks []model.Task
	if code != model.ExitOK || json.Unmarshal(env.Data, &tasks) != nil || len(tasks) != 2 {
		t.Fatalf("list without --priority should show all priorities: code=%d %s", code, raw)
	}
}

// PTM-64: an invalid --actor or $PTM_ACTOR fails every command (exit 2), reads included.
func TestInvalidActorRejectedOnReadsAndWrites(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cli.db")
	if code, _, raw := runCLI(t, dbPath, "project", "create", "A", "--key", "AC"); code != model.ExitOK {
		t.Fatal(raw)
	}
	for _, args := range [][]string{
		{"--json", "--actor", "bogus", "-p", "AC", "list"},
		{"--json", "--actor", "bogus", "-p", "AC", "add", "x"},
	} {
		code, env, raw := runCLI(t, dbPath, args...)
		if code != model.ExitValidation || env.Error == nil || env.Error.Code != model.ErrCodeValidation {
			t.Fatalf("%v: want exit 2 VALIDATION_ERROR, got code=%d %s", args, code, raw)
		}
	}
	t.Setenv("PTM_ACTOR", "bogus")
	if code, _, raw := runCLI(t, dbPath, "--json", "-p", "AC", "list"); code != model.ExitValidation {
		t.Fatalf("PTM_ACTOR=bogus list: want exit 2, got %d %s", code, raw)
	}
	t.Setenv("PTM_ACTOR", "user")
	if code, _, raw := runCLI(t, dbPath, "--json", "-p", "AC", "list"); code != model.ExitOK {
		t.Fatalf("PTM_ACTOR=user list: %d %s", code, raw)
	}
	t.Setenv("PTM_ACTOR", "")
	if code, _, raw := runCLI(t, dbPath, "--json", "--actor", "agent", "-p", "AC", "list"); code != model.ExitOK {
		t.Fatalf("--actor agent list: %d %s", code, raw)
	}
}

// PTM-95 and PTM-79: JSON shapes and labels.
func TestCLIContractMismatches(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cli.db")
	must := func(args ...string) string {
		t.Helper()
		code, _, raw := runCLI(t, dbPath, append([]string{"-p", "CM"}, args...)...)
		if code != model.ExitOK {
			t.Fatalf("%v: exit %d: %s", args, code, raw)
		}
		return raw
	}
	runCLI(t, dbPath, "project", "create", "C", "--key", "CM")
	for _, title := range []string{"One", "Two", "Three"} {
		must("add", title)
	}
	compact := func(s string) string { return strings.Join(strings.Fields(s), "") }

	if out := must("--json", "ref", "add", "CM-1", "CM-2", "--type", "see_also", "--note", "  why  "); !strings.Contains(out, `"relation_type": "see_also"`) || !strings.Contains(out, `"note": "why"`) {
		t.Errorf("ref add JSON: %s", out)
	}
	if out := must("dep", "tree", "CM-1", "--direction", "DOWN"); !strings.Contains(out, "Dependents of CM-1") {
		t.Errorf("dep tree label: %s", out)
	}
	if out := compact(must("--json", "cancel", "CM-2")); !strings.Contains(out, `"impacted_dependents":[]`) {
		t.Errorf("cancel JSON: %s", out)
	}
	if out := compact(must("--json", "delete", "CM-2")); !strings.Contains(out, `"impacted_dependents":[]`) || !strings.Contains(out, `"removed_subtasks":[]`) {
		t.Errorf("delete JSON: %s", out)
	}
	must("add", "Kid", "--parent", "CM-3")
	must("cancel", "CM-4")
	if out := must("delete", "CM-3"); !strings.Contains(out, "CM-4") {
		t.Errorf("delete should name the removed subtask: %s", out)
	}
}
