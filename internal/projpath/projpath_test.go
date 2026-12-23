package projpath

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"ptm/internal/model"
)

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

func TestResolve(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		"":                            "",
		" " + link + "/ ":             real,
		filepath.Join(link, "a/b.go"): filepath.Join(real, "a", "b.go"), // not there yet
		link + "/x/../y":              filepath.Join(real, "y"),
		"no-such-file":                Resolve(wd) + "/no-such-file",
		"/no-such-dir/x":              "/no-such-dir/x",
	} {
		if got := Resolve(in); got != want {
			t.Errorf("Resolve(%q) = %q, want %q", in, got, want)
		}
	}
}
