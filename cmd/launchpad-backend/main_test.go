package main

import (
	"os"
	"strings"
	"testing"
)

// TestMain clears any LAUNCHPAD_* variables the shell set, such as a
// developer's own config, so the tests see only the ones they set.
func TestMain(m *testing.M) {
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, envPrefix+"_") {
			_ = os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}
