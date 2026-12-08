package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ptm/internal/model"
)

func TestActivityCommand(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Act", "--key", "ACT")
	env.mustJSON("-p", "ACT", "add", "One")
	if out := env.mustRun("-p", "ACT", "activity"); !strings.Contains(out, "ACT-1") || !strings.Contains(out, "created") {
		t.Fatalf("text: %q", out)
	}
	var events []model.ActivityEvent
	if err := json.Unmarshal(env.mustJSON("--all-projects", "activity", "--limit", "1").Data, &events); err != nil || len(events) != 1 || events[0].TaskKey != "ACT-1" {
		t.Fatalf("json: %+v %v", events, err)
	}
	if out := env.mustRun("--quiet", "-p", "ACT", "activity", "--limit", "1"); strings.TrimSpace(out) != "ACT-1" {
		t.Fatalf("quiet: %q", out)
	}
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "-p", "ACT", "activity", "--limit", "0")
}

func TestSchemaListsFlagsStatesAndErrorCodes(t *testing.T) {
	var s struct {
		Commands []struct {
			Use   string       `json:"use"`
			Flags []flagSchema `json:"flags"`
		} `json:"commands"`
		GlobalFlags []flagSchema     `json:"global_flags"`
		ErrorCodes  map[string]int   `json:"error_codes"`
		Enums       map[string][]any `json:"enums"`
	}
	if err := json.Unmarshal(newCLITestEnv(t).mustJSON("schema").Data, &s); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range s.Commands {
		if c.Use == "activity" {
			found = len(c.Flags) == 1 && c.Flags[0].Name == "limit" && c.Flags[0].Default == "50"
		}
	}
	if !found || len(s.GlobalFlags) == 0 || len(s.Enums["effective_state"]) != 8 || s.ErrorCodes[model.ErrCodeProjectArchived] != model.ExitGuardrail {
		t.Fatalf("schema: activity flags ok=%v, %+v", found, s.ErrorCodes)
	}
}

func TestPrimeSaysWhenItWasGenerated(t *testing.T) {
	out := formatPrimeReport(model.NextReport{ProjectKey: "X"}, 5, time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC))
	if !strings.Contains(out, "Snapshot from 2026-01-02 03:04 UTC") || !strings.Contains(out, "ptm_next") {
		t.Fatalf("prime: %q", out)
	}
}
