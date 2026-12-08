package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestStaleRuleCommands(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Rules", "--key", "RU")
	for _, title := range []string{"Source", "Target", "Other"} {
		env.mustJSON("-p", "RU", "add", title)
	}
	env.mustJSON("add", "Kid", "--parent", "RU-2")

	if out := env.mustRun("stale-rule", "add", "RU-2", "--when", "RU-1", "--reason", "API change"); !strings.Contains(out, "RU-2 goes stale when RU-1 is done") {
		t.Fatalf("add: %q", out)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "stale-rule", "add", "RU-2")
	env.expectError(model.ExitNotFound, model.ErrCodeNotFound, "--json", "stale-rule", "rm", "RU-2", "--when", "RU-3")
	if out := env.mustRun("-p", "RU", "stale-rule", "list"); !strings.Contains(out, "RU-1 done -> RU-2 needs_update — API change") {
		t.Fatalf("list: %q", out)
	}
	if out := env.mustRun("show", "RU-2"); !strings.Contains(out, "goes stale when RU-1 is done") {
		t.Fatalf("show: %q", out)
	}
	if out := env.mustRun("context", "RU-1"); !strings.Contains(out, "makes RU-2 stale when done") {
		t.Fatalf("context: %q", out)
	}
	if out := env.mustRun("done", "RU-1", "--resolution", "ok"); !strings.Contains(out, "Flagged needs_update by completion rules: RU-2, RU-4") {
		t.Fatalf("done: %q", out)
	}
	if q := strings.TrimSpace(env.mustRun("--quiet", "stale-rule", "rm", "RU-2", "--when", "RU-1")); q != "RU-2 RU-1" {
		t.Fatalf("rm: %q", q)
	}
	var rules []model.InvalidationRule
	if err := json.Unmarshal(env.mustJSON("stale-rule", "list", "RU-2").Data, &rules); err != nil || len(rules) != 0 {
		t.Fatalf("rules left: %v (err %v)", rules, err)
	}
}
