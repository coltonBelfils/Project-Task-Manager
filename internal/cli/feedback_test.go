package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ptm/internal/feedback"
	"ptm/internal/model"
	"ptm/internal/store"
)

func fbData[T any](t *testing.T, env jsonEnvelope) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(env.Data, &v); err != nil {
		t.Fatalf("decode %s: %v", env.Data, err)
	}
	return v
}

func TestFeedbackCLIAddListShowTriage(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Lowlight", "--key", "LOW")

	long := feedback.Input{Summary: "next is too long", Category: "efficiency", Tool: "ptm_next", Suggestion: "a brief mode"}
	env.addFeedback(long)
	env.addFeedback(long)
	env.addFeedback(feedback.Input{Summary: "guide lacks examples", Category: "docs", Severity: "high"})

	list := fbData[[]feedback.Entry](t, env.mustJSON("feedback", "list"))
	if len(list) != 2 || list[0].Summary != "guide lacks examples" {
		t.Fatalf("list: %+v", list)
	}
	if l := fbData[[]feedback.Entry](t, env.mustJSON("feedback", "list", "--tool", "ptm_next")); len(l) != 1 {
		t.Fatalf("tool filter: %+v", l)
	}
	if l := fbData[[]feedback.Entry](t, env.mustJSON("feedback", "list", "--since", "1d", "--category", "docs")); len(l) != 1 {
		t.Fatalf("since/category filter: %+v", l)
	}

	// Text output.
	code, _, out, _ := env.run("feedback", "list")
	if code != 0 || !strings.Contains(out, "#1 [new] efficiency ptm_next x2: next is too long") || !strings.Contains(out, "(high)") {
		t.Fatalf("text list: %d %s", code, out)
	}
	code, _, out, _ = env.run("feedback", "show", "1")
	if code != 0 || !strings.Contains(out, "Suggestion:\na brief mode") || !strings.Contains(out, "Reported: 2 times") {
		t.Fatalf("text show: %s", out)
	}

	triaged := fbData[feedback.Entry](t, env.mustJSON("feedback", "set-status", "2", "wont_fix", "--note", "by design"))
	if triaged.Status != "wont_fix" || triaged.TriageNote != "by design" {
		t.Fatalf("triage: %+v", triaged)
	}
	if l := fbData[[]feedback.Entry](t, env.mustJSON("feedback", "list")); len(l) != 1 {
		t.Fatalf("closed entry still listed as open: %+v", l)
	}
	if l := fbData[[]feedback.Entry](t, env.mustJSON("feedback", "list", "--status", "all")); len(l) != 2 {
		t.Fatalf("--status all: %+v", l)
	}
}

func TestFeedbackCLIErrors(t *testing.T) {
	env := newCLITestEnv(t)
	cases := []struct {
		args []string
		exit int
		want string
	}{
		{[]string{"feedback", "show", "abc"}, model.ExitValidation, "invalid feedback id"},
		{[]string{"feedback", "show", "42"}, model.ExitNotFound, "not found"},
		{[]string{"feedback", "set-status", "42", "done"}, model.ExitNotFound, "not found"},
		{[]string{"feedback", "list", "--status", "closed"}, model.ExitValidation, "invalid status"},
		{[]string{"feedback", "list", "--since", "yesterday"}, model.ExitValidation, "invalid --since"},
		{[]string{"feedback", "promote", "1"}, model.ExitValidation, "project"},
	}
	for _, c := range cases {
		code, env, out, _ := env.run(append([]string{"--json"}, c.args...)...)
		if code != c.exit || env.Error == nil || !strings.Contains(env.Error.Message+env.Error.Hint, c.want) {
			t.Errorf("%v: want exit %d mentioning %q, got %d %s", c.args, c.exit, c.want, code, out)
		}
	}
}

