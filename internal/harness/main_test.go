package harness

import (
	"os"
	"testing"
)

// The tests run in agent sessions too, and T3 Code's name its folder.
func TestMain(m *testing.M) {
	_ = os.Unsetenv("T3CODE_HOME")
	os.Exit(m.Run())
}
