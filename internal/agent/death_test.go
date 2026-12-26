//go:build linux

package agent

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/worker"
)

// A dead box whose disk takes long to check holds up nothing else.
func TestDeathHoldsUpNoCheck(t *testing.T) {
	w, bin := &worker.Worker{Root: t.TempDir()}, t.TempDir()
	begun := filepath.Join(bin, "begun")
	for path, data := range map[string]string{
		filepath.Join(bin, "e2fsck"):                       "#!/bin/sh\necho >>" + begun + "\nexec sleep 60\n",
		filepath.Join(w.Root, "boxes", "b", "box.json"):    `{"id":"b","state":"running"}`,
		filepath.Join(w.Root, "boxes", "b", "rootfs.ext4"): "disk",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	m := newMonitor(w, nil)
	var server atomic.Pointer[yamux.Session]
	start := time.Now()
	for range 3 {
		m.check(t.Context(), &server)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the checks took %v", took)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if data, _ := os.ReadFile(begun); len(data) == 1 {
			break
		} else if len(data) > 1 {
			t.Fatal("its disk is checked more than once at a time")
		} else if time.Now().After(end) {
			t.Skip("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs)")
		}
	}
	if err := w.Remove("b"); err != nil {
		t.Fatal(err)
	}
}
