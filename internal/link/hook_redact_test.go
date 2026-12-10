package link

import "testing"

func TestCleanHookModelDropsTokenLookingValues(t *testing.T) {
	for _, secret := range []string{
		"github_pat_" + "11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz0123456789",
		"xoxb-" + "1234567890-0987654321-AbCdEfGhIjKl",
		"AKIA" + "IOSFODNN7EXAMPLE",
	} {
		if got := cleanHookModel(secret); got != "" {
			t.Fatalf("%s: kept %q", secret, got)
		}
	}
	if got := cleanHookModel("claude-opus-5-5"); got != "claude-opus-5-5" {
		t.Fatalf("model name changed: %q", got)
	}
}
