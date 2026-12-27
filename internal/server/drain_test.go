package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A box that can't move stops machine rm: the machine stays, with its boxes, and
// takes new ones again.
func TestRmStopsAtABoxThatCantMove(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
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
	defer right.Close()
	if err := s.store.ensureWorker("w-a", "a"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.workers["w-a"] = &workerConn{id: "w-a", sess: sess, info: api.Worker{Name: "a"}, environments: map[string]bool{}}
	s.mu.Unlock()
	if err := s.store.putBox(api.Box{ID: "tmpl", Worker: "w-a", State: "asleep", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("tmpl", boxMeta{environment: "p", kind: api.BoxTemplate}); err != nil {
		t.Fatal(err)
	}
	rm := func() error {
		p, _ := json.Marshal(api.IDParams{ID: "w-a"})
		_, err := s.workerRm(t.Context(), p, nil)
		return err
	}
	if err := rm(); err == nil || !strings.Contains(err.Error(), "template box") {
		t.Fatalf("rm with a template box on it: %v", err)
	}
	ws, err := s.store.workers()
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 1 || ws[0].Gone || ws[0].Draining {
		t.Fatalf("after a stopped drain: %+v", ws)
	}

	if err := s.store.deleteBox("tmpl", "test"); err != nil {
		t.Fatal(err)
	}
	if err := rm(); err != nil {
		t.Fatal(err)
	}
	if ws, _ = s.store.workers(); !ws[0].Gone {
		t.Fatal("an empty machine wasn't removed")
	}
}

// drained removes w1 while do runs on it, and says what became of box.
func drained(t *testing.T, d *deleting, w1, w2 *keeper, box string) {
	t.Helper()
	_, err := d.s.workerRm(t.Context(), mustJSON(api.MachineRmParams{ID: "w1"}), rpcOut())
	d.must(err)
	if b, err := d.s.store.box(box); err != nil || b.Worker != "w2" {
		t.Errorf("%s is %+v, %v", box, b, err)
	}
	if lost, _ := d.s.workerLost("w1"); !lost || len(w1.list()) != 0 {
		t.Errorf("w1 is removed: %v, with %+v", lost, w1.list())
	}
	whereIs(d, "x", "b-x", w1, w2)
}

// "machine rm" takes along what's made on the machine meanwhile, or was on its way.
func TestRmTakesWhatIsMadeMeanwhile(t *testing.T) {
	defer func(was time.Duration) { drainPoll = was }(drainPoll)
	drainPoll = 10 * time.Millisecond
	soon := func(reached, release chan struct{}) {
		<-reached
		time.AfterFunc(300*time.Millisecond, func() { close(release) })
	}
	t.Run("a copy", func(t *testing.T) {
		d, w1, w2 := two(t)
		storedAnywhere(t, d.s, d.down.Mem, "y", "w1", 1)
		y := onMachine("y", storageNS("", "b-y"), "b-y", "")
		y.Uploaded = 1
		w1.put("y", y)
		w2.onRestore = func(p api.RestoreParams) {
			if p.ID == "x" { // y waits its turn
				_, err := d.s.boxFork(context.Background(), mustJSON(api.ForkParams{Source: "y", ID: "copy", Credentials: []string{"*"}}), nil)
				if err != nil {
					t.Error(err)
				}
			}
		}
		drained(t, d, w1, w2, "copy")
	})
	t.Run("a create", func(t *testing.T) {
		d, w1, w2 := two(t)
		reached, release := make(chan struct{}), make(chan struct{})
		w1.onBoot = func() { close(reached); <-release }
		made := background(func() error {
			_, err := d.s.boxBoot(context.Background(), mustJSON(api.BootParams{ID: "new", Image: "img", Worker: "w1", VCPUs: 1, MemMiB: 1024, Credentials: []string{}}), rpcOut())
			return err
		})
		soon(reached, release)
		drained(t, d, w1, w2, "new")
		d.must(ends(t, made))
	})
	t.Run("a move", func(t *testing.T) {
		d, w1, w2 := two(t)
		storedAnywhere(t, d.s, d.down.Mem, "far", "w2", 1)
		w2.put("far", onMachine("far", storageNS("", "b-far"), "b-far", ""))
		reached, release := make(chan struct{}), make(chan struct{})
		w1.onRestore = func(api.RestoreParams) { close(reached); <-release }
		moved := background(func() error {
			_, err := d.s.move(context.Background(), "far", moveOpts{to: "w1"}, io.Discard, io.Discard)
			return err
		})
		soon(reached, release)
		drained(t, d, w1, w2, "far")
		d.must(ends(t, moved))
	})
	t.Run("one placed and not begun", func(t *testing.T) {
		d, _, _ := two(t)
		d.must(d.s.store.setWorkerGone("w1"))
		in := intent{id: "create y", kind: intentCreate, target: "y", worker: "w1"}
		if err := d.s.store.putCreate(in, true); rpc.KindOf(err) != rpc.Conflict {
			t.Fatalf("begun on a removed machine: %v", err)
		}
	})
}

// It says what it waits for, once.
func TestRmSaysWhatItWaitsFor(t *testing.T) {
	defer func(was time.Duration) { drainPoll = was }(drainPoll)
	drainPoll = 10 * time.Millisecond
	d, _, _ := two(t)
	d.must(d.s.store.putIntent(intent{id: "create y", kind: intentCreate, target: "y", worker: "w1", intentData: intentData{UID: "b-y"}}))
	var said bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := d.s.workerRm(ctx, mustJSON(api.MachineRmParams{ID: "w1"}), rpc.NewOutWriters(&said, &said)); err == nil {
		t.Fatal("removed")
	}
	if n := strings.Count(said.String(), "Waiting for y, whose create"); n != 1 {
		t.Fatalf("said %d times: %q", n, said.String())
	}
}

// A build that becomes a version during the drain is the only copy until it's uploaded.
func TestRmWaitsForAVersionPublishedMeanwhile(t *testing.T) {
	defer func(was time.Duration) { drainPoll = was }(drainPoll)
	drainPoll = 10 * time.Millisecond
	d, _, w2 := two(t)
	env := d.environment(nil)
	v := onMachine("app-v2", env, "b-v2", "")
	v.Worker = "w1"
	w2.onRestore = func(api.RestoreParams) {
		d.must(d.s.store.putBox(v), d.s.store.putMeta("app-v2", boxMeta{environment: env, kind: api.BoxVersion, uid: "b-v2"}))
	}
	done := background(func() error {
		_, err := d.s.workerRm(context.Background(), mustJSON(api.MachineRmParams{ID: "w1"}), rpcOut())
		return err
	})
	eventually(t, "x hasn't moved", func() bool { b, err := d.s.store.box("x"); return err == nil && b.Worker == "w2" })
	time.Sleep(200 * time.Millisecond)
	waits(t, done)
	v.Uploaded = 1
	d.snapshot(d.s.versionStore(env, "b-v2"))
	d.must(d.s.store.putBox(v), ends(t, done))
}
