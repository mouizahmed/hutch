package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// movingFixture is box x, asleep on w-src with backup 3 in the bucket, and a
// destination w-dst whose restores wait to be released. calls lists what the
// two machines were asked, as "src:box.rm".
type movingFixture struct {
	t         *testing.T
	s         *Server
	mem       *bucket.Mem
	store     *api.Store
	mu        sync.Mutex
	calls     []string
	restoring chan struct{} // gets a value when a restore begins
	release   chan struct{} // closed to let restores finish
	moved     chan error
}

func newMovingFixture(t *testing.T) *movingFixture {
	t.Helper()
	s := newTestServer(t)
	f := &movingFixture{t: t, s: s, mem: bucket.NewMem(), restoring: make(chan struct{}, 1), release: make(chan struct{}), moved: make(chan error, 1)}
	s.vault.Store(&vault{bucket: f.mem})
	f.machine("src")
	f.machine("dst")
	f.store = storedBox(t, s, f.mem, "x", "w-src", 3)
	return f
}

// machine connects, or reconnects, the fake machine called name.
func (f *movingFixture) machine(name string) {
	s := f.s
	box := func(method string, state api.BoxState) rpc.Handler {
		return func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.RestoreParams
			json.Unmarshal(raw, &p)
			f.mu.Lock()
			f.calls = append(f.calls, name+":"+method)
			f.mu.Unlock()
			if method == api.BoxRestore {
				done := make(chan struct{})
				f.t.Cleanup(func() { <-done })
				defer close(done)
				f.restoring <- struct{}{}
				select {
				case <-f.release:
				case <-f.t.Context().Done():
					return nil, f.t.Context().Err()
				}
			}
			gen, uploaded := 3, 3
			if b, err := s.store.box(p.ID); err == nil {
				gen, uploaded = b.Generation, b.Uploaded
			}
			return api.Box{ID: p.ID, State: state, Generation: gen, Uploaded: uploaded, VCPUs: 2, MemMiB: 4096, Class: "intel", Created: time.Now()}, nil
		}
	}
	serveWorker(f.t, s, "w-"+name, api.Worker{Name: name, Class: "intel", CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxRm: box(api.BoxRm, ""), api.BoxRestore: box(api.BoxRestore, api.BoxAsleep),
		api.BoxWake: box(api.BoxWake, api.BoxRunning), api.BoxSleep: box(api.BoxSleep, api.BoxAsleep),
		api.BoxResize: box(api.BoxResize, api.BoxAsleep),
	})
}

// record records that x's restore from claimed happened.
func (f *movingFixture) record(claimed *api.Store) {
	f.t.Helper()
	in, _, err := f.s.store.intent(moveID(claimed))
	if err != nil {
		f.t.Fatal(err)
	}
	b, _ := f.s.store.box("x")
	b.Worker = "w-dst"
	f.s.live.end(in.id)
	if err := f.s.store.recordMove(in, b); err != nil {
		f.t.Fatal(err)
	}
}

// move starts moving x to dst.
func (f *movingFixture) move() {
	go func() {
		_, err := f.s.move(f.t.Context(), "x", moveOpts{to: "dst"}, io.Discard, io.Discard)
		f.moved <- err
	}()
}

// awaitingUpload starts a move of x whose newest backup isn't in the bucket.
func (f *movingFixture) awaitingUpload() {
	f.t.Helper()
	b, _ := f.s.store.box("x")
	b.Generation = 4
	if err := f.s.store.putBox(b); err != nil {
		f.t.Fatal(err)
	}
	f.move()
	eventually(f.t, "the move didn't start", func() bool {
		f.s.movesMu.Lock()
		defer f.s.movesMu.Unlock()
		return f.s.moves["x"] != nil && f.s.moves["x"].to == "dst"
	})
}

func (f *movingFixture) call(h rpc.Handler, params any) error {
	raw, _ := json.Marshal(params)
	_, err := h(f.t.Context(), raw, nil)
	return err
}

func (f *movingFixture) rm(p api.RmParams) error {
	_, err := f.s.boxRm(f.t.Context(), p)
	return err
}

func (f *movingFixture) asked(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == call {
			return true
		}
	}
	return false
}

