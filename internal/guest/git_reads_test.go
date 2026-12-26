//go:build linux

package guest

import (
	"os/exec"
	"testing"

	"github.com/mouizahmed/hutch/internal/boxgit/boxgittest"
)

// The status hutch-guest reads every few seconds leaves the index alone.
func TestGitStatusOnlyReads(t *testing.T) {
	dir := boxgittest.Repo(t)
	out := boxgittest.OnlyReads(t, dir, func() (string, error) {
		cmd := exec.Command("sh", "-c", gitStatusScript)
		cmd.Dir = dir
		out, err := cmd.Output()
		return string(out), err
	})
	// Branch, changes, unpushed commits, then lines added and removed.
	if want := "work\n3\n1\n4 0\n"; out != want {
		t.Errorf("status = %q, want %q", out, want)
	}
}
