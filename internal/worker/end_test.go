//go:build linux

package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// hungRuntime is of boxes one of which doesn't answer: a call for it returns
// only once it has been called off and its VM killed.
type hungRuntime struct {
	stopped sync.Map // boxes
	boxRuntime
	w      *Worker
	stuck  string        // the IDs of the stuck boxes begin with it
	in     chan struct{} // the stuck call has begun
	killed chan struct{}
	once   sync.Once
}

func (r *hungRuntime) paused(context.Context, *Box) bool { return false }

func newHung(t *testing.T, state State, boxes ...string) (*Worker, *hungRuntime) {
	t.Helper()
	w := &Worker{Root: t.TempDir(), FCVersion: "v1", vendor: "intel"}
	bin := w.fcBin("", "firecracker")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	r := &hungRuntime{w: w, stuck: boxes[0], in: make(chan struct{}, 8), killed: make(chan struct{})}
	w.fake = r
	probe := filepath.Join(w.Root, "probe")
	if err := os.WriteFile(probe, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := clone(probe, probe+"-2"); err != nil {
		t.Skipf("needs a filesystem with reflink (run with TMPDIR on XFS or btrfs): %v", err)
	}
	for _, id := range boxes {
		b := &Box{ID: id, State: state, PID: 1, Generation: 1, Class: w.Class()}
		if state != Running {
			b.PID = 0
		}
		gen := w.genDir(id, 1)
		if err := os.MkdirAll(gen, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{filepath.Join(gen, "rootfs.ext4"), filepath.Join(gen, "mem"), filepath.Join(w.boxDir(id), "rootfs.ext4")} {
			if err := os.WriteFile(f, []byte("disk"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.save(b); err != nil {
			t.Fatal(err)
		}
	}
	return w, r
}

func (r *hungRuntime) hang(ctx context.Context, b *Box) error {
	if !strings.HasPrefix(b.ID, r.stuck) {
		return nil
	}
	r.in <- struct{}{}
	<-ctx.Done()
	<-r.killed
	return errors.New("the VM was killed")
}

func (r *hungRuntime) owns(b *Box) bool { _, gone := r.stopped.Load(b.ID); return !gone }
func (r *hungRuntime) stop(b *Box)      { r.stopped.Store(b.ID, true) }
func (r *hungRuntime) kill(b *Box) {
	if strings.HasPrefix(b.ID, r.stuck) {
		r.once.Do(func() { close(r.killed) })
	}
}
func (r *hungRuntime) wake(ctx context.Context, b *Box, _ string) error { return r.hang(ctx, b) }
func (r *hungRuntime) pause(ctx context.Context, b *Box) error          { return r.hang(ctx, b) }
func (r *hungRuntime) resume(ctx context.Context, b *Box)               { r.hang(ctx, b) }
func (r *hungRuntime) snapshot(ctx context.Context, b *Box, _ bool) error {
	if err := r.hang(ctx, b); err != nil {
		return err
	}
	b.Generation++
	gen := r.w.genDir(b.ID, b.Generation)
	if err := os.MkdirAll(gen, 0o755); err != nil {
		return err
	}
	for _, f := range []string{"rootfs.ext4", "mem"} {
		if err := os.WriteFile(filepath.Join(gen, f), []byte("saved"), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal(what + " waits for the VM")
	}
}

// Removing or force-stopping a box overtakes whatever hangs on its VM.
func TestEndOvertakesAHungOperation(t *testing.T) {
	drop := func(_ any, err error) { _ = err }
	for _, op := range []struct {
		name  string
		state State
		run   func(*Worker, context.Context)
	}{
		{"sleep", Running, func(w *Worker, ctx context.Context) { drop(w.Sleep(ctx, "a")) }},
		{"checkpoint", Running, func(w *Worker, ctx context.Context) { drop(w.Checkpoint(ctx, "a")) }},
		{"try checkpoint", Running, func(w *Worker, ctx context.Context) { drop(w.TryCheckpoint(ctx, "a")) }},
		{"wake", Asleep, func(w *Worker, ctx context.Context) { drop(w.Wake(ctx, "a")) }},
		{"pause for a full disk", Running, func(w *Worker, ctx context.Context) { drop(w.PauseForDisk(ctx, "a")) }},
		{"resume from a full disk", Running, func(w *Worker, ctx context.Context) {
			w.diskPaused.Store("a", true)
			drop(w.ResumeFromDisk(ctx, "a"))
		}},
		{"recovery", Running, func(w *Worker, ctx context.Context) { w.Recover(ctx) }},
	} {
		for _, end := range []struct {
			name string
			run  func(*Worker) error
		}{
			{"remove", func(w *Worker) error { return w.Remove("a") }},
			{"force-stop", func(w *Worker) error { return w.ForceStop("a") }},
		} {
			t.Run(op.name+"/"+end.name, func(t *testing.T) {
				wait := recoverWait
				recoverWait = 10 * time.Millisecond
				t.Cleanup(func() { recoverWait = wait })
				w, r := newHung(t, op.state, "a")
				returned := make(chan struct{})
				go func() { op.run(w, t.Context()); close(returned) }()
				<-r.in
				within(t, end.name, func() {
					if err := end.run(w); err != nil {
						t.Error(err)
					}
				})
				within(t, op.name, func() { <-returned })
				if end.name == "force-stop" {
					w.RecordDeath("a") // by the monitor, unless it slept meanwhile
				}
				b, err := w.Get("a")
				switch {
				case end.name == "remove":
					if err == nil {
						t.Fatalf("left %+v", b)
					}
				case err != nil:
					t.Fatal(err)
				case b.State != Asleep || b.Generation != 1:
					t.Fatalf("left %s at snapshot %d", b.State, b.Generation)
				}
			})
		}
	}
}

// While a box is being ended nothing new starts on its VM.
func TestNothingStartsOnABoxBeingEnded(t *testing.T) {
	w, _ := newHung(t, Running, "a")
	release, err := w.end("a")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.begin(t.Context(), "a"); err == nil {
		t.Fatal("an operation started on a box being ended")
	}
	release()
	gaveUp, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := w.begin(gaveUp, "a"); err == nil {
		t.Fatal("an operation started for a caller that gave up")
	}
	_, done, err := w.begin(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	done()
}

// A fence saves the healthy boxes beside one that doesn't answer, force-stops
// that one at the deadline, and says so.
func TestFenceWithHungBoxes(t *testing.T) {
	turn, wait := fenceTurn, fenceWait
	fenceTurn, fenceWait = 50*time.Millisecond, time.Second
	t.Cleanup(func() { fenceTurn, fenceWait = turn, wait })
	ids := []string{"hung1", "hung2", "hung3", "hung4", "hung5", "a", "b", "c", "d", "e"}
	w, r := newHung(t, Running, ids...)
	r.stuck = "hung"
	var err error
	within(t, "the fence", func() { err = w.Fence(t.Context()) })
	for _, id := range ids {
		hung := strings.HasPrefix(id, "hung")
		if hung {
			w.RecordDeath(id) // by the monitor, unless it slept meanwhile
		}
		b, gerr := w.Get(id)
		if gerr != nil {
			t.Fatal(gerr)
		}
		if want := map[bool]int{true: 1, false: 2}[hung]; b.State != Asleep || b.Generation != want {
			t.Errorf("%s: %s at snapshot %d", id, b.State, b.Generation)
		}
		if named := err != nil && strings.Contains(err.Error(), "box "+id+": sleep failed (force-stopped)"); named != hung {
			t.Errorf("%s: named in %v: %v", id, err, named)
		}
	}
}

// Boxes removed while an upgrade saves them all don't fail it.
func TestCheckpointAllSkipsABoxBeingRemoved(t *testing.T) {
	w, r := newHung(t, Running, "hung", "a", "b")
	saved := make(chan error, 1)
	go func() { saved <- w.CheckpointRunning(t.Context()) }()
	<-r.in
	if err := w.Remove("hung"); err != nil {
		t.Fatal(err)
	}
	within(t, "the save of the others", func() {
		if err := <-saved; err != nil {
			t.Error(err)
		}
	})
	for _, id := range []string{"a", "b"} {
		if b, err := w.Get(id); err != nil || b.Generation != 2 {
			t.Errorf("%s: %+v, %v", id, b, err)
		}
	}
}