// Until its restore begins, a wake, a sleep or a removal cancels a move, and
// the box stays where it was.
func TestCommandsCancelAWaitingMove(t *testing.T) {
	x := api.IDParams{ID: "x"}
	for name, test := range map[string]struct {
		run func(f *movingFixture) error
		why error
	}{
		"wake":   {func(f *movingFixture) error { return f.call(f.s.boxWake, x) }, errWoken},
		"sleep":  {func(f *movingFixture) error { return f.call(f.s.boxSleep, x) }, errSlept},
		"remove": {func(f *movingFixture) error { return f.rm(api.RmParams{ID: "x", Force: true}) }, errRemoved},
		"expiry": {func(f *movingFixture) error {
			if err := f.s.store.setBoxExpiry("x", time.Now().Add(-time.Second)); err != nil {
				return err
			}
			f.s.removeExpired(f.t.Context())
			return nil
		}, errRemoved},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMovingFixture(t)
			f.awaitingUpload()
			if err := test.run(f); err != nil {
				t.Fatal(err)
			}
			if err := <-f.moved; err == nil || !strings.Contains(err.Error(), "cancelled: "+test.why.Error()) {
				t.Fatalf("move: %v", err)
			}
			if f.asked("dst:"+api.BoxRestore) || claimRows(t, f.s) != 0 {
				t.Fatalf("a cancelled move reached the destination: %v", f.calls)
			}
			b, err := f.s.store.box("x")
			if errors.Is(test.why, errRemoved) {
				if rpc.KindOf(err) != rpc.NotFound || !f.asked("src:"+api.BoxRm) || hasManifest(t, f.mem, f.store, "", 3) {
					t.Fatalf("after removing: %+v, %v, %v", b, err, f.calls)
				}
				return
			}
			want := api.BoxAsleep
			if errors.Is(test.why, errWoken) {
				want = api.BoxRunning
			}
			if err != nil || b.Worker != "w-src" || b.State != want {
				t.Fatalf("the box: %+v, %v", b, err)
			}
		})
	}
}

// A move that has begun restoring runs to its end; what asked for the box then
// acts on it where it arrived.
func TestCommandsWaitForARestoringMove(t *testing.T) {
	x := api.IDParams{ID: "x"}
	for name, test := range map[string]struct {
		run   func(f *movingFixture) error
		check func(f *movingFixture, b api.Box, err error) bool
	}{
		"wake": {
			func(f *movingFixture) error { return f.call(f.s.boxWake, x) },
			func(f *movingFixture, b api.Box, _ error) bool {
				return b.Worker == "w-dst" && b.State == api.BoxRunning && !f.asked("src:"+api.BoxWake)
			},
		},
		"sleep": {
			func(f *movingFixture) error { return f.call(f.s.boxSleep, x) },
			func(f *movingFixture, b api.Box, _ error) bool {
				return b.Worker == "w-dst" && b.State == api.BoxAsleep && !f.asked("dst:"+api.BoxWake)
			},
		},
		"remove": {
			func(f *movingFixture) error { return f.rm(api.RmParams{ID: "x", Force: true}) },
			func(f *movingFixture, _ api.Box, err error) bool {
				objs, _ := f.mem.List(context.Background(), f.store.Prefix+"/")
				return rpc.KindOf(err) == rpc.NotFound && f.asked("dst:"+api.BoxRm) && f.asked("src:"+api.BoxRm) && len(objs) == 0
			},
		},
		"resize": {
			func(f *movingFixture) error {
				_, err := f.s.resize(f.t.Context(), api.ResizeParams{ID: "x", MemMiB: 8192}, io.Discard, io.Discard)
				return err
			},
			func(f *movingFixture, _ api.Box, _ error) bool {
				return f.asked("dst:"+api.BoxResize) && !f.asked("src:"+api.BoxResize)
			},
		},
		"drain": {
			func(f *movingFixture) error {
				return f.s.drain(f.t.Context(), api.Worker{ID: "w-src", Name: "src"}, nil)
			},
			func(f *movingFixture, b api.Box, _ error) bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				return b.Worker == "w-dst" && len(f.restoring) == 0
			},
		},
		"copy": {
			func(f *movingFixture) error {
				_, release, err := f.s.share(f.t.Context(), "x", io.Discard)
				if err == nil {
					release()
				}
				return err
			},
			func(_ *movingFixture, b api.Box, _ error) bool { return b.Worker == "w-dst" },
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMovingFixture(t)
			f.move()
			<-f.restoring
			done := make(chan error, 1)
			go func() { done <- test.run(f) }()
			select {
			case err := <-done:
				t.Fatalf("didn't wait for the move: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			if _, err := f.s.move(t.Context(), "x", moveOpts{to: "dst"}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "already moving to dst") {
				t.Fatalf("a second move: %v", err)
			}
			var said strings.Builder
			f.s.tellWaiting(t.Context(), "x", "being moved", &said)
			if !strings.Contains(said.String(), "moving to dst") {
				t.Fatalf("the caller is told %q", said.String())
			}
			close(f.release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if err := <-f.moved; err != nil {
				t.Fatal(err)
			}
			b, err := f.s.store.box("x")
			if !test.check(f, b, err) {
				t.Fatalf("after: %+v, %v, %v", b, err, f.calls)
			}
		})
	}
}

