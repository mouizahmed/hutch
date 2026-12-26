//go:build linux

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/names"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// A box can't be made from an image the machine lacks: the refusal lists the
// images there are, and leaves no box directory behind.
func TestBootMissingImage(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"images/base", "images/half"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "images/base/rootfs.ext4"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Root: root}
	_, err := w.Boot(t.Context(), "probe", "default", 1, 1024, 0, Idle{}, nil, nil, false)
	if rpc.KindOf(err) != rpc.Invalid || !strings.Contains(err.Error(), "images here: base") || strings.Contains(err.Error(), "half") {
		t.Fatalf("Boot with a missing image: %v", err)
	}
	if _, err := os.Stat(w.boxDir("probe")); err == nil {
		t.Fatal("box directory left behind")
	}
}

// Both default and environment templates must recover a disk left by a boot that
// stopped before saving box.json. Recorded boxes and corrupt records stay put.
func TestBootInterruptedDisk(t *testing.T) {
	for _, record := range []string{"", `{"id":"probe","state":"asleep"}`, "broken"} {
		t.Run("record="+record, func(t *testing.T) {
			w := &Worker{Root: t.TempDir()}
			for _, dir := range []string{w.imageDir("base"), w.boxDir("probe")} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			image := filepath.Join(w.imageDir("base"), "rootfs.ext4")
			disk := filepath.Join(w.boxDir("probe"), "rootfs.ext4")
			for path, data := range map[string]string{image: "base image", disk: "partial disk"} {
				if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if record != "" {
				if err := os.WriteFile(filepath.Join(w.boxDir("probe"), "box.json"), []byte(record), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			rt := &wakeRuntime{w: w}
			w.fake = rt
			if record == "" {
				if err := clone(image, filepath.Join(w.Root, "reflink-probe")); err != nil {
					t.Skipf("needs a filesystem with reflink: %v", err)
				}
			}
			b, err := w.Boot(t.Context(), "probe", "base", 1, 1024, 0, Idle{}, nil, nil, false)
			if record == "" {
				if err != nil || b == nil || b.State != Running || rt.colds != 1 || rt.coldDisk != "base image" {
					t.Fatalf("rebuild = %v, %v; starts %d, disk %q", b, err, rt.colds, rt.coldDisk)
				}
				if _, err := w.Get("probe"); err != nil {
					t.Fatalf("rebuilt box not recorded: %v", err)
				}
				return
			}
			if err == nil || rt.colds != 0 {
				t.Fatalf("existing record: error %v, starts %d", err, rt.colds)
			}
			if record != "broken" && rpc.KindOf(err) != rpc.Conflict {
				t.Fatalf("recorded box: want conflict, got %v", err)
			}
			if data, err := os.ReadFile(disk); err != nil || string(data) != "partial disk" {
				t.Fatalf("existing disk changed: %q, %v", data, err)
			}
		})
	}
}

// TestLockStabilityAcrossConcurrentRemove verifies that lock() re-acquires the
// current path inode when another goroutine unlinks the lock file (as Remove or
// Rename does), maintaining strict mutual exclusion.
func TestLockStabilityAcrossConcurrentRemove(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "boxes"), 0o755); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Root: root}
	const id = "lock-test"

	var held atomic.Int32
	var overlap atomic.Bool
	var wg sync.WaitGroup

	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 80 {
				unlock, err := w.lock(id)
				if err != nil {
					t.Errorf("lock: %v", err)
					return
				}
				if held.Add(1) != 1 {
					overlap.Store(true)
				}
				time.Sleep(100 * time.Microsecond)
				held.Add(-1)
				// Periodically unlink the lock file at the end of the critical section,
				// matching Remove/Rename which unlink .<id>.lock right before unlock.
				if i%4 == 0 {
					_ = os.Remove(filepath.Join(root, "boxes", "."+id+".lock"))
				}
				unlock()
			}
		}()
	}

	// Also run concurrent Remove calls on the same box ID.
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 40 {
				_ = w.Remove(id)
				time.Sleep(200 * time.Microsecond)
			}
		}()
	}

	wg.Wait()
	if overlap.Load() {
		t.Fatal("mutual exclusion violated across concurrent lock/unlink")
	}
}

