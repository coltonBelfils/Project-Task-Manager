package runner

import (
	"strings"
	"testing"
)

func TestRedactGitHubSlackAWSTokens(t *testing.T) {
	for _, secret := range []string{
		"ptm_" + "w_0123456789abcdef0123",
		"ghp_" + "abcdefghijklmnopqrstuvwxyz0123456789",
		"github_pat_" + "11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz0123456789",
		"xoxb-" + "1234567890-0987654321-AbCdEfGhIjKl",
		"AKIA" + "IOSFODNN7EXAMPLE",
		"ASIA" + "IOSFODNN7EXAMPLE",
	} {
		got := Redact("a\nkey " + secret + " end\nb")
		if strings.Contains(got, secret) || got != "a\nkey [redacted] end\nb" {
			t.Fatalf("%s: %q", secret, got)
		}
	}
}