// What a hutchd stopped mid-move left is settled as machines reconnect: one
// copy stays, and never an older one over a box used since.
func TestInterruptedMoveLeavesOneCopy(t *testing.T) {
	copyOf := func(owner string, gen int) []api.Box {
		return []api.Box{{ID: "x", State: api.BoxAsleep, Owner: owner, Environment: "p", UID: "b-x", Generation: gen}}
	}
	removes := func(f *movingFixture, id string, boxes []api.Box) (kept []api.Box) {
		f.s.mu.Lock()
		w := f.s.workers[id]
		w.info.Boxes = boxes
		f.s.mu.Unlock()
		kept, _ = f.s.reconcile(f.t.Context(), w, boxes)
		return kept
	}
	claim := func(f *movingFixture) *api.Store {
		claimed, err := f.s.claim(f.t.Context(), "x", f.store, "", 3, "w-dst")
		if err != nil {
			f.t.Fatal(err)
		}
		f.s.live.end(moveID(claimed)) // the hutchd that made it stopped
		return claimed
	}

	// Cancelled like any move: the source's copy is never removed, not even
	// while a wake of it has yet to be recorded.
	for name, gen := range map[string]int{"dropped when the source was not used": 3, "dropped when the source was used": 4} {
		t.Run(name, func(t *testing.T) {
			f := newMovingFixture(t)
			claimed := claim(f)
			b, _ := f.s.store.box("x")
			b.Generation = gen
			if err := f.s.store.putBox(b); err != nil {
				t.Fatal(err)
			}
			if kept := removes(f, "w-dst", copyOf(claimed.Owner, 3)); len(kept) != 0 {
				t.Fatalf("kept %+v", kept)
			}
			if !f.asked("dst:"+api.BoxRm) || f.asked("src:"+api.BoxRm) || claimRows(t, f.s) != 0 {
				t.Fatalf("calls %v, %d claims", f.calls, claimRows(t, f.s))
			}
			f.s.finishRemovals(t.Context())
			if hasManifest(t, f.mem, f.store, claimed.Owner, 3) {
				t.Fatal("the dropped copy's backup stayed")
			}
		})
	}
	// With the source lost, the destination's copy is the box; the source's goes
	// if that machine comes back, under the new ID it is added with.
	t.Run("kept when the source is lost", func(t *testing.T) {
		f := newMovingFixture(t)
		claimed := claim(f)
		if err := f.s.store.setWorkerGone("w-src"); err != nil {
			t.Fatal(err)
		}
		f.s.mu.Lock()
		again := f.s.workers["w-src"]
		delete(f.s.workers, "w-src")
		f.s.mu.Unlock()
		if kept := removes(f, "w-dst", copyOf(claimed.Owner, 3)); len(kept) != 1 || f.asked("dst:"+api.BoxRm) {
			t.Fatalf("kept %+v, %v", kept, f.calls)
		}
		b, _ := f.s.store.box("x")
		b.Worker, b.Owner = "w-dst", claimed.Owner
		if err := f.s.store.putBox(b); err != nil {
			t.Fatal(err)
		}
		if err := f.s.store.setOwner("x", claimed.Owner); err != nil {
			t.Fatal(err)
		}
		again.id = "w-again"
		if kept, _ := f.s.reconcile(t.Context(), again, copyOf("", 3)); len(kept) != 0 || !f.asked("src:"+api.BoxRm) {
			t.Fatalf("the old copy came back: kept %+v, %v", kept, f.calls)
		}
	})
	t.Run("old copy removed after a recorded move", func(t *testing.T) {
		f := newMovingFixture(t)
		claimed := claim(f)
		f.record(claimed)
		if kept := removes(f, "w-src", copyOf("", 3)); len(kept) != 0 || !f.asked("src:"+api.BoxRm) {
			t.Fatalf("kept %+v, %v", kept, f.calls)
		}
	})
	t.Run("a recorded move's copy is the box while its mover still runs", func(t *testing.T) {
		f := newMovingFixture(t)
		claimed := claim(f)
		f.record(claimed)
		f.s.live.begin(t.Context(), moveID(claimed), "", "")
		if kept := removes(f, "w-dst", copyOf(claimed.Owner, 3)); len(kept) != 1 || f.asked("dst:"+api.BoxRm) {
			t.Fatalf("kept %+v, %v", kept, f.calls)
		}
	})
	t.Run("an old claim leaves a newer move's copy alone", func(t *testing.T) {
		f := newMovingFixture(t)
		claimed := claim(f)
		_, unlock, _ := f.s.tryHold(t.Context(), "x", holdOpen, "being moved") // the newer move
		removes(f, "w-dst", nil)
		w, err := f.s.worker("w-dst")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { f.s.settleLater(t.Context(), w); close(done) }()
		time.Sleep(50 * time.Millisecond)
		b, _ := f.s.store.box("x")
		b.Worker = "w-dst"
		if err := f.s.store.putBox(b); err != nil {
			t.Fatal(err)
		}
		unlock()
		<-done
		if f.asked("dst:"+api.BoxRm) || claimRows(t, f.s) != 0 || hasManifest(t, f.mem, f.store, claimed.Owner, 3) {
			t.Fatalf("calls %v, %d claims", f.calls, claimRows(t, f.s))
		}
	})
	t.Run("a move that ended while its settling waited is left alone", func(t *testing.T) {
		f := newMovingFixture(t)
		claimed := claim(f)
		in := intentsLeft(t, f.s)[0]
		w, err := f.s.worker("w-dst")
		if err != nil {
			t.Fatal(err)
		}
		f.record(claimed)
		b, _ := f.s.store.box("x")
		b.Worker = "w-src" // and moved on
		if err := errors.Join(f.s.store.putBox(b), f.s.store.setOwner("x", "9.9")); err != nil {
			t.Fatal(err)
		}
		if !f.s.settleMove(t.Context(), in, w, copyOf(claimed.Owner, 4), true) {
			t.Fatal("it isn't settled")
		}
		if b, _ := f.s.store.box("x"); b.Worker != "w-src" || b.Owner != "9.9" {
			t.Fatalf("an old move took the box back: %+v", b)
		}
	})
	t.Run("removal takes the destination's copy", func(t *testing.T) {
		f := newMovingFixture(t)
		claim(f)
		if err := f.rm(api.RmParams{ID: "x", Force: true}); err != nil {
			t.Fatal(err)
		}
		if !f.asked("dst:" + api.BoxRm) {
			t.Fatalf("calls %v", f.calls)
		}
	})
}

