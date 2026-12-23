package ghcli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fakeGH(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
}

func TestRun(t *testing.T) {
	fakeGH(t, `echo "$GH_PROMPT_DISABLED $NO_COLOR $1 $2 $(pwd)"; echo warning >&2`)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out, err := Run(t.Context(), dir, "pr", "view")
	if want := "1 1 pr view " + dir + "\n"; err != nil || string(out) != want {
		t.Fatalf("out %q, want %q (%v)", out, want, err)
	}

	fakeGH(t, `echo partial; echo "no such pull request" >&2; exit 4`)
	out, err = Run(t.Context(), "", "pr", "view", "7", "--json", "state")
	var ge *Error
	var exit *exec.ExitError
	if !errors.As(err, &ge) || !errors.As(err, &exit) || exit.ExitCode() != 4 || ge.Stderr != "no such pull request" || string(out) != "partial\n" {
		t.Fatalf("out %q, err %#v", out, err)
	}
	if got := err.Error(); !strings.HasPrefix(got, "gh pr view: ") || !strings.HasSuffix(got, ": no such pull request") {
		t.Errorf("error text %q", got)
	}

	t.Setenv("PATH", t.TempDir())
	if _, err := Run(t.Context(), "", "pr"); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("without gh: %v", err)
	}
}
