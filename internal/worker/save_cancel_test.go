//go:build linux

package worker

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mouizahmed/hutch/internal/firecracker"
	"github.com/mouizahmed/hutch/internal/rpc"
)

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
	if err := w.snapshotGen(ctx, b, m, true); err == nil {
		t.Fatal("the save worked")
	}
	if n := patches.Load(); n != 2 {
		t.Fatalf("%d changes of the VM's state, want paused and resumed", n)
	}
}

func TestSaveOfABoxWhoseVMDiedSaysSo(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	b := &Box{ID: "x", State: Running}
	if err := os.MkdirAll(w.boxDir(b.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.save(b); err != nil {
		t.Fatal(err)
	}
	_, err := w.Checkpoint(t.Context(), b.ID)
	if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "VM died") {
		t.Fatalf("save = %v, want a conflict that says the VM died", err)
	}
}
