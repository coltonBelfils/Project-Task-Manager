package model

import (
	"testing"
)

func TestRefPathAndPattern(t *testing.T) {
	for _, c := range []struct{ ref, path, pattern string }{
		{"internal/store/tasks.go:StartTask", "internal/store/tasks.go", "internal/store/tasks.go"},
		{" ./web/js/#L3 ", "web/js", "web/js/"},
		{"store.go (helpers)", "store.go", "store.go"},
		{"store.go#L12", "store.go", "store.go"},
		{"internal/link/", "internal/link", "internal/link/"},
		{"Makefile", "Makefile", "Makefile"},
		{"web/*.js", "", "web/*.js"}, // a pattern, not a path
		{"docs/My File.md", "docs/My File.md", "docs/My"},
		{"docs/a (1).md", "docs/a (1).md", "docs/a"},
		{"/etc/passwd", "", "etc/passwd"}, // never a path in the repository
		{"../x.go", "", "../x.go"},
		{"https://example.com/a", "", "https"},
		{"", "", ""},
		{".", "", ""},
	} {
		if got := RefPath(c.ref); got != c.path {
			t.Errorf("RefPath(%q) = %q, want %q", c.ref, got, c.path)
		}
		if got := RefPattern(c.ref); got != c.pattern {
			t.Errorf("RefPattern(%q) = %q, want %q", c.ref, got, c.pattern)
		}
	}
}
