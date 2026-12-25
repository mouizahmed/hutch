//go:build linux

package guest

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

func TestWriteUnder(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	path := func(p string) string { return filepath.Join(root, p) }
	put := func(p, content string) {
		t.Helper()
		if err := os.WriteFile(path(p), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hash := func(s string) []string { return []string{fmt.Sprintf("%x", sha256.Sum256([]byte(s)))} }
	// run writes content at p ("-" removes it), where Hutch last wrote was, and
	// checks what's there then and what the error says.
	run := func(keep bool, p, content string, was []string, there, says string) {
		t.Helper()
		f := guestproto.File{Path: p, Mode: 0o600, Data: []byte(content), Was: was}
		if content == "-" {
			f.Data, f.Remove = nil, true
		}
		err := writeUnder(guestproto.Files{Root: root, Keep: keep, Files: []guestproto.File{f}}, os.Getuid(), os.Getgid())
		if (says == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), says) {
			t.Fatalf("%s: %v, want %q", p, err, says)
		}
		got, readErr := os.ReadFile(path(p))
		if readErr != nil {
			got = []byte("-")
		}
		if string(got) != there {
			t.Fatalf("%s holds %q, want %q", p, got, there)
		}
	}

	run(true, "deep/new/.env", "1", nil, "1", "")
	run(true, "deep/new/.env", "2", hash("1"), "2", "")
	run(true, "deep/new/.env", "2", hash("1"), "2", "") // again, after a crash
	put("deep/new/.env", "mine")
	run(true, "deep/new/.env", "2", hash("2"), "mine", "") // the secret didn't change
	run(true, "deep/new/.env", "3", hash("2"), "mine", "edited")
	run(true, "deep/new/.env", "-", hash("2"), "mine", "edited")
	run(false, "deep/new/.env", "3", nil, "3", "") // a new box
	run(true, "deep/new/.env", "-", hash("3"), "-", "")
	run(true, "deep/new/.env", "-", hash("3"), "-", "")
	run(true, "gone/.env", "-", hash("3"), "-", "")
	run(true, ".env", "4", hash("3"), "4", "") // deleted by hand, or never there
	put("own", "mine")
	run(true, "own", "1", nil, "mine", "own file")

	if err := os.Symlink(outside, path("linkdir")); err != nil {
		t.Fatal(err)
	}
	for _, keep := range []bool{true, false} {
		run(keep, "linkdir/inside", "1", nil, "-", "symlink")
		run(keep, "linkdir/more/inside", "1", nil, "-", "symlink")
	}
	if left, err := os.ReadDir(outside); err != nil || len(left) != 0 {
		t.Fatalf("outside the root: %v %v", left, err)
	}
	// A removal never follows one either.
	if err := os.WriteFile(filepath.Join(outside, "inside"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(false, "linkdir/inside", "-", hash("1"), "1", "symlink")

	target := filepath.Join(outside, "target")
	if err := os.WriteFile(target, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path("link")); err != nil {
		t.Fatal(err)
	}
	run(true, "link", "1", nil, "untouched", "symlink")
	run(false, "link", "1", nil, "1", "") // replaced, not followed
	if got, err := os.ReadFile(target); err != nil || string(got) != "untouched" {
		t.Fatalf("target = %q %v", got, err)
	}
	run(true, "../escape", "1", nil, "-", "inside the checkout")
}
