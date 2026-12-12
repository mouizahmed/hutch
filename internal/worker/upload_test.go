//go:build linux

package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Removing a box stops its upload in flight and waits for it, so the upload's
// manifest never lands after the box's place in the bucket is deleted; and no
// upload starts while the box is being removed (HUTCH-183).
func TestRemoveStopsUpload(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(w.Root, "boxes"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	up := &upload{cancel: cancel, done: make(chan struct{})}
	if !w.beginUpload("b", up) {
		t.Fatal("an upload didn't start")
	}
	removed := make(chan error, 1)
	go func() { removed <- w.Remove("b") }()

	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Remove didn't cancel the upload")
	}
	if w.beginUpload("b", &upload{cancel: func() {}, done: make(chan struct{})}) {
		t.Fatal("an upload started while the box was being removed")
	}
	select {
	case err := <-removed:
		t.Fatalf("Remove returned (%v) before the upload did", err)
	case <-time.After(50 * time.Millisecond):
	}
	w.endUpload("b", up)
	select {
	case err := <-removed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Remove didn't return once the upload did")
	}
	if !w.beginUpload("b", &upload{cancel: func() {}, done: make(chan struct{})}) {
		t.Fatal("uploads stayed stopped after Remove")
	}
}
