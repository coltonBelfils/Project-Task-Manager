package cli

import (
	"strings"
	"testing"

	"ptm/internal/model"
)

func TestReleaseCommand(t *testing.T) {
	env := newCLITestEnv(t)
	env.mustJSON("project", "create", "Rel", "--key", "REL")
	env.mustJSON("-p", "REL", "add", "One")
	env.expectError(model.ExitValidation, model.ErrCodeValidation, "--json", "-p", "REL", "release", "REL-1")
	env.mustJSON("-p", "REL", "start", "REL-1")
	if out := env.mustRun("-p", "REL", "release", "REL-1", "--reason", "too big"); !strings.Contains(out, "Released REL-1") {
		t.Fatalf("text: %q", out)
	}
	env.mustJSON("-p", "REL", "start", "REL-1")
	if q := strings.TrimSpace(env.mustRun("--quiet", "-p", "REL", "release", "REL-1")); q != "REL-1" {
		t.Fatalf("quiet: %q", q)
	}
}