func TestForceStopNoSnapshotMarksFailed(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "boxes", "b1"), 0o755); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Root: root}
	b := &Box{
		ID:      "b1",
		State:   Running,
		PID:     0,
		Slot:    0,
		BaseMem: "/nonexistent/base.mem",
	}
	if err := w.save(b); err != nil {
		t.Fatal(err)
	}
	if err := w.ForceStop("b1"); err != nil {
		t.Fatalf("ForceStop: %v", err)
	}
	got, err := w.Get("b1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != Failed || got.Slot != 0 || got.PID != 0 || got.BaseMem != "" {
		t.Fatalf("after ForceStop: %+v, want state=failed slot=0 pid=0 base_mem=''", got)
	}
}

// TestSnapshotGenClearsBaseMemOnPostSnapshotFailure verifies that if snapshotGen
// fails after Firecracker creates a diff snapshot (resetting its dirty-page bitmap),
// b.BaseMem is cleared and persisted so the next snapshot requests a Full snapshot.
// So is b.Fresh, which lets the first snapshot after a boot be a diff (HUTCH-351).
// The record must say so before Firecracker is asked, so a hutchd killed at any
// later point leaves it that way (HUTCH-325).
func TestSnapshotGenClearsBaseMemOnPostSnapshotFailure(t *testing.T) {
	t.Run("restored", func(t *testing.T) {
		// A missing base makes cloning it fail after m.snapshot succeeds.
		testFailedSnapshot(t, Box{BaseMem: "/nonexistent/base.mem"})
	})
	// Here it's cloning the disk, which isn't there either.
	t.Run("freshly booted", func(t *testing.T) { testFailedSnapshot(t, Box{Fresh: true}) })
}

