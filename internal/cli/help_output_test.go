package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

// Help output goes to the writer passed to Execute.
func TestHelpGoesToOutWriter(t *testing.T) {
	_, _, raw := runCLI(t, filepath.Join(t.TempDir(), "x.db"), "project", "list", "--help")
	if !strings.Contains(raw, "--archived") {
		t.Fatalf("help not captured: %q", raw)
	}
}
