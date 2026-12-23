package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"ptm/internal/model"
)

// ptm prime is retired, but hooks that ptm setup once wrote may still call it. A hook that fails
// can block a compaction or show an error at every session start, so it succeeds and does nothing.
func TestLeftoverPrimeHooksDoNothing(t *testing.T) {
	db := filepath.Join(t.TempDir(), "ptm.db")
	t.Setenv("PTM_DB", db)
	t.Setenv("PTM_ACTOR", "nobody") // other commands refuse this
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"prime"}, ""},
		{[]string{"prime", "-p", "PTM"}, ""},
		{[]string{"-p", "PTM", "prime", "--limit", "3", "--json"}, ""},
		{[]string{"prime", "-p", "PTM", "--remote", "https://ptm.invalid", "--token-file", "/none"}, ""},
		{[]string{"prime", "--format", "antigravity", "-p", "PTM"}, "{}\n"}, // Antigravity parses it
		{[]string{"prime", "--format=antigravity"}, "{}\n"},
	} {
		var out, errOut bytes.Buffer
		if code := Execute(tc.args, &out, &errOut, nil); code != model.ExitOK || out.String() != tc.want {
			t.Errorf("%v: code %d, stdout %q, stderr %q", tc.args, code, out.String(), errOut.String())
		}
	}
	if _, err := os.Stat(db); err == nil {
		t.Error("ptm prime opened the database")
	}
}
