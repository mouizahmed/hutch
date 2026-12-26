//go:build linux

package agent

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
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

// A crash is said again until the lead has taken a report with it.
func TestCrashIsToldOnce(t *testing.T) {
	w := &worker.Worker{Root: t.TempDir()}
	dir := filepath.Join(w.Root, "boxes", "b")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "box.json"), []byte(`{"id":"b","state":"running"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.RecordDeath("b"); err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(left, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	lead, err := yamux.Server(right, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lead.Close()
	told := make(chan int, 3)
	go rpc.Serve(t.Context(), lead, rpc.Mux{api.WorkerReport: rpc.Typed(func(_ context.Context, r api.Report, _ *rpc.Out) (any, error) {
		told <- len(r.Crashed)
		if len(told) == 1 {
			return nil, errors.New("the lead is stopping")
		}
		return nil, nil
	})}, nil)
	m := newMonitor(w, &uploader{})
	var server atomic.Pointer[yamux.Session]
	server.Store(sess)
	for range 3 {
		m.check(t.Context(), &server)
	}
	if got := []int{<-told, <-told, <-told}; !slices.Equal(got, []int{1, 1, 0}) {
		t.Fatalf("crashes in each report: %v", got)
	}
}
