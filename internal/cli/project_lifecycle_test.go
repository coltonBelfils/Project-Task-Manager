package cli

import (
	"bytes"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestProjectLifecycleCommands(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Staging", "--key", "TMP")
	env.mustJSON("project", "create", "Real", "--key", "REAL")
	for _, title := range []string{"One", "Two", "Three"} {
		env.mustJSON("-p", "TMP", "add", title)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "move", "TMP-1")
	if out := env.mustRun("move", "TMP-1", "--to-project", "REAL"); !strings.Contains(out, "TMP-1 -> REAL-1") {
		t.Fatalf("move: %q", out)
	}
	if out := env.mustRun("project", "rename", "TMP", "STG", "--renumber"); !strings.Contains(out, "Renamed project to STG (2 tasks)") {
		t.Fatalf("rename: %q", out)
	}
	if out := env.mustRun("project", "merge", "STG", "REAL"); !strings.Contains(out, "Moved 2 task(s)") {
		t.Fatalf("merge: %q", out)
	}

	// Without --yes nothing is deleted.
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "project", "reset", "REAL")
	env.expectError(model.ExitValidation, "", "project", "delete", "REAL")
	if out := env.mustRun("project", "delete", "REAL", "--dry-run", "--yes"); !strings.Contains(out, "Would delete 3 tasks (3 open)") {
		t.Fatalf("dry run: %q", out)
	}
	env.mustRun("show", "REAL-1")
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailUserTask, "--json", "project", "delete", "REAL", "--yes")
	if out := env.mustRun("project", "delete", "REAL", "--dry-run"); !strings.Contains(out, "Refused now: only the user can have REAL deleted") {
		t.Fatalf("dry run of a refused delete: %q", out)
	}
	if out := env.mustRun("project", "reset", "REAL", "--yes", "--by-user"); !strings.Contains(out, "Reset project REAL") {
		t.Fatalf("reset: %q", out)
	}
	if out := env.mustRun("--quiet", "--actor", "user", "project", "delete", "REAL", "--yes"); strings.TrimSpace(out) != "REAL" {
		t.Fatalf("delete: %q", out)
	}
	env.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "project", "show", "REAL")
	if out := env.mustRun("project", "removals"); !strings.Contains(out, "delete   REAL (Real): 0 tasks (0 open), 0 notes, by user") || !strings.Contains(out, "reset    REAL (Real): 3 tasks (3 open), 0 notes, by agent (for the user)") {
		t.Fatalf("removals: %q", out)
	}
}

func TestArchiveTellsTheUserWhatIsOpen(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Old", "--key", "OLD")
	env.mustJSON("-p", "OLD", "add", "Blue?", "--for", "user")
	env.expectError(model.ExitGuardrail, model.ErrCodeGuardrailUserTask, "--json", "project", "archive", "OLD")
	if out := env.mustRun("--actor", "user", "project", "archive", "OLD"); !strings.Contains(out, "Warning: Open tasks that left your queue: OLD-1") {
		t.Fatalf("archive: %q", out)
	}
}

func TestConfirmReadsAnswer(t *testing.T) {
	for answer, want := range map[string]bool{"low\n": true, "yes\n": false, "": false} {
		a := NewApp(&bytes.Buffer{}, &bytes.Buffer{}, nil)
		a.In = strings.NewReader(answer)
		if got := a.confirm("?", "LOW"); got != want {
			t.Errorf("confirm(%q) = %v", answer, got)
		}
	}
}
