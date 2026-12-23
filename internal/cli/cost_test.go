package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"ptm/internal/db"
	"ptm/internal/model"
	"ptm/internal/store"
)

func TestCostCommand(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Cost", "--key", "CST")
	env.mustJSON("-p", "CST", "add", "One")
	if out := env.mustRun("-p", "CST", "cost"); !strings.Contains(out, "No task attempts") || !strings.Contains(out, "not money spent") {
		t.Fatalf("empty: %q", out)
	}

	conn, err := db.Open(env.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	out := int64(1_000_000)
	if _, err := store.NewLocal(conn).RecordTaskTelemetry(t.Context(), "CST", "CST-1", model.TelemetryInput{
		Provider: "claude", Model: "claude-sonnet-5-5", Effort: "medium", OutputTokens: &out}); err != nil {
		t.Fatal(err)
	}
	in, cached := int64(1200), int64(34)
	env.mustJSON("-p", "CST", "add", "Two")
	if _, err := store.NewLocal(conn).RecordTaskTelemetry(t.Context(), "CST", "CST-2", model.TelemetryInput{
		Provider: "agy", Model: "mystery-1", InputTokens: &in, CachedTokens: &cached}); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	if txt := env.mustRun("-p", "CST", "cost"); !strings.Contains(txt, "No price") || !strings.Contains(txt, "agy/mystery-1  1200 input, 0 output, 34 cache read, 0 cache write") {
		t.Fatalf("unpriced models: %q", txt)
	}
	if txt := env.mustRun("-p", "CST", "cost"); !strings.Contains(txt, "claude/claude-sonnet-5-5") || !strings.Contains(txt, "$10.00") {
		t.Fatalf("table: %q", txt)
	}
	var rep model.CostReport
	if err := json.Unmarshal(env.mustJSON("--all-projects", "cost").Data, &rep); err != nil || len(rep.Rows) != 2 || rep.Rows[0].Effort != "medium" {
		t.Fatalf("json: %+v %v", rep, err)
	}
}