func testFailedSnapshot(t *testing.T, start Box) {
	t.Helper()
	root, err := os.MkdirTemp("", "hw-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	const id = "snap-box"
	if err := os.MkdirAll(filepath.Join(root, "boxes", id), 0o755); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Root: root}
	jail := w.jailRoot(id)
	if err := os.MkdirAll(filepath.Join(jail, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(jail, jailSnap), 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var snapTypes []string
	var resumed int

	sock := filepath.Join(jail, jailAPI)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srv := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/vm":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["state"] == "Resumed" {
				resumed++
			}
			rw.WriteHeader(http.StatusNoContent)
		case "/snapshot/create":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			snapTypes = append(snapTypes, body["snapshot_type"])
			if saved, err := w.Get(id); err != nil || saved.BaseMem != "" || saved.Fresh {
				t.Errorf("asked for a snapshot with the record at %+v, %v; want no base_mem and not fresh", saved, err)
			}
			_ = os.WriteFile(filepath.Join(jail, jailSnap, "vmstate"), []byte("state"), 0o644)
			_ = os.WriteFile(filepath.Join(jail, jailSnap, "mem"), []byte("mem"), 0o644)
			rw.WriteHeader(http.StatusNoContent)
		default:
			rw.WriteHeader(http.StatusNotFound)
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()

	b := &start
	b.ID, b.State = id, Running
	if err := w.save(b); err != nil {
		t.Fatal(err)
	}

	m := w.running(b)
	ctx := context.Background()
	if err := w.snapshotGen(ctx, b, m); err == nil {
		t.Fatal("expected snapshotGen to fail on a missing file")
	}
	if b.BaseMem != "" || b.Fresh {
		t.Fatalf("b.BaseMem = %q, b.Fresh = %v, want neither", b.BaseMem, b.Fresh)
	}
	saved, err := w.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if saved.BaseMem != "" || saved.Fresh {
		t.Fatalf("saved box.json BaseMem = %q, Fresh = %v, want neither", saved.BaseMem, saved.Fresh)
	}

	// Next m.snapshot must request a Full snapshot because neither is set now.
	if _, _, err := m.snapshot(ctx); err != nil {
		t.Fatalf("second m.snapshot: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if resumed != 1 {
		t.Fatalf("resumed = %d, want 1", resumed)
	}
	if len(snapTypes) != 2 || snapTypes[0] != "Diff" || snapTypes[1] != "Full" {
		t.Fatalf("snapshot_types = %v, want [Diff Full]", snapTypes)
	}
}

// A box that went to sleep since it was listed is as saved as one can be, and a
// sleep of it is done (HUTCH-346). What needs it running says it sleeps.
func TestSavingAnAsleepBoxSucceeds(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(w.Root, "boxes", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.save(&Box{ID: "b", State: Asleep, Generation: 3}); err != nil {
		t.Fatal(err)
	}
	for _, save := range []func(context.Context, string) (*Box, error){w.Checkpoint, w.Sleep} {
		if b, err := save(t.Context(), "b"); err != nil || b.State != Asleep || b.Generation != 3 {
			t.Fatalf("saving an asleep box = %+v, %v", b, err)
		}
	}
	_, err := w.DialPort(t.Context(), "b", 80)
	var nr NotRunningError
	if !errors.As(err, &nr) || rpc.KindOf(err) != rpc.Conflict || err.Error() != `box "b" is asleep` {
		t.Fatalf("dialling a port of an asleep box = %v", err)
	}
}

// A running box forks from its newest checkpoint generation, disk and memory,
// and keeps running (HUTCH-150). An environment box's fork also takes its stored
// chunks as the reference for its first upload.
func TestForkCopiesRunningBoxCheckpoint(t *testing.T) {
	for _, gvisor := range []bool{false, true} {
		for _, environment := range []bool{false, true} {
			name := map[bool]string{false: "firecracker", true: "gvisor"}[gvisor] + map[bool]string{false: "", true: "/environment"}[environment]
			t.Run(name, func(t *testing.T) {
				w := &Worker{Root: t.TempDir(), vendor: "amd"}
				bin := filepath.Join(w.Root, "firecracker", "v1.17.0", "firecracker")
				files := []string{"rootfs.ext4", "mem", "vmstate"}
				base := []string{"base.mem", "base.vmstate"}
				if gvisor {
					w.GVisor = "fixture"
					bin = filepath.Join(w.Root, "gvisor", "fixture", "runsc")
					files = append([]string{"rootfs.ext4"}, checkpointFiles...)
					base = []string{"base/checkpoint.img", "base/pages.img", "base/pages_meta.img"}
				} else {
					w.FCVersion = "v1.17.0"
				}
				gen := w.genDir("src", 2)
				for _, dir := range []string{filepath.Dir(bin), gen, w.refDir("src"), w.boxDir("fork")} {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(bin, nil, 0o755); err != nil {
					t.Fatal(err)
				}
				for _, f := range append(files, filepath.Join(w.refDir("src"), "manifest.json")) {
					if !filepath.IsAbs(f) {
						f = filepath.Join(gen, f)
					}
					if err := os.WriteFile(f, nil, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := clone(filepath.Join(gen, "rootfs.ext4"), filepath.Join(w.Root, "probe")); err != nil {
					t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs): %v", err)
				}
				src := &Box{ID: "src", State: Running, Generation: 2, Class: w.Class(), GVisor: w.GVisor}
				if environment {
					src.Store, src.Uploaded = &Store{Environment: "p1", Prefix: "p1/boxes/b-src"}, 2
				}
				if err := w.save(src); err != nil {
					t.Fatal(err)
				}
				if _, err := w.copyFromSnapshot("src", "fork", src.Store, func(*Box) bool { return true }); err != nil {
					t.Fatalf("fork of a running box: %v", err)
				}
				want := append(base, "rootfs.ext4")
				if environment {
					want = append(want, "ref/manifest.json")
				}
				for _, f := range want {
					if _, err := os.Stat(filepath.Join(w.boxDir("fork"), f)); err != nil {
						t.Errorf("fork lacks %s: %v", f, err)
					}
				}
				if got, err := w.load("src"); err != nil || got.State != Running || got.Generation != 2 {
					t.Fatalf("source after fork = %+v, %v; want running at generation 2", got, err)
				}
			})
		}
	}
}

// A cold start's disk gets the machine's hutch-guest in place of its own, as an
// executable owned by root, whether or not the disk had one (HUTCH-201).
func TestInstallGuest(t *testing.T) {
	for _, tool := range []string{"mkfs.ext4", "e2fsck", "debugfs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs e2fsprogs: %v", err)
		}
	}
	for _, had := range []bool{true, false} {
		t.Run(map[bool]string{true: "replaced", false: "added"}[had], func(t *testing.T) {
			w := &Worker{Root: t.TempDir()}
			tree := filepath.Join(w.Root, "tree", "usr", "local", "bin")
			if err := os.MkdirAll(tree, 0o755); err != nil {
				t.Fatal(err)
			}
			if had {
				if err := os.WriteFile(filepath.Join(tree, "hutch-guest"), []byte("old guest"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			disk := filepath.Join(w.Root, "rootfs.ext4")
			if out, err := exec.Command("mkfs.ext4", "-q", "-d", filepath.Join(w.Root, "tree"), disk, "16M").CombinedOutput(); err != nil {
				t.Fatalf("mkfs.ext4: %v: %s", err, out)
			}
			if err := w.installGuest(disk); err != nil {
				t.Fatalf("no layer: %v, want the disk left alone", err)
			}
			guest := make([]byte, 200<<10)
			for i := range guest {
				guest[i] = byte(i * 7)
			}
			if err := os.MkdirAll(filepath.Join(w.Root, "layer"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(w.Root, "layer", "hutch-guest"), guest, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := w.installGuest(disk); err != nil {
				t.Fatal(err)
			}
			got, err := exec.Command("debugfs", "-R", "cat "+guestPath, disk).Output()
			if err != nil || string(got) != string(guest) {
				t.Fatalf("disk's hutch-guest is %d bytes (%v), want the layer's %d", len(got), err, len(guest))
			}
			stat, _ := exec.Command("debugfs", "-R", "stat "+guestPath, disk).Output()
			if !strings.Contains(string(stat), "Mode:  0755") || !strings.Contains(string(stat), "User:     0   Group:     0") {
				t.Fatalf("disk's hutch-guest isn't root's and executable:\n%s", stat)
			}
			if out, err := exec.Command("e2fsck", "-fn", disk).CombinedOutput(); err != nil {
				t.Fatalf("disk not clean after the write: %v: %s", err, out)
			}
		})
	}
}

// guestRuntime counts how a fork starts.
type guestRuntime struct {
	boxRuntime
	w             *Worker
	colds, warms  int
	linkedBaseMem bool
}

func (r *guestRuntime) linkBase(b *Box, _, _ string) error {
	r.linkedBaseMem = true
	b.BaseMem = "base.mem"
	return nil
}
func (r *guestRuntime) startFork(context.Context, *Box) error { r.warms++; return nil }
func (r *guestRuntime) coldStart(_ context.Context, b *Box) error {
	r.colds++
	b.GuestProto = guestproto.Version // what the machine's guest says at its start
	return nil
}

// A fork of a template version whose snapshot holds an older guest protocol,
// or one not recorded, cold boots with the machine's guest; a current one, or
// any fork the server didn't mark, restores its memory (HUTCH-201).
func TestForkFreshGuest(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fresh     bool
		proto     int
		cold      bool
		wantProto int
		diskOnly  bool
	}{
		{"stale version", true, guestproto.Version - 1, true, guestproto.Version, false},
		{"unrecorded version", true, 0, true, guestproto.Version, false},
		{"current version", true, guestproto.Version, false, guestproto.Version, false},
		{"user box", false, 0, false, 0, false},
		// Woken from an archive, and not saved since.
		{"disk-only snapshot", false, guestproto.Version, true, guestproto.Version, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &Worker{Root: t.TempDir(), FCVersion: "v1.17.0", vendor: "amd"}
			gen, bin := w.genDir("src", 1), w.fcBin("", "firecracker")
			files := map[string]string{filepath.Join(gen, "rootfs.ext4"): "disk", bin: ""}
			if !tc.diskOnly {
				files[filepath.Join(gen, "mem")] = "memory"
			}
			for f, data := range files {
				if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f, []byte(data), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := clone(filepath.Join(gen, "rootfs.ext4"), filepath.Join(w.Root, "probe")); err != nil {
				t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs): %v", err)
			}
			if err := w.save(&Box{ID: "src", State: Asleep, Generation: 1, FCVersion: w.FCVersion, Class: w.Class(), GuestProto: tc.proto}); err != nil {
				t.Fatal(err)
			}
			rt := &guestRuntime{w: w}
			w.fake = rt
			b, err := w.Fork(t.Context(), "src", "fork", Idle{}, nil, nil, tc.fresh, false)
			if err != nil {
				t.Fatal(err)
			}
			if cold := rt.colds == 1 && rt.warms == 0; cold != tc.cold || rt.colds+rt.warms != 1 {
				t.Fatalf("colds %d, warms %d; want cold = %v", rt.colds, rt.warms, tc.cold)
			}
			if rt.linkedBaseMem == tc.cold || (b.BaseMem == "") != tc.cold {
				t.Fatalf("linked memory %v, base %q; a cold fork takes only the disk", rt.linkedBaseMem, b.BaseMem)
			}
			if b.GuestProto != tc.wantProto {
				t.Fatalf("fork's guest protocol = %d, want %d", b.GuestProto, tc.wantProto)
			}
			// The server refreshes the version on it (HUTCH-202).
			if stale := tc.cold && !tc.diskOnly; b.StaleGuest != stale {
				t.Fatalf("fork's StaleGuest = %v, want %v", b.StaleGuest, stale)
			}
		})
	}
}

// The guest protocol a box's guest gives at its start is kept on the box, so
// its snapshot, and every fork and rename of it, carries it (HUTCH-201).
func TestGuestRestoreRecordsProtocol(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	if err := os.MkdirAll(w.jailRoot("b"), 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", w.vsockPath("b"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			guestproto.ReadLine(conn)
			io.WriteString(conn, "OK 1\n")
			var req guestproto.Request
			if wire.Read(conn, &req) == nil {
				resp := guestproto.Response{Type: guestproto.RespOK}
				if req.Type == guestproto.TypeHello {
					resp = guestproto.Response{Type: guestproto.RespHello, Version: 3}
				}
				wire.Write(conn, resp)
			}
			conn.Close()
		}
	}()
	b := &Box{ID: "b", GuestProto: 9}
	if err := w.guestRestore(t.Context(), b, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if b.GuestProto != 3 {
		t.Fatalf("guest protocol = %d, want the guest's 3", b.GuestProto)
	}
}

func TestRestoreGuestTimeout(t *testing.T) {
	if restoreGuestTimeout < 30*time.Second {
		t.Fatalf("restoreGuestTimeout = %v, want at least 30s for cold-cache restores on 4 GB hosts (HUTCH-213)", restoreGuestTimeout)
	}
}

type failedSave struct{ boxRuntime }

func (failedSave) owns(b *Box) bool                  { return processAlive(b.PID) }
func (failedSave) paused(context.Context, *Box) bool { return false }

func (failedSave) snapshot(context.Context, *Box, bool) error {
	return errors.New("checkpoint failed")
}

// A save that fails says when the box goes back to, only if the box died with it
// (HUTCH-345).
func TestFailedSaveSaysWhatItCost(t *testing.T) {
	w := &Worker{Root: t.TempDir(), fake: failedSave{}}
	if err := os.MkdirAll(w.boxDir("b"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := &Box{ID: "b", State: Running, PID: os.Getpid(), Generation: 1, Checkpointed: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	if err := w.save(b); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Sleep(t.Context(), "b"); err == nil || err.Error() != "checkpoint failed" {
		t.Fatalf("Sleep of a box still alive = %v", err)
	}
	b.PID = 0
	if err := w.save(b); err != nil {
		t.Fatal(err)
	}
	for name, save := range map[string]func(context.Context, string) (*Box, error){"Sleep": w.Sleep, "Checkpoint": w.Checkpoint} {
		if _, err := save(t.Context(), "b"); err == nil || !strings.Contains(err.Error(), "snapshot of 2026-01-02T03:04:05Z") {
			t.Fatalf("%s of a box that died = %v", name, err)
		}
	}
}

// Every name a box may have leaves its jail's sockets dialable.
func TestJailPathsFitASocket(t *testing.T) {
	w := &Worker{Root: "/var/lib/hutch"}
	long := strings.Repeat("a", 62)
	for _, id := range []string{long + "a", long + "b", "short"} {
		for _, p := range []string{w.vsockPath(id), w.jailAPIPath(id)} {
			if len(p) > 107 {
				t.Errorf("%d bytes: %s", len(p), p)
			}
		}
	}
	if JailID(long+"a") == JailID(long+"b") || JailID("short") != "short" || names.Valid(JailID(long+"a")) {
		t.Errorf("jail ids: %s %s", JailID(long+"a"), JailID(long+"b"))
	}
}

// A VM that died leaves how it ended and its last lines, not a guess (HUTCH-372).
func TestRollBackSaysHowTheVMDied(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(w.Root, "boxes", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	for _, how := range []string{"signal: bus error", ""} {
		if err := w.save(&Box{ID: "b", State: Running, PID: pid}); err != nil {
			t.Fatal(err)
		}
		want := "for an unknown reason"
		if how != "" {
			want = how
			w.exits.Store(pid, how)
		}
		if err := os.WriteFile(w.ConsolePath("b"), []byte("Kernel panic - not syncing\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		b, d, err := w.RecordDeath("b")
		if err != nil || b.State != Failed || d.How != want || d.OutOfMemory || !strings.Contains(d.Last, "console.log: Kernel panic") {
			t.Fatalf("%+v, %+v, %v; want %q", b, d, err, want)
		}
		if _, kept := w.exits.Load(pid); kept {
			t.Fatal("its exit is kept after the box was recorded")
		}
	}
}

// A box whose VM died keeps its files as they were, saved or not, and goes back to
// its snapshot only when its disk can't be used (HUTCH-415).
func TestDeadBoxKeepsItsDisk(t *testing.T) {
	for _, tool := range []string{"mkfs.ext4", "e2fsck", "debugfs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs e2fsprogs: %v", err)
		}
	}
	for _, c := range []struct {
		name    string
		saved   bool // it has snapshot 1
		ruined  bool
		state   State
		gen     int
		content string
	}{
		{name: "saved before", saved: true, state: Archived, gen: 2, content: "new"},
		{name: "never saved", state: Archived, gen: 1, content: "new"},
		{name: "disk ruined", saved: true, ruined: true, state: Asleep, gen: 1, content: "old"},
		{name: "disk ruined, never saved", ruined: true, state: Failed},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := &Worker{Root: t.TempDir()}
			disk := func(path, content string) {
				tree := t.TempDir()
				if err := os.WriteFile(filepath.Join(tree, "work"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if out, err := exec.Command("mkfs.ext4", "-q", "-d", tree, path, "4M").CombinedOutput(); err != nil {
					t.Fatalf("mkfs.ext4: %v: %s", err, out)
				}
			}
			live := filepath.Join(w.boxDir("b"), "rootfs.ext4")
			disk(live, "new")
			if err := clone(live, filepath.Join(w.Root, "probe")); err != nil {
				t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs): %v", err)
			}
			if c.ruined {
				if err := os.WriteFile(live, make([]byte, 4<<20), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			b := &Box{ID: "b", State: Running, BaseMem: "base.mem"}
			if c.saved {
				b.Generation = 1
				disk(filepath.Join(w.genDir("b", 1), "rootfs.ext4"), "old")
				if err := os.WriteFile(filepath.Join(w.genDir("b", 1), "mem"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.save(b); err != nil {
				t.Fatal(err)
			}
			b, d, err := w.RecordDeath("b")
			if err != nil || b.State != c.state || b.Generation != c.gen || b.BaseMem != "" || d.Kept == c.ruined {
				t.Fatalf("%+v, %+v, %v", b, d, err)
			}
			if c.state == Failed {
				return
			}
			got, err := exec.Command("debugfs", "-R", "cat work", filepath.Join(w.genDir("b", c.gen), "rootfs.ext4")).Output()
			if err != nil || string(got) != c.content {
				t.Fatalf("its files say %q (%v), want %q", got, err, c.content)
			}
			// Nothing older is dropped before the new one is on disk.
			if want := c.saved && !c.ruined; w.unsynced("b", c.gen) != !c.ruined || want && generations(w.snapshots("b"))[0] != 1 {
				t.Fatalf("snapshots %v, unsynced %v", generations(w.snapshots("b")), w.unsynced("b", c.gen))
			}
		})
	}
}
