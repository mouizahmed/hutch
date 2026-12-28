//go:build linux

package worker

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// A checkpointed box runs on while its save is still being put together, and one
// that fails from there on leaves the box running and its last save as it was
// (HUTCH-432).
func TestCheckpointResumesBeforeTheMerge(t *testing.T) {
	for _, broken := range []bool{false, true} {
		root, err := os.MkdirTemp("", "hw-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(root) })
		w := &Worker{Root: root}
		b := &Box{ID: "b", State: Running, Generation: 1, BaseMem: filepath.Join(w.genDir("b", 1), "mem")}
		page := func(c byte) []byte { return bytes.Repeat([]byte{c}, pageSize) }
		put := func(path string, data ...[]byte) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, slices.Concat(data...), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		put(b.BaseMem, page('a'), page('b'))
		put(filepath.Join(w.boxDir("b"), "rootfs.ext4"), page('d'))
		if err := clone(b.BaseMem, filepath.Join(root, "probe")); err != nil {
			t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs): %v", err)
		}
		if err := w.save(b); err != nil {
			t.Fatal(err)
		}

		snap := filepath.Join(w.jailRoot("b"), jailSnap)
		put(filepath.Join(snap, "vmstate"), nil)
		sock := filepath.Join(w.jailRoot("b"), jailAPI)
		if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var states []string
		srv := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.URL.Path == "/snapshot/create" {
				put(filepath.Join(snap, "vmstate"), []byte("state"))
				diff, err := os.Create(filepath.Join(snap, "mem"))
				if err != nil {
					t.Error(err)
					return
				}
				diff.WriteAt(page('c'), pageSize)
				diff.Close()
				rw.WriteHeader(http.StatusNoContent)
				return
			}
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			states = append(states, body["state"])
			if body["state"] == "Resumed" {
				staged := filepath.Join(w.snapshots("b"), ".2.tmp")
				if disk, err := os.ReadFile(filepath.Join(staged, "rootfs.ext4")); err != nil || !bytes.Equal(disk, page('d')) {
					t.Errorf("resumed before its disk was copied: %v", err)
				}
				if _, err := os.Stat(filepath.Join(staged, "mem")); err == nil {
					t.Error("still paused while its memory was put together")
				}
				put(filepath.Join(w.boxDir("b"), "rootfs.ext4"), page('e'))
				if broken {
					os.Remove(filepath.Join(snap, "mem"))
				}
			}
			rw.WriteHeader(http.StatusNoContent)
		})}
		go srv.Serve(ln)
		t.Cleanup(func() { srv.Close() })

		err = w.snapshotGen(t.Context(), b, w.running(b), true)
		if !slices.Equal(states, []string{"Paused", "Resumed"}) {
			t.Errorf("the VM was %v, want it paused and resumed once", states)
		}
		if broken {
			if err == nil || b.Generation != 1 || b.BaseMem != "" {
				t.Errorf("a failed merge: %v, at save %d with base %q", err, b.Generation, b.BaseMem)
			}
			if got := generations(w.snapshots("b")); !slices.Equal(got, []int{1}) {
				t.Errorf("saves %v, want the first alone", got)
			}
			continue
		}
		if err != nil || b.Generation != 2 {
			t.Fatalf("save %d: %v", b.Generation, err)
		}
		mem, _ := os.ReadFile(filepath.Join(w.genDir("b", 2), "mem"))
		if !bytes.Equal(mem, slices.Concat(page('a'), page('c'))) {
			t.Error("the save's memory isn't the last one with what changed")
		}
		if disk, _ := os.ReadFile(filepath.Join(w.genDir("b", 2), "rootfs.ext4")); !bytes.Equal(disk, page('d')) {
			t.Error("the save has the disk of after the pause")
		}
	}
}
