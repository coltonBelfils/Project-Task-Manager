package cli

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// Over stdio, ptm_feedback becomes a task to review in $PTM_FEEDBACK_PROJECT and creates no
// second database.
func TestMCPStdioFeedbackBecomesATask(t *testing.T) {
	t.Setenv("PTM_FEEDBACK_DB", "")
	t.Setenv("PTM_FEEDBACK_PROJECT", "TOOL")
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Lowlight", "--key", "LOW")
	env.mustJSON("project", "create", "Tooling", "--key", "TOOL")

	var out, errOut bytes.Buffer
	app := NewApp(&out, &errOut, nil)
	defer app.Close()
	app.In = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_feedback","arguments":{"category":"docs","summary":"guide lacks an example","tool":"ptm_guide"}}}` + "\n")
	root := app.NewRootCmd()
	root.SetArgs([]string{"--db", env.dbPath, "-p", "LOW", "mcp"})
	root.SilenceErrors, root.SilenceUsage = true, true
	if err := root.Execute(); err != nil {
		t.Fatalf("mcp: %v (%s)", err, errOut.String())
	}
	if !strings.Contains(out.String(), "TOOL-1") || strings.Contains(out.String(), `"isError":true`) {
		t.Fatalf("feedback call failed: %s", out.String())
	}
	if files, _ := filepath.Glob(filepath.Join(filepath.Dir(env.dbPath), "*feedback*")); len(files) != 0 {
		t.Fatalf("a second database was created: %v", files)
	}
	db, err := sql.Open("sqlite", env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var project, review string
	if err := db.QueryRow(`SELECT f.project_key, t.review FROM feedback f JOIN tasks t ON t.id = f.task_id`).Scan(&project, &review); err != nil || project != "LOW" || review != "pending" {
		t.Fatalf("stored project %q, review %q, err %v", project, review, err)
	}
}
