package cli

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"testing"

	"ptm/internal/model"
)

func TestCLINotesAndDoneTitle(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "notes.db")
	run := func(want int, args ...string) jsonEnvelope {
		t.Helper()
		code, env, raw := runCLI(t, dbPath, append([]string{"--json", "-p", "NT"}, args...)...)
		if code != want {
			t.Fatalf("%v: exit %d, want %d: %s", args, code, want, raw)
		}
		return env
	}
	if code, _, raw := runCLI(t, dbPath, "--json", "project", "create", "Notes", "--key", "NT"); code != model.ExitOK {
		t.Fatalf("project create: %s", raw)
	}

	var n model.Note
	env := run(model.ExitOK, "note", "add", "Tests use t.TempDir()", "--body", "Never the real DB.", "--tag", "testing", "--file", "internal/", "--pin")
	_ = json.Unmarshal(env.Data, &n)
	if n.ID == 0 || !n.Pinned || n.Body != "Never the real DB." || len(n.Tags) != 1 {
		t.Fatalf("note add: %+v", n)
	}
	id := fmt.Sprint(n.ID)
	env = run(model.ExitOK, "note", "edit", id, "--body", "Updated.", "--unpin")
	n = model.Note{}
	_ = json.Unmarshal(env.Data, &n)
	if n.Body != "Updated." || n.Pinned || n.Title != "Tests use t.TempDir()" {
		t.Fatalf("note edit: %+v", n)
	}
	var list []model.Note
	env = run(model.ExitOK, "note", "list", "--query", "updated")
	_ = json.Unmarshal(env.Data, &list)
	if len(list) != 1 {
		t.Fatalf("note list: %+v", list)
	}
	run(model.ExitOK, "note", "show", id)
	run(model.ExitOK, "note", "archive", id)
	env = run(model.ExitOK, "note", "list")
	_ = json.Unmarshal(env.Data, &list)
	if len(list) != 0 {
		t.Fatalf("archived note listed: %+v", list)
	}
	run(model.ExitValidation, "note", "show", "abc")
	run(model.ExitNotFound, "note", "show", "999")

	var res model.CompleteResult
	env = run(model.ExitOK, "done", "--title", "Fix README typo", "--resolution", "Fixed install path", "--file-ref", "README.md")
	_ = json.Unmarshal(env.Data, &res)
	if res.Task.Status != model.StatusDone || res.Task.Resolution != "Fixed install path" {
		t.Fatalf("done --title: %+v", res)
	}
	run(model.ExitValidation, "done", "--title", "No resolution")
	run(model.ExitValidation, "done", "NT-1", "--title", "Both")
	run(model.ExitValidation, "done", "NT-1", "--parent", "NT-1")

	// Human-readable output names the logged task.
	_, _, raw := runCLI(t, dbPath, "-p", "NT", "done", "--title", "Bump version", "--resolution", "v1.2")
	// (NT-2 may be the review task opened for the agent's edit of the pinned note.)
	if !regexp.MustCompile(`Completed NT-\d+: Bump version`).MatchString(raw) {
		t.Fatalf("text output: %s", raw)
	}
}
