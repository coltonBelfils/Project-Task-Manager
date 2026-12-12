package verify

import "testing"

func TestMatchRefDoubleStar(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"**/*.go", "a.go", true},
		{"**/*.go", "x/y/a.go", true},
		{"**/*.go", "x/a.txt", false},
		{"**/*.go", "a.txt", false},
		{"internal/**/*.go", "internal/a.go", true},
		{"internal/**/*.go", "internal/x/a.go", true},
		{"internal/**/*.go", "internal/x/y/a.go", true},
		{"internal/**/*.go", "internal/secrets.txt", false},
		{"internal/**/*.go", "internal/x/secrets.txt", false},
		{"internal/**/*.go", "cmd/a.go", false},
		{"internal/**", "internal/x/y", true},
		{"internal/**", "internal/a.go", true},
		{"internal/**", "internalX/a.go", false},
		{"internal/**/", "internal/x/y", true},
		{"**", "anything/at/all", true},
		{"a/**/b/*.go", "a/b/c.go", true},
		{"a/**/b/*.go", "a/x/y/b/c.go", true},
		{"a/**/b/*.go", "a/x/y/c.go", false},
		{"**/testdata", "x/testdata/f.json", true}, // directory glob covers its contents
		{"internal/*/x.go", "internal/a/b/x.go", false},
		{"web/[", "web/[", false}, // malformed pattern matches nothing
	}
	for _, c := range cases {
		if got := matchRef(c.pattern, c.path); got != c.want {
			t.Errorf("matchRef(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}
