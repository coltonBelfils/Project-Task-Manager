package cli

import (
	"os"
	"strings"
	"testing"
)

// TestMain drops inherited PTM_* variables and the real ~/.config/ptm, so no test can reach
// a real database or server.
func TestMain(m *testing.M) {
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "PTM_") {
			os.Unsetenv(k)
		}
	}
	home, err := os.MkdirTemp("", "ptm-cli-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
