//go:build linux

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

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
func TestSnapshotGenClearsBaseMemOnPostSnapshotFailure(t *testing.T) {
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
			_ = os.WriteFile(filepath.Join(jail, jailSnap, "vmstate"), []byte("state"), 0o644)
			_ = os.WriteFile(filepath.Join(jail, jailSnap, "mem"), []byte("mem"), 0o644)
			rw.WriteHeader(http.StatusNoContent)
		default:
			rw.WriteHeader(http.StatusNotFound)
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()

	b := &Box{
		ID:      id,
		State:   Running,
		BaseMem: filepath.Join(root, "missing-base.mem"), // triggers clone failure after m.snapshot succeeds
	}
	if err := w.save(b); err != nil {
		t.Fatal(err)
	}

	m := w.running(b)
	ctx := context.Background()
	if _, err := w.snapshotGen(ctx, b, m); err == nil {
		t.Fatal("expected snapshotGen to fail on missing BaseMem")
	}
	if b.BaseMem != "" {
		t.Fatalf("b.BaseMem = %q, want empty", b.BaseMem)
	}
	saved, err := w.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if saved.BaseMem != "" {
		t.Fatalf("saved box.json BaseMem = %q, want empty", saved.BaseMem)
	}

	// Next m.snapshot must request a Full snapshot because BaseMem is now empty.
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

// Checkpointing a box that went to sleep since it was listed says so with
// NotRunningError, which hutchd box checkpoint --running skips (MOU-147).
func TestCheckpointAsleepIsNotRunning(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(w.Root, "boxes", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.save(&Box{ID: "b", State: Asleep}); err != nil {
		t.Fatal(err)
	}
	_, err := w.Checkpoint(t.Context(), "b")
	var nr NotRunningError
	if !errors.As(err, &nr) || nr.ID != "b" || err.Error() != `box "b" is asleep` {
		t.Fatalf("Checkpoint of an asleep box = %v", err)
	}
}
