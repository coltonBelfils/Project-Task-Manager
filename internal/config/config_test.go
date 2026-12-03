package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

func TestCanonicalPathAndDetectProjectFromCWD(t *testing.T) {
	if got, err := CanonicalPath("   "); err != nil || got != "" {
		t.Fatalf("expected empty CanonicalPath, got %q err=%v", got, err)
	}

	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}

	rootOuter := filepath.Join(realBase, "workspace")
	rootInner := filepath.Join(rootOuter, "nested-app")
	subInner := filepath.Join(rootInner, "cmd", "app")
	archivedRoot := filepath.Join(realBase, "archived-proj")
	for _, d := range []string{subInner, archivedRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Non-existent path still cleans cleanly.
	nonExistent := filepath.Join(realBase, "does", "..", "not-exist")
	cp, err := CanonicalPath(nonExistent)
	if err != nil || cp != filepath.Join(realBase, "not-exist") {
		t.Fatalf("unexpected non-existent CanonicalPath: %q err=%v", cp, err)
	}

	// Symlink resolves to target.
	linkPath := filepath.Join(realBase, "link-inner")
	if err := os.Symlink(rootInner, linkPath); err == nil {
		resolved, err := CanonicalPath(linkPath)
		if err != nil || resolved != rootInner {
			t.Fatalf("expected symlink to resolve to %q, got %q err=%v", rootInner, resolved, err)
		}
	}

	projects := []model.Project{
		{ID: 1, Key: "OUT", Slug: "outer", RootPath: rootOuter},
		{ID: 2, Key: "INN", Slug: "inner-app", RootPath: rootInner},
		{ID: 3, Key: "ARC", Slug: "archived", RootPath: archivedRoot, Archived: true},
	}

	// Deepest matching RootPath wins.
	if p := DetectProjectFromCWD(subInner, projects); p == nil || p.Key != "INN" {
		t.Fatalf("expected deepest match INN, got %+v", p)
	}
	// Exact root match works.
	if p := DetectProjectFromCWD(rootOuter, projects); p == nil || p.Key != "OUT" {
		t.Fatalf("expected exact match OUT, got %+v", p)
	}
	// Archived projects are ignored.
	if p := DetectProjectFromCWD(archivedRoot, projects); p != nil {
		t.Fatalf("expected nil for archived project path, got %+v", p)
	}

	// .ptm-project marker overrides by slug (or key) and skips archived markers.
	markerDir := filepath.Join(subInner, "override")
	if err := os.MkdirAll(markerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(markerDir, MarkerFileName), []byte("outer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := DetectProjectFromCWD(markerDir, projects); p == nil || p.Key != "OUT" {
		t.Fatalf("expected marker override OUT by slug, got %+v", p)
	}

	// Case-insensitive path matching on darwin/windows.
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		upper := strings.ToUpper(subInner)
		if !isPathWithin(upper, rootInner) {
			t.Fatalf("expected case-insensitive isPathWithin(%q, %q) to be true on %s", upper, rootInner, runtime.GOOS)
		}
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
