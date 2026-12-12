package store

import (
	"strings"
	"testing"
)

func TestRedactCommonTokenFormats(t *testing.T) {
	for _, c := range []struct{ name, secret string }{
		{"ptm", "ptm_" + "0123456789abcdef0123"},
		{"ptm worker", "ptm_" + "w_0123456789abcdef0123"},
		{"openai", "sk-" + "proj-abcdefghij0123"},
		{"google", "AIza" + "SyAbcdefghijklmnop1234"},
		{"groq", "gsk_abcdefghijklmnopqrstuv"},
		{"nvidia", "nvapi-abcdefghijklmnopqrstuv"},
		{"github classic", "ghp_" + "abcdefghijklmnopqrstuvwxyz0123456789"},
		{"github oauth", "gho_" + "abcdefghijklmnopqrstuvwxyz0123456789"},
		{"github server", "ghs_" + "abcdefghijklmnopqrstuvwxyz0123456789"},
		{"github user", "ghu_" + "abcdefghijklmnopqrstuvwxyz0123456789"},
		{"github refresh", "ghr_" + "abcdefghijklmnopqrstuvwxyz0123456789"},
		{"github fine-grained", "github_pat_" + "11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz0123456789"},
		{"slack bot", "xoxb-" + "1234567890-0987654321-AbCdEfGhIjKl"},
		{"slack user", "xoxp-" + "1234567890-0987654321-AbCdEfGhIjKl"},
		{"slack app", "xoxa-" + "2-1234567890-abcdefghij"},
		{"aws access key", "AKIA" + "IOSFODNN7EXAMPLE"},
		{"aws temp key", "ASIA" + "IOSFODNN7EXAMPLE"},
		{"bearer", "Bearer abcdefgh12345"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := "line one\nfailed with " + c.secret + " oops\nline three"
			got := Redact(in)
			if strings.Contains(got, c.secret) {
				t.Fatalf("secret leaked: %q", got)
			}
			if want := "line one\nfailed with [redacted] oops\nline three"; got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestRedactLeavesOrdinaryTextAlone(t *testing.T) {
	for _, s := range []string{
		"AKIA is not a key", "the xox- prefix alone", "github_pat_" + "short", "PTM-338 redact tokens",
	} {
		if got := Redact(s); got != s {
			t.Fatalf("%q changed to %q", s, got)
		}
	}
}