func TestFeedbackCLIPromoteAndSync(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "ptm", "--key", "PTM")
	env.addFeedback(feedback.Input{Summary: "batch errors do not name the item", Category: "error_message", Tool: "ptm_add",
		Details: "a 12-task batch failed", Suggestion: "include the tmp_id"})
	env.addFeedback(feedback.Input{Summary: "batch error unclear", Category: "error_message", Tool: "ptm_add"})
	st, ctx := env.store(), t.Context()

	res := fbData[feedback.PromoteResult](t, env.mustJSON("-p", "PTM", "feedback", "promote", "1", "2", "--title", "Name the failing item in batch errors"))
	if res.Task.Key != "PTM-1" || res.Task.Title != "Name the failing item in batch errors" || len(res.Entries) != 2 {
		t.Fatalf("promote: %+v", res)
	}
	for _, e := range res.Entries {
		if e.Status != "planned" || e.TaskRef != "PTM-1" {
			t.Fatalf("entry not linked: %+v", e)
		}
	}
	if task, err := st.GetTask(ctx, "", "PTM-1"); err != nil || !strings.Contains(task.Description, "include the tmp_id") || !slices.Contains(task.Tags, "feedback") {
		t.Fatalf("task lacks the feedback: %+v %v", task, err)
	}
	// Promoting an already linked entry is a conflict.
	code, envl, _, _ := env.run("--json", "-p", "PTM", "feedback", "promote", "1")
	if code != model.ExitConflict || !strings.Contains(envl.Error.Message, "already linked to PTM-1") {
		t.Fatalf("re-promote: %d %+v", code, envl.Error)
	}

	// Finishing the task closes the feedback; listing syncs it.
	if _, err := st.CompleteTask(ctx, "", "PTM-1", "errors now name the item", false, false, false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if l := fbData[[]feedback.Entry](t, env.mustJSON("feedback", "list")); len(l) != 0 {
		t.Fatalf("feedback still open after its task was done: %+v", l)
	}
	if e := fbData[feedback.Entry](t, env.mustJSON("feedback", "show", "1")); e.Status != "done" {
		t.Fatalf("show after done: %+v", e)
	}

	// A cancelled task returns its feedback to acknowledged.
	env.addFeedback(feedback.Input{Summary: "third", Category: "docs"})
	env.mustJSON("-p", "PTM", "feedback", "promote", "3")
	if _, _, err := st.CancelTask(ctx, "", "PTM-2", "not now", false, model.OwnerAgent, ""); err != nil {
		t.Fatal(err)
	}
	if e := fbData[feedback.Entry](t, env.mustJSON("feedback", "show", "3")); e.Status != "acknowledged" || e.TaskRef != "PTM-2" {
		t.Fatalf("after cancel: %+v", e)
	}

	// An archived project refuses the task.
	env.addFeedback(feedback.Input{Summary: "fourth", Category: "docs"})
	if _, err := st.UpdateProject(ctx, "PTM", store.UpdateProjectInput{Archived: new(true)}); err != nil {
		t.Fatal(err)
	}
	code, envl, _, _ = env.run("--json", "-p", "PTM", "feedback", "promote", "4")
	if code != model.ExitGuardrail || envl.Error.Code != model.ErrCodeProjectArchived {
		t.Fatalf("archived: %d %+v", code, envl.Error)
	}
	if e := fbData[feedback.Entry](t, env.mustJSON("feedback", "show", "4")); e.Status != "new" || e.TaskRef != "" {
		t.Fatalf("failed promotion changed the entry: %+v", e)
	}
}

// Feedback lives apart from projects: exporting a project leaves it out, and replacing the
// project with import --force leaves it in place.
func TestFeedbackUntouchedByExportImport(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Lowlight", "--key", "LOW")
	addTask(t, env.store(), store.CreateTaskInput{ProjectKey: "LOW", Title: "a task"})
	env.addFeedback(feedback.Input{Summary: "secret-feedback-marker", Category: "docs", ProjectKey: "LOW"})
	dir := t.TempDir()
	env.mustJSON("-p", "LOW", "export", "--dir", dir)
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "secret-feedback-marker") {
			t.Errorf("export file %s contains feedback", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	env.mustJSON("import", "--dir", dir, "--force")
	if l := fbData[[]feedback.Entry](t, env.mustJSON("feedback", "list")); len(l) != 1 || l[0].ProjectKey != "LOW" {
		t.Fatalf("feedback after import --force: %+v", l)
	}
}
