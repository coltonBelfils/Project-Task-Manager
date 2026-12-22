package config

import (
	"os"
	"path/filepath"
	"testing"

	"ptm/internal/model"
)

func TestDBPathResolution(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PTM_DB", "")
	def, err := DefaultDBPath()
	if err != nil {
		t.Fatal(err)
	}
	wantDef := filepath.Join(home, ".local", "share", "ptm", "ptm.db")
	if def != wantDef {
		t.Fatalf("DefaultDBPath() = %q, want %q", def, wantDef)
	}

	t.Setenv("PTM_DB", "~/custom/ptm.db")
	envPath, err := ResolveDBPath("")
	if err != nil {
		t.Fatal(err)
	}
	if envPath != filepath.Join(home, "custom", "ptm.db") {
		t.Fatalf("ResolveDBPath('') with PTM_DB = %q", envPath)
	}

	flagPath, err := ResolveDBPath("~")
	if err != nil {
		t.Fatal(err)
	}
	if flagPath != home {
		t.Fatalf("ResolveDBPath('~') = %q, want %q", flagPath, home)
	}
}

func TestActorParsingAndResolution(t *testing.T) {
	if r, err := ParseActorRole(" USER "); err != nil || r != model.OwnerUser {
		t.Fatalf("expected user role, got %q err=%v", r, err)
	}
	if r, err := ParseActorRole("agent"); err != nil || r != model.OwnerAgent {
		t.Fatalf("expected agent role, got %q err=%v", r, err)
	}
	if _, err := ParseActorRole("robot"); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected validation error for robot actor, got %v", err)
	}

	t.Setenv("PTM_ACTOR", "user")
	t.Setenv("PTM_ACTOR_NAME", "colton")
	role, name, err := ResolveActor("", "")
	if err != nil || role != model.OwnerUser || name != "colton" {
		t.Fatalf("unexpected ResolveActor env result: role=%q name=%q err=%v", role, name, err)
	}

	role, name, err = ResolveActor("agent", "claude")
	if err != nil || role != model.OwnerAgent || name != "claude" {
		t.Fatalf("unexpected ResolveActor flag override: role=%q name=%q err=%v", role, name, err)
	}

	t.Setenv("PTM_ACTOR", "invalid")
	if _, _, err := ResolveActor("", ""); model.ExitCodeFor(err) != model.ExitValidation {
		t.Fatalf("expected validation error for invalid PTM_ACTOR, got %v", err)
	}
}

func TestResolveFeedbackDBPath(t *testing.T) {
	t.Setenv(FeedbackDBEnv, "")
	cases := map[string]string{
		"/data/ptm/ptm.db":          "/data/ptm/ptm-feedback.db",
		"/data/ptm/scratch.sqlite":  "/data/ptm/scratch-feedback.db",
		"/data/ptm/noext":           "/data/ptm/noext-feedback.db",
		"/data/ptm/ptm.db?mode=rwc": "/data/ptm/ptm-feedback.db",
		":memory:":                  ":memory:",
		"file:x?mode=memory":        ":memory:",
	}
	for in, want := range cases {
		got, err := ResolveFeedbackDBPath(in)
		if err != nil || got != want {
			t.Errorf("ResolveFeedbackDBPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	t.Setenv(FeedbackDBEnv, "/elsewhere/fb.db")
	if got, _ := ResolveFeedbackDBPath("/data/ptm/ptm.db"); got != "/elsewhere/fb.db" {
		t.Errorf("env override: got %q", got)
	}
}
