package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMkdirOwnedScript checks that linkPath gives dev the directories it creates
// and leaves the owner of those that already existed alone.
func TestMkdirOwnedScript(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "chown.log")
	stub := "#!/bin/sh\necho \"$@\" >> " + log + "\n"
	if err := os.WriteFile(filepath.Join(bin, "chown"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}

	p := filepath.Join(root, "tmp", "claude-1000", "x y", "ht")
	if out, err := mkdirOwned(p, bin).CombinedOutput(); err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		t.Fatalf("%s not created: %v", p, err)
	}
	got, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"dev:dev " + filepath.Join(root, "tmp", "claude-1000"),
		"dev:dev " + filepath.Join(root, "tmp", "claude-1000", "x y"),
		"dev:dev " + p,
	}, "\n") + "\n"
	if string(got) != want {
		t.Fatalf("chown calls:\n%s\nwant:\n%s", got, want)
	}

	// A second run over the now-existing path changes no owner.
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if out, err := mkdirOwned(p, bin).CombinedOutput(); err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		b, _ := os.ReadFile(log)
		t.Fatalf("existing directories were chowned:\n%s", b)
	}
}

// mkdirOwned runs mkdirOwnedScript for p with bin, holding a stub chown, first on PATH.
func mkdirOwned(p, bin string) *exec.Cmd {
	cmd := exec.Command("sh", "-ec", "p=$1\n"+mkdirOwnedScript, "sh", p)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return cmd
}
