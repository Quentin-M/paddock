package agents

import (
	"os"
	"testing"
)

// TestMain points HOME at an empty dir, so a test that forgets its own HOME renders into a scratch
// tree instead of the real ~/.claude and ~/.omp.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "agents-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Unsetenv("XDG_DATA_HOME")
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