// The destination reconnecting while its restore is waited for leaves the copy to
// the move, which removes it over the new connection.
func TestDestinationReconnectsDuringRestore(t *testing.T) {
	for _, back := range []bool{true, false} {
		name := map[bool]string{true: "back before the move gives up", false: "back after it"}[back]
		t.Run(name, func(t *testing.T) {
			f := newMovingFixture(t)
			f.move()
			<-f.restoring
			f.s.mu.Lock()
			old := f.s.workers["w-dst"]
			f.s.mu.Unlock()
			claims, err := f.s.store.intents(intentMove)
			if err != nil || len(claims) != 1 {
				t.Fatalf("claims %+v, %v", claims, err)
			}
			copies := []api.Box{{ID: "x", State: api.BoxAsleep, Owner: claims[0].Owner, Environment: "p", UID: "b-x", Generation: 3}}
			if kept, _ := f.s.reconcile(t.Context(), old, copies); len(kept) != 0 || f.asked("dst:"+api.BoxRm) {
				t.Fatalf("reconcile took the copy from the move: kept %+v, %v", kept, f.calls)
			}
			if back {
				f.machine("dst")
			} else {
				f.s.mu.Lock()
				delete(f.s.workers, "w-dst")
				f.s.mu.Unlock()
			}
			old.sess.Close()
			if err := <-f.moved; err == nil || !strings.Contains(err.Error(), "still on src") {
				t.Fatalf("move: %v", err)
			}
			close(f.release)
			if !back {
				if left := intentsLeft(t, f.s); len(left) != 1 || left[0].kind != intentRemove || left[0].worker != "w-dst" {
					t.Fatalf("nothing is left to remove the copy: %+v", left)
				}
				f.machine("dst")
				w, err := f.s.worker("w-dst")
				if err != nil {
					t.Fatal(err)
				}
				f.s.reconcile(t.Context(), w, nil)
			}
			if b, _ := f.s.store.box("x"); b.Worker != "w-src" || !f.asked("dst:"+api.BoxRm) || f.asked("src:"+api.BoxRm) || claimRows(t, f.s) != 0 {
				t.Fatalf("box %+v, calls %v, %d claims", b, f.calls, claimRows(t, f.s))
			}
		})
	}
}

