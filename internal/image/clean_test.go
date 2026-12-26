//go:build linux

package image

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// What a cut build left goes at start, but nothing while a build is running
// (HUTCH-375).
func TestClean(t *testing.T) {
	b := &Builder{Root: t.TempDir()}
	for _, f := range []string{"buildkit/build.lock", "tmp/build-x-1/tree/f", "tmp/other",
		"images/built/rootfs.ext4", "images/built/image.json", "images/built/rootfs.ext4.tmp", "images/built/oci.tmp/index.json",
		"images/first-cut/rootfs.ext4", "images/..remove-interrupted/image.json"} {
		path := filepath.Join(b.Root, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	left := func() (out []string) {
		for _, f := range []string{"tmp/build-x-1", "tmp/other", "images/built/rootfs.ext4", "images/built/rootfs.ext4.tmp", "images/built/oci.tmp", "images/first-cut", "images/..remove-interrupted"} {
			if _, err := os.Stat(filepath.Join(b.Root, f)); err == nil {
				out = append(out, f)
			}
		}
		return out
	}
	all := left()
	if _, err := b.Get("..remove-interrupted"); err == nil {
		t.Fatal("interrupted removal can be read as an image")
	}
	running, err := os.Open(filepath.Join(b.Root, "buildkit", "build.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(running.Fd()), unix.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	if err := b.Clean(); err != nil || !slices.Equal(left(), all) {
		t.Fatalf("with a build running: %v, left %v", err, left())
	}
	running.Close()
	if err := b.Clean(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"tmp/other", "images/built/rootfs.ext4"}; !slices.Equal(left(), want) {
		t.Fatalf("left %v, want %v", left(), want)
	}
}

// There is no moment without a whole layout: images are built FROM it.
func TestSwap(t *testing.T) {
	dir := t.TempDir()
	staged, layout := filepath.Join(dir, "oci.tmp"), filepath.Join(dir, "oci")
	read := func(path string) string {
		data, _ := os.ReadFile(filepath.Join(path, "index.json"))
		return string(data)
	}
	for _, c := range []struct{ put, left string }{{"first", ""}, {"second", "first"}} {
		if err := os.RemoveAll(staged); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(staged, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(staged, "index.json"), []byte(c.put), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := swap(staged, layout); err != nil {
			t.Fatal(err)
		}
		if got, left := read(layout), read(staged); got != c.put || left != c.left {
			t.Fatalf("the layout is %q and %q is left, want %q and %q", got, left, c.put, c.left)
		}
	}
}
