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
		"images/first-cut/rootfs.ext4"} {
		path := filepath.Join(b.Root, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	left := func() (out []string) {
		for _, f := range []string{"tmp/build-x-1", "tmp/other", "images/built/rootfs.ext4", "images/built/rootfs.ext4.tmp", "images/built/oci.tmp", "images/first-cut"} {
			if _, err := os.Stat(filepath.Join(b.Root, f)); err == nil {
				out = append(out, f)
			}
		}
		return out
	}
	all := left()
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

// A default image cut as its layout was replaced has the new one.
func TestCleanFinishesTheDefaultLayout(t *testing.T) {
	b := &Builder{Root: t.TempDir()}
	for _, f := range []string{"buildkit/build.lock", "images/base/image.json", "images/base/oci.tmp/index.json"} {
		path := filepath.Join(b.Root, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Clean(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(b.Dir(Default), "oci", "index.json")); err != nil {
		t.Fatal(err)
	}
}