// A source that connects again while the move runs, or while it's recorded,
// still loses its old copy.
func TestSourceReconnectsDuringAMove(t *testing.T) {
	f := newMovingFixture(t)
	f.move()
	<-f.restoring
	old, err := f.s.worker("w-src")
	if err != nil {
		t.Fatal(err)
	}
	f.machine("src")
	old.sess.Close()
	close(f.release)
	if err := <-f.moved; err != nil {
		t.Fatal(err)
	}
	if left := intentsLeft(t, f.s); !f.asked("src:"+api.BoxRm) || len(left) != 0 {
		t.Fatalf("calls %v, intents %+v", f.calls, left)
	}

	// Recorded after the machine's list was settled, before it takes calls.
	f = newMovingFixture(t)
	claimed, err := f.s.claim(t.Context(), "x", f.store, "", 3, "w-dst")
	if err != nil {
		t.Fatal(err)
	}
	f.record(claimed)
	w, err := f.s.worker("w-src")
	if err != nil {
		t.Fatal(err)
	}
	w.reported = []api.Box{{ID: "x", State: api.BoxAsleep, Generation: 3}}
	f.s.settleLater(t.Context(), w)
	if left := intentsLeft(t, f.s); !f.asked("src:"+api.BoxRm) || len(left) != 0 {
		t.Fatalf("calls %v, intents %+v", f.calls, left)
	}
}

// A backup in the bucket with a box's number isn't the box's until its machine
// says it uploaded it: a machine put back to an earlier state counts from there.
func TestMoveWaitsForTheBoxsOwnBackup(t *testing.T) {
	f := newMovingFixture(t)
	for uploaded, want := range map[int]bool{2: false, 3: true} {
		b, err := f.s.store.box("x")
		if err != nil {
			t.Fatal(err)
		}
		b.Uploaded = uploaded
		if err := f.s.store.putBox(b); err != nil {
			t.Fatal(err)
		}
		if got := f.s.stored(t.Context(), "x", f.store, 3); got != want {
			t.Errorf("uploaded %d: backup 3 stored = %v, want %v", uploaded, got, want)
		}
	}
}

// A source that lost the save in a power cut never uploads it.
func TestMoveOfASaveThatWasLost(t *testing.T) {
	d, _, _ := two(t)
	x, err := d.s.store.box("x")
	d.must(err)
	x.Generation = 2 // saved for the move
	d.must(d.s.store.putBox(x))
	done := background(func() error {
		return d.s.waitStored(t.Context(), "x", d.at, 2, 30*time.Minute)
	})
	x.Generation = 1 // its machine is back, without it
	d.must(d.s.store.putBox(x))
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("still waits for generation 2, 10s after its machine said it has generation 1")
	}
}
