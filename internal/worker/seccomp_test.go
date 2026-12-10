package worker

import (
	"os"
	"strings"
	"testing"
)

// S9: Firecracker runs with its default seccomp filter, so the VMM's command
// line must never turn it off or swap in another filter.
func TestSeccompOn(t *testing.T) {
	src, err := os.ReadFile("vm.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{`"--no-seccomp"`, `"--seccomp-filter"`, `"--seccomp-level"`} {
		if strings.Contains(string(src), flag) {
			t.Errorf("vm.go passes %s to Firecracker", flag)
		}
	}
}
