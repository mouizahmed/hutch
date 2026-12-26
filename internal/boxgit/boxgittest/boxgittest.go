// Package boxgittest checks that looking at a repository leaves its index alone.
package boxgittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Repo is a checkout on a branch with a commit origin/main lacks, a staged, an
// unstaged and an untracked file, and same.txt, which OnlyReads only touches.
func Repo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "work")
	run("config", "user.email", "t@example.com")
	run("config", "user.name", "t")
	write("same.txt", "same\n")
	write("changed.txt", "one\n")
	run("add", ".")
	run("commit", "-qm", "base")
	run("update-ref", "refs/remotes/origin/main", "HEAD")
	write("committed.txt", "two\n")
	run("add", ".")
	run("commit", "-qm", "more")
	write("staged.txt", "three\n")
	run("add", "staged.txt")
	write("changed.txt", "one\nfour\n")
	write("untracked.txt", "five\n")
	return dir
}

// OnlyReads gives same.txt a new timestamp and runs read, which must not
// replace dir's index; then, with someone else holding index.lock, read must
// answer the same. It returns that answer.
func OnlyReads(t *testing.T, dir string, read func() (string, error)) string {
	t.Helper()
	index := filepath.Join(dir, ".git", "index")
	touch := func(at int64) {
		t.Helper()
		if err := os.Chtimes(filepath.Join(dir, "same.txt"), time.Unix(at, 0), time.Unix(at, 0)); err != nil {
			t.Fatal(err)
		}
	}
	stat := func() os.FileInfo {
		t.Helper()
		info, err := os.Stat(index)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	touch(1_000_000_000)
	before := stat()
	out, err := read()
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, stat()) {
		t.Error("the read rewrote .git/index")
	}
	touch(1_100_000_000)
	lock := index + ".lock"
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(lock)
	locked, err := read()
	if err != nil {
		t.Fatalf("with index.lock held: %v", err)
	}
	if strings.TrimSpace(locked) != strings.TrimSpace(out) {
		t.Errorf("with index.lock held:\n%s\nwithout:\n%s", locked, out)
	}
	return out
}
