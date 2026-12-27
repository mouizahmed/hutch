//go:build linux

package worker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/firecracker"
)

// wakeRuntime fails a wake with wakeErr and records the disk a cold start finds.
type wakeRuntime struct {
	boxRuntime
	w        *Worker
	wakeErr  error
	coldErr  error
	coldDisk string
	colds    int
}

func (r *wakeRuntime) wake(_ context.Context, b *Box, _ string) error {
	if r.wakeErr != nil {
		return r.wakeErr
	}
	b.State = Running
	return r.w.save(b)
}

func (r *wakeRuntime) coldStart(_ context.Context, b *Box) error {
	r.colds++
	if r.coldErr != nil {
		return r.coldErr
	}
	disk, err := os.ReadFile(filepath.Join(r.w.boxDir(b.ID), "rootfs.ext4"))
	r.coldDisk = string(disk)
	b.State = Running
	return errors.Join(err, r.w.save(b))
}

// A memory snapshot this machine refuses, though its class matched, still
// wakes the box: cold, from the disk taken with the snapshot (HUTCH-155).
// Any other wake failure leaves the box asleep with its snapshot.
func TestWakeColdWhenSnapshotRefused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wakeErr  error
		cold     bool
		archived bool
		coldErr  error
	}{
		{name: "refused", wakeErr: fmt.Errorf("%w: firecracker PUT /snapshot/load: 400 Bad Request: Failed to set all KVM MSRs", errSnapshotRefused), cold: true},
		{name: "other", wakeErr: errors.New("guest: no answer from hutch-guest")},
		{name: "warm"},
		{name: "archived", cold: true, archived: true},
		{name: "cold boot failed", wakeErr: errSnapshotRefused, cold: true, coldErr: errors.New("cold boot failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &Worker{Root: t.TempDir(), FCVersion: "v1.17.0", vendor: "intel"}
			bin := w.fcBin("", "firecracker")
			gen := w.genDir("b", 3)
			for _, d := range []string{filepath.Dir(bin), gen} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			files := map[string]string{
				bin:                               "",
				filepath.Join(gen, "rootfs.ext4"): "disk at generation 3",
				filepath.Join(gen, "vmstate"):     "vmstate",
				filepath.Join(gen, "mem"):         "mem",
				filepath.Join(w.boxDir("b"), "rootfs.ext4"): "disk written after the snapshot",
			}
			for f, data := range files {
				if err := os.WriteFile(f, []byte(data), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := clone(filepath.Join(gen, "mem"), filepath.Join(w.Root, "probe")); err != nil {
				t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs): %v", err)
			}
			state := Asleep
			if tc.archived {
				state = Archived
			}
			if err := w.save(&Box{ID: "b", State: state, Generation: 3, FCVersion: w.FCVersion, Class: w.Class()}); err != nil {
				t.Fatal(err)
			}
			rt := &wakeRuntime{w: w, wakeErr: tc.wakeErr, coldErr: tc.coldErr}
			w.fake = rt

			b, err := w.Wake(t.Context(), "b")
			report := api.Report{WokeCold: w.TakeColdWakes()}
			if tc.cold && !tc.archived && tc.coldErr == nil {
				if len(report.WokeCold) != 1 || report.WokeCold[0].Box != "b" || report.WokeCold[0].Reason != tc.wakeErr.Error() {
					t.Fatalf("report = %+v; want the refused snapshot's box and reason", report.WokeCold)
				}
			} else if len(report.WokeCold) != 0 {
				t.Fatalf("wake without a successful refused-snapshot fallback reported %+v", report.WokeCold)
			}
			if next := w.TakeColdWakes(); len(next) != 0 {
				t.Fatalf("next report repeated cold wakes: %+v", next)
			}
			saved, loadErr := w.load("b")
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if tc.coldErr != nil {
				if !errors.Is(err, tc.coldErr) || saved.State != Archived {
					t.Fatalf("failed cold boot = %v, saved %s; want cold boot error and archived", err, saved.State)
				}
				return
			}
			if tc.archived || tc.wakeErr == nil {
				if err != nil || b.State != Running || (rt.colds == 1) != tc.cold {
					t.Fatalf("Wake = %+v, %v, cold starts %d", b, err, rt.colds)
				}
				return
			}
			if !tc.cold {
				if err == nil || rt.colds != 0 || saved.State != Asleep || saved.Generation != 3 {
					t.Fatalf("Wake = %v, cold starts %d, saved %s at %d; want the error, asleep at 3", err, rt.colds, saved.State, saved.Generation)
				}
				if _, err := os.Stat(filepath.Join(gen, "mem")); err != nil {
					t.Fatalf("a failed wake dropped the memory snapshot: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Wake after a refused snapshot: %v", err)
			}
			if rt.colds != 1 || rt.coldDisk != "disk at generation 3" {
				t.Fatalf("cold starts %d on disk %q; want one, on generation 3's disk", rt.colds, rt.coldDisk)
			}
			if b.State != Running || saved.State != Running || saved.Generation != 4 {
				t.Fatalf("box %s, saved %s at generation %d; want running at 4", b.State, saved.State, saved.Generation)
			}
			if _, err := os.Stat(gen); !os.IsNotExist(err) {
				t.Fatalf("generation 3 with its memory kept: %v", err)
			}
			entries, err := os.ReadDir(w.genDir("b", 4))
			if err != nil || len(entries) != 1 || entries[0].Name() != "rootfs.ext4" {
				t.Fatalf("generation 4 = %v, %v; want its disk alone", entries, err)
			}
		})
	}
}

// A box that keeps only its disk, as after a resize, is copied by booting that
// disk at the box's size, whatever class it last ran on. The box is unchanged.
func TestForkDiskOnlyBox(t *testing.T) {
	w := &Worker{Root: t.TempDir(), FCVersion: "v1.17.0", vendor: "intel"}
	gen := w.genDir("a", 2)
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "rootfs.ext4"), []byte("the work"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := clone(filepath.Join(gen, "rootfs.ext4"), filepath.Join(w.Root, "probe")); err != nil {
		t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs): %v", err)
	}
	if err := w.save(&Box{ID: "a", State: Archived, Generation: 2, VCPUs: 2, MemMiB: 1536, Class: "another"}); err != nil {
		t.Fatal(err)
	}
	before := tree(t, filepath.Join(w.Root, "boxes", "a"))
	rt := &wakeRuntime{w: w}
	w.fake = rt
	b, err := w.Fork(t.Context(), "a", "b", Idle{}, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if b.State != Running || b.VCPUs != 2 || b.MemMiB != 1536 || rt.colds != 1 || rt.coldDisk != "the work" {
		t.Fatalf("copy = %+v, %d cold starts on %q", b, rt.colds, rt.coldDisk)
	}
	if after := tree(t, filepath.Join(w.Root, "boxes", "a")); after != before {
		t.Fatalf("the source was\n%s\nand is\n%s", before, after)
	}
}

// Whether a sleeping box still has its memory isn't in an error.
func TestDiskOnlyBoxIsAsleepInErrors(t *testing.T) {
	if got := (NotRunningError{ID: "a", State: Archived}).Error(); got != `box "a" is asleep` {
		t.Fatal(got)
	}
}

// Only Firecracker refusing the snapshot, a 400 from /snapshot/load, counts as
// refused: a VMM that is gone or failing otherwise does not.
func TestRestoreRefusedOnlyOnBadRequest(t *testing.T) {
	dir, err := os.MkdirTemp("", "hw-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	status := http.StatusBadRequest
	srv := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/snapshot/load" {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		rw.WriteHeader(status)
		fmt.Fprint(rw, `{"fault_message":"Load snapshot error: Failed to restore vCPUs"}`)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	m := &vm{api: firecracker.NewClient(sock)}
	if err := m.restore(t.Context()); !errors.Is(err, errSnapshotRefused) {
		t.Fatalf("400 from /snapshot/load = %v; want refused", err)
	}
	status = http.StatusInternalServerError
	if err := m.restore(t.Context()); err == nil || errors.Is(err, errSnapshotRefused) {
		t.Fatalf("500 from /snapshot/load = %v; want an error, not refused", err)
	}
	srv.Close()
	m = &vm{api: firecracker.NewClient(filepath.Join(dir, "gone.sock"))}
	if err := m.restore(t.Context()); err == nil || errors.Is(err, errSnapshotRefused) {
		t.Fatalf("no VMM = %v; want an error, not refused", err)
	}
}
