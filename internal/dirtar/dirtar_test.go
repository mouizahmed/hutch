package dirtar

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	var buf bytes.Buffer
	files, err := Files(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(&buf, dir, files); err != nil {
		t.Fatal(err)
	}
	var out []string
	tr := tar.NewReader(&buf)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, h.Name)
	}
	slices.Sort(out)
	return out
}

func TestDirInAGitCheckoutKeepsWhatGitignoreKeeps(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	write(t, dir, ".gitignore", "node_modules/\n*.log\n")
	write(t, dir, "Makefile", "test:\n")
	write(t, dir, "src/main.go", "package main\n")
	write(t, dir, "node_modules/x/index.js", "x\n")
	write(t, dir, "debug.log", "x\n")
	got := names(t, dir)
	want := []string{".gitignore", "Makefile", "src/main.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	// A subfolder of the checkout gives its own files, relative to it.
	if got := names(t, filepath.Join(dir, "src")); !slices.Equal(got, []string{"main.go"}) {
		t.Fatalf("subfolder: got %v", got)
	}
}

func TestDirOutsideGitTakesEverythingButDotGit(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.txt", "a")
	write(t, dir, "sub/b.txt", "b")
	write(t, dir, "sub/.git/config", "x")
	if err := os.Symlink("a.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	got := names(t, dir)
	want := []string{"a.txt", "link", "sub/b.txt"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
