package redact

import (
	"encoding/json"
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
			for name, redact := range map[string]func(string) string{"Text": Text, "Tokens": Tokens} {
				if got, want := redact(in), "line one\nfailed with [redacted] oops\nline three"; got != want {
					t.Errorf("%s: got %q, want %q", name, got, want)
				}
			}
			if !HasToken(in) {
				t.Error("HasToken does not see it")
			}
		})
	}
}

func TestRedactLeavesOrdinaryTextAlone(t *testing.T) {
	for _, s := range []string{
		"AKIA is not a key", "the xox- prefix alone", "github_pat_" + "short", "PTM-338 redact tokens", "used 5000 tokens: a lot",
	} {
		if got := Text(s); got != s || HasToken(s) {
			t.Fatalf("%q changed to %q (token: %v)", s, got, HasToken(s))
		}
	}
}

func TestTextHidesWhatASecretNameHolds(t *testing.T) {
	for in, want := range map[string]string{
		"DB_PASSWORD=hunter2 make":           "DB_PASSWORD=[redacted] make",
		"api_key: abc\nnext line":            "api_key=[redacted]\nnext line",
		"MY_TOKEN=" + "sk-" + "abcdefghijkl": "MY_TOKEN=[redacted]",
	} {
		if got := Text(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
		if again := Text(want); again != want {
			t.Errorf("a second pass changed %q to %q", want, again)
		}
	}
}

// What Text cuts out can reach past the end of a JSON string; Tokens cannot.
func TestTokensKeepsJSONValid(t *testing.T) {
	in := `{"reasons":"PASSWORD=x","note":"Bearer abcdefgh12345","key":"sk-` + `abcdefghijkl"}`
	got := Tokens(in)
	var m map[string]string
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatalf("%v: %s", err, got)
	}
	if m["reasons"] != "PASSWORD=x" || m["note"] != "[redacted]" || m["key"] != "[redacted]" {
		t.Fatalf("%v", m)
	}
}
