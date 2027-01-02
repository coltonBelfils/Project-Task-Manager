package main

import (
	"slices"
	"strings"
	"testing"
)

func TestSanitizeServicePath(t *testing.T) {
	home := "/home/alice"
	raw := strings.Join([]string{
		"",
		"relative/bin",
		"/tmp/agent-bin",
		"/private/tmp/foo",
		"/var/tmp/bar",
		"/var/folders/ab/xyz/T/wrap",
		"/home/alice/.cache/rm-guard/bin",
		"/opt/custom/bin",
		"/usr/bin",
		"/opt/custom/bin", // duplicate
	}, ":")

	got := strings.Split(sanitizeServicePathFor("darwin", raw, home, "/opt/ptm/bin"), ":")
	for _, banned := range []string{"", "relative/bin", "/tmp/agent-bin", "/private/tmp/foo", "/var/tmp/bar", "/var/folders/ab/xyz/T/wrap", "/home/alice/.cache/rm-guard/bin"} {
		if slices.Contains(got, banned) {
			t.Errorf("sanitized PATH kept ephemeral entry %q: %v", banned, got)
		}
	}
	for _, want := range []string{"/opt/custom/bin", "/opt/ptm/bin", "/home/alice/.local/bin", "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		if !slices.Contains(got, want) {
			t.Errorf("sanitized PATH missing %q: %v", want, got)
		}
	}
	count := 0
	for _, s := range got {
		if s == "/opt/custom/bin" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected deduplicated /opt/custom/bin, got %v", got)
	}
}
