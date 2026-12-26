//go:build linux

package worker

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/mouizahmed/hutch/internal/firecracker"
)

// A save its caller gives up on, as when the link to the lead drops, resumes
// the VM.
func TestSaveGivenUpOnResumesTheVM(t *testing.T) {
	dir, err := os.MkdirTemp("", "hs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var patches atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vm":
			patches.Add(1)
			rw.WriteHeader(http.StatusNoContent)
		case "/snapshot/create":
			cancel()
			<-r.Context().Done()
		}
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	w := &Worker{Root: dir}
	b := &Box{ID: "x", State: Running, Fresh: true}
	if err := os.MkdirAll(w.boxDir(b.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	m := &vm{w: w, box: b, jail: dir, api: firecracker.NewClient(sock)}
	if _, err := w.snapshotGen(ctx, b, m); err == nil {
		t.Fatal("the save worked")
	}
	if n := patches.Load(); n != 2 {
		t.Fatalf("%d changes of the VM's state, want paused and resumed", n)
	}
}
