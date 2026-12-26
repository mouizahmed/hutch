package server

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/boxgit/boxgittest"
)

// Every script Hutch looks at a box's repository with leaves its index alone
// and answers while someone else holds index.lock.
func TestBoxGitReadScriptsOnlyRead(t *testing.T) {
	sh := func(script string, args ...string) []string {
		return append([]string{"sh", "-c", script, "sh"}, args...)
	}
	for name, argv := range map[string][]string{
		"git status":         sh(gitStatusScript, "main"),
		"diff of everything": sh(gitDiffScript1, "all"),
		"diff of a file":     sh(gitDiffScript1, "unstaged", "same.txt"),
		"diff of the box":    sh(gitDiffScript),
		// The archive's headers hold times, so compare what's in it.
		"work to copy":         sh(`sh -ec "$1" sh HEAD~1 "" | tar -xOf - commit staged unstaged`, captureBoxWorkScript),
		"verify's fingerprint": {"bash", "-c", fingerprintScript, "bash", "/workspace/same.txt"},
		"pull request":         {"bash", "-c", prScript, "bash", "main"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := boxgittest.Repo(t)
			box := &localBoxExec{root: dir}
			out := boxgittest.OnlyReads(t, dir, func() (string, error) {
				cmd := box.cmd(t.Context(), argv)
				cmd.Dir = dir
				out, err := cmd.Output()
				// prScript stops at uncommitted changes, before it pushes.
				if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && !(name == "pull request" && exit.ExitCode() == 3) {
					return "", errors.New(string(exit.Stderr))
				} else if exit == nil && err != nil {
					return "", err
				}
				return string(out), nil
			})
			if strings.Contains(out, "same.txt") {
				t.Errorf("a file that was only touched shows:\n%s", out)
			}
		})
	}
}
