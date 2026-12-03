package cli

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// ptm mcp over stdio stores ptm_feedback in a separate database beside the main one, and
// never creates that file unless feedback is sent.
func TestMCPStdioFeedbackUsesSeparateDatabase(t *testing.T) {
	t.Setenv("PTM_FEEDBACK_DB", "")
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Lowlight", "--key", "LOW")
	fbPath := filepath.Join(filepath.Dir(env.dbPath), strings.TrimSuffix(filepath.Base(env.dbPath), filepath.Ext(env.dbPath))+"-feedback.db")

	runMCP := func(lines ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		app := NewApp(&out, &errOut, nil)
		defer app.Close()
		app.In = strings.NewReader(strings.Join(lines, "\n") + "\n")
		root := app.NewRootCmd()
		root.SetArgs([]string{"--db", env.dbPath, "-p", "LOW", "mcp"})
		root.SilenceErrors, root.SilenceUsage = true, true
		if err := root.Execute(); err != nil {
			t.Fatalf("mcp: %v (%s)", err, errOut.String())
		}
		return out.String()
	}

	runMCP(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_next","arguments":{}}}`)
	if _, err := os.Stat(fbPath); !os.IsNotExist(err) {
		t.Fatalf("feedback db created without feedback (stat err %v)", err)
	}

	out := runMCP(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ptm_feedback","arguments":{"category":"docs","summary":"guide lacks an example","tool":"ptm_guide"}}}`)
	if !strings.Contains(out, `feedback_id`) || strings.Contains(out, `"isError":true`) {
		t.Fatalf("feedback call failed: %s", out)
	}

	fb, err := sql.Open("sqlite", fbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	var summary, project string
	if err := fb.QueryRow(`SELECT summary, project_key FROM feedback`).Scan(&summary, &project); err != nil {
		t.Fatalf("read feedback db: %v", err)
	}
	if summary != "guide lacks an example" || project != "LOW" {
		t.Fatalf("got %q %q", summary, project)
	}
	main, err := sql.Open("sqlite", env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	var n int
	if err := main.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'feedback'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("main db must not hold feedback (n=%d, err=%v)", n, err)
	}
}
