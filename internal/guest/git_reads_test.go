//go:build linux

package guest

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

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

// The poll takes a file with only a new inode as unchanged, without reading it,
// and still sees a change of size or of modification time.
func TestGitStatusSeesChanges(t *testing.T) {
	dir := boxgittest.Repo(t)
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return string(out)
	}
	path, then := filepath.Join(dir, "same.txt"), time.Unix(1_000_000_000, 0)
	// replace puts another file, with its own inode, where same.txt is.
	replace := func(text string, at time.Time) {
		t.Helper()
		next := filepath.Join(dir, ".git", "next")
		if err := os.WriteFile(next, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(next, at, at); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}
	run("git", "add", "same.txt")
	for _, c := range []struct {
		name, text string
		at         time.Time
		want       string
	}{
		// The text differs only to show that the file isn't read.
		{"only a new inode", "SAME\n", then, "work\n3\n1\n4 0\n"},
		{"same size, new time", "SAME\n", then.Add(time.Second), "work\n4\n1\n5 1\n"},
		{"new size, same time", "longer\n", then, "work\n4\n1\n5 1\n"},
	} {
		replace(c.text, c.at)
		if out := run("sh", "-c", gitStatusScript); out != c.want {
			t.Errorf("%s: status = %q, want %q", c.name, out, c.want)
		}
	}
}
