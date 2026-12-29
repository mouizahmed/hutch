package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Each machine is placed by its own machine config, in placement.order, and a
// box asked for on a full machine waits for it rather than going elsewhere.
func TestPlaceAcrossMachines(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	// A removed machine named like a current one.
	if err := s.store.ensureWorker("w-gone", "third"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setWorkerGone("w-gone"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		id, name string
		memMiB   int
	}{{"w-big", "big", 20480}, {"w-small", "small", 16384}, {"w-third", "third", 16384}} {
		info := api.Worker{Name: m.name, Class: "intel", CPUs: 8, MemMiB: m.memMiB}
		if err := s.store.ensureWorker(m.id, m.name); err != nil {
			t.Fatal(err)
		}
		if err := s.store.workerSeen(m.id, info); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		s.workers[m.id] = &workerConn{id: m.id, info: info, environments: map[string]bool{}}
		s.mu.Unlock()
	}
	// third has a box awake, so it's the fullest that fits.
	if err := s.store.putBox(api.Box{ID: "busy", Worker: "w-third", State: "running", VCPUs: 2, MemMiB: 4096, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	set := func(on, content string) {
		t.Helper()
		name := "machine"
		if on != "" {
			name = machineDoc(on)
		}
		d, err := s.store.config(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.store.putConfig(name, d.Version, content); err != nil {
			t.Fatal(err)
		}
	}
	box := need{memMiB: 4096, vcpus: 2, class: "intel"}
	placed := func(requested string) (string, error) {
		t.Helper()
		w, release, err := s.place(box, requested)
		if err != nil {
			return "", err
		}
		release()
		return w.info.Name, nil
	}
	expect := func(want string) {
		t.Helper()
		if got, err := placed(""); err != nil || got != want {
			t.Fatalf("placed on %q (%v), want %s", got, err, want)
		}
	}

	expect("third")
	set("", "placement.order = \"spread\"\n")
	expect("big")
	// big's own margin leaves it less free than small.
	set("w-big", "machine.memory_margin = \"30%\"\n")
	expect("small")
	set("", "")
	// third's own cap takes it out, leaving big the fullest.
	set("w-third", "machine.max_boxes = 1\n")
	expect("big")

	_, err = placed("third")
	if !errors.Is(err, errNoRoom) || !strings.Contains(err.Error(), "machine.max_boxes (1) reached") {
		t.Fatalf("on a full machine by name: %v, want no room there (so it queues)", err)
	}
	third := s.workers["w-third"]
	s.mu.Lock()
	delete(s.workers, "w-third")
	s.mu.Unlock()
	if _, err := placed("third"); err == nil || errors.Is(err, errNoRoom) || !strings.Contains(err.Error(), "machine third is offline") {
		t.Fatalf("on an offline machine: %v", err)
	}

	// A box moving asleep needs a machine big enough, not room among awake boxes:
	// third is at its cap and big is too full of awake boxes for it awake.
	if err := s.store.putBox(api.Box{ID: "hog", Worker: "w-big", State: "running", VCPUs: 2, MemMiB: 12288, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.workers["w-third"] = third
	s.mu.Unlock()
	big := need{memMiB: 8192, vcpus: 2, class: "intel", avoid: "w-small"}
	if _, _, err := s.place(big, ""); !errors.Is(err, errNoRoom) {
		t.Fatalf("awake, an 8 GB box placed: %v", err)
	}
	big.asleep = true
	w, release, err := s.place(big, "third")
	if err != nil {
		t.Fatalf("asleep, on a machine at max_boxes: %v", err)
	}
	if s.placing["w-third"] != 0 || s.starting != 0 {
		t.Fatal("a box moving asleep counted as starting")
	}
	release()
	big.memMiB = 20480
	if _, _, err := s.place(big, ""); !errors.Is(err, errNoRoom) {
		t.Fatalf("asleep, a box bigger than every machine placed on %v", w.info.Name)
	}

	// A machine being removed takes nothing, even asked for by name.
	// hutch machine drain does the same, shows in the list, and undrain reverses it.
	if err := s.store.setDraining("w-big", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.place(need{memMiB: 1024, vcpus: 1, class: "intel"}, "big"); err == nil || !strings.Contains(err.Error(), "being removed") {
		t.Fatalf("on a machine being removed: %v", err)
	}
	if res, err := s.workerList(); err != nil {
		t.Fatal(err)
	} else if i := slices.IndexFunc(res, func(w api.Worker) bool { return w.ID == "w-big" }); i < 0 || !res[i].Draining {
		t.Fatalf("a draining machine isn't marked in the list: %+v", res)
	}
	if err := s.store.setDraining("w-big", false); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setDraining("w-nope", true); err == nil {
		t.Fatal("drained a machine that doesn't exist")
	}

	// A wake already admitted against limits.awake_boxes isn't counted again.
	set("", "limits.awake_boxes = 3\n")
	s.starting = 1 // the wake's own admission
	if _, _, err := s.place(need{memMiB: 1024, vcpus: 1, class: "intel"}, ""); err == nil {
		t.Fatal("placed past limits.awake_boxes")
	}
	_, release, err = s.place(need{memMiB: 1024, vcpus: 1, class: "intel", admitted: true}, "")
	if err != nil || s.starting != 1 {
		t.Fatalf("an admitted wake: %v, starting %d", err, s.starting)
	}
	release()
	s.starting = 0
	set("", "")

	// A machine that coordinates only takes nothing, even asked for by name.
	set("w-small", "machine.run_boxes = false\n")
	if _, _, err := s.place(need{memMiB: 1024, vcpus: 1, class: "intel"}, "small"); err == nil || !strings.Contains(err.Error(), "doesn't run boxes") {
		t.Fatalf("on a machine that doesn't run boxes: %v", err)
	}
	if w, release, err := s.place(need{memMiB: 1024, vcpus: 1, class: "intel"}, ""); err != nil || w.id == "w-small" {
		t.Fatalf("placed on %v (%v) with small not running boxes", w, err)
	} else {
		release()
	}

	if _, _, err := s.configPut(context.Background(), api.ConfigPutParams{Name: "machine", On: "small", BaseVersion: 1, Content: "machine.memory_margin = \"40%\"\nplacement.order = \"spread\"\n"}); err == nil || !strings.Contains(err.Error(), "placement.order is the same on every machine") {
		t.Fatalf("a fleet-wide key set on one machine: %v", err)
	}
}

// Settings are parsed once per change, not on every placement, and a change is
// seen at once.
func TestSettingsCached(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.settingsOn("w-a")
	if b, _ := s.settingsOn("w-a"); a != b {
		t.Fatal("settings parsed again with nothing changed")
	}
	d, _ := s.store.config(machineDoc("w-a"))
	if _, _, err := s.store.putConfig(machineDoc("w-a"), d.Version, "machine.max_boxes = 3\n"); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.settingsOn("w-a"); c.Int("machine.max_boxes") != 3 {
		t.Fatal("a config change wasn't seen")
	}
}

// A machine set up with --no-boxes marks itself coordinate-only in its own
// machine config, once, keeping what else is set there.
func TestRunNoBoxes(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	d, _ := s.store.config(machineDoc("w-lead"))
	if _, _, err := s.store.putConfig(machineDoc("w-lead"), d.Version, "machine.max_boxes = 2\n"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.runNoBoxes("w-lead"); err != nil {
			t.Fatal(err)
		}
	}
	c, _ := s.settingsOn("w-lead")
	if c.Bool("machine.run_boxes") || c.Int("machine.max_boxes") != 2 {
		t.Fatalf("run_boxes %v, max_boxes %d", c.Bool("machine.run_boxes"), c.Int("machine.max_boxes"))
	}
	if d, _ := s.store.config(machineDoc("w-lead")); d.Version != 2 {
		t.Fatalf("written %d times, want once", d.Version-1)
	}
	// With no machine that runs boxes, a box says to add one.
	if err := s.store.ensureWorker("w-lead", "lead"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.workerSeen("w-lead", api.Worker{Name: "lead", CPUs: 2, MemMiB: 2048}); err != nil {
		t.Fatal(err)
	}
	if err := s.checkFits(need{memMiB: 1024, vcpus: 1}, ""); err == nil || !strings.Contains(err.Error(), "hutch machine add") {
		t.Fatalf("a box with no machine that runs boxes: %v", err)
	}
}

// A machine set up with --no-boxes says so when it connects, whether it leads
// or is a worker, and the lead keeps boxes off it.
func TestNoBoxesFromHello(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	left, right := net.Pipe()
	go func() {
		sess, err := yamux.Server(right, yamux.DefaultConfig())
		if err != nil {
			return
		}
		ok := func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil }
		rpc.Serve(ctx, sess, rpc.Mux{
			api.WorkerHello: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
				return api.Worker{Name: "coord", Link: api.LinkProtocol, NoBoxes: true}, nil
			},
			api.WorkerSettings: ok, api.WorkerKeys: ok,
		}, nil)
	}()
	go s.AttachWorker(ctx, "w-coord", "coord", left)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if c, err := s.settingsOn("w-coord"); err == nil && !c.Bool("machine.run_boxes") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("machine.run_boxes wasn't set false for a machine with no box runtime")
		}
	}
}

// A pinned size is checked against that machine, even when the fleet has room.
// Reservations and disk pressure don't reduce what it could eventually admit.
func TestPinnedPlacementCapacity(t *testing.T) {
	s := newTestServer(t)
	for _, w := range []api.Worker{
		{ID: "w-big", Name: "big", CPUs: 8, MemMiB: 16384},
		{ID: "w-small", Name: "small", CPUs: 2, MemMiB: 4096, Disk: api.Disk{Total: 100, Free: 1}},
	} {
		serveWorkerWithStreams(t, s, w.ID, w, rpc.Mux{}, nil)
	}
	d, _ := s.store.config(machineDoc("w-small"))
	if _, _, err := s.store.putConfig(machineDoc("w-small"), d.Version, "machine.memory_margin = \"25%\"\n"); err != nil {
		t.Fatal(err)
	}
	for _, requested := range []string{"small", "w-small"} {
		for _, n := range []need{{memMiB: 4096, vcpus: 1}, {memMiB: 1024, vcpus: 3}} {
			if err := s.checkFits(n, ""); err != nil {
				t.Fatalf("fits fleet: %v", err)
			}
			var out bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			_, _, err := s.placeWait(ctx, n, requested, "too-big", &out)
			cancel()
			if rpc.KindOf(err) != rpc.Invalid || !strings.Contains(err.Error(), "small: 2 vCPUs, 3 GB for boxes") || out.Len() != 0 {
				t.Fatalf("on %s: %v, output %q", requested, err, out.String())
			}
		}
	}
	if err := s.store.putBox(api.Box{ID: "busy", Worker: "w-small", State: api.BoxRunning, MemMiB: 3072}); err != nil {
		t.Fatal(err)
	}
	n := need{memMiB: 3072, vcpus: 2}
	if err := s.checkFits(n, "small"); err != nil {
		t.Fatalf("temporary pressure: %v", err)
	}
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, _, err := s.placeWait(ctx, n, "small", "waiting", &out); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(out.String(), "Queued:") {
		t.Fatalf("temporary pressure: %v, output %q", err, out.String())
	}
	// gVisor caps round up to whole GB, rather than applying the host margin.
	if err := s.store.workerSeen("w-small", api.Worker{Name: "small", Class: "x86_64/gvisor-1", CPUs: 2, MemMiB: 3514}); err != nil {
		t.Fatal(err)
	}
	if err := s.checkFits(need{memMiB: 4096, vcpus: 2}, "small"); err != nil {
		t.Fatalf("gVisor cap: %v", err)
	}
	if _, _, err := s.placeWait(t.Context(), need{memMiB: 5120, vcpus: 2}, "small", "too-big", io.Discard); rpc.KindOf(err) != rpc.Invalid {
		t.Fatalf("gVisor oversized cap: %v", err)
	}
}

func TestMoveWithNoOtherMachineThatRunsBoxes(t *testing.T) {
	s := newTestServer(t)
	for _, id := range []string{"w1", "w2"} {
		if err := s.store.ensureWorker(id, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.store.putConfig(machineDoc("w2"), 0, "machine.run_boxes = false\n"); err != nil {
		t.Fatal(err)
	}
	s.workers["w1"] = &workerConn{id: "w1", info: api.Worker{ID: "w1", Name: "w1"}}
	if err := s.store.putBox(api.Box{ID: "b", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("b", boxMeta{kind: api.BoxWork, uid: "u"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := s.move(ctx, "b", moveOpts{mode: moveQueued}, io.Discard, io.Discard)
	if rpc.KindOf(err) != rpc.Invalid || !strings.Contains(err.Error(), "no other machine") {
		t.Fatalf("move = %v, want it refused at once", err)
	}
}
