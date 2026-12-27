package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// stoppedClaim is box x asleep on w-src with snapshot 3, claimed for a restore
// on w-dst by a hutchd that then stopped: a new hutchd on the same database
// and bucket. The box takes snapshot 4 where it still is.
func stoppedClaim(t *testing.T) (s *Server, mem *bucket.Mem, store, claimed *api.Store) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	mem = bucket.NewMem()
	before, err := New(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	before.vault.Store(&vault{bucket: mem})
	for _, id := range []string{"w-src", "w-dst"} {
		if err := before.store.ensureWorker(id, id); err != nil {
			t.Fatal(err)
		}
	}
	store = storedBox(t, before, mem, "x", "w-src", 3)
	if claimed, err = before.claim(ctx, "x", store, "", 3, "w-dst"); err != nil {
		t.Fatal(err)
	}
	// The stop: neither recordMove nor abandonMove ever runs.
	before.store.close()

	if s, err = New(Config{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	s.vault.Store(&vault{bucket: mem})
	m := &durable.Manifest{Created: time.Now(), Files: map[string]*durable.File{}}
	if err := (&durable.Store{Bucket: mem}).PutManifest(ctx, s.master.EnvironmentKey("p"), durable.ManifestName(store.Prefix, "", 4), m); err != nil {
		t.Fatal(err)
	}
	return s, mem, store, claimed
}

func hasManifest(t *testing.T, mem *bucket.Mem, store *api.Store, owner string, gen int) bool {
	t.Helper()
	_, err := mem.Head(t.Context(), durable.ManifestName(store.Prefix, owner, gen))
	return err == nil
}

func claimRows(t *testing.T, s *Server) int {
	t.Helper()
	rows, err := s.store.intents(intentMove)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// connect attaches worker id, which reports boxes, the way a worker reconnects.
func connect(t *testing.T, s *Server, id string, boxes []api.Box) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	left, right := net.Pipe()
	go func() {
		sess, err := yamux.Server(right, yamux.DefaultConfig())
		if err != nil {
			return
		}
		ok := func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil }
		rpc.Serve(ctx, sess, rpc.Mux{
			api.WorkerHello: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
				return api.Worker{Name: id, Link: api.LinkProtocol, Boxes: boxes}, nil
			},
			api.WorkerSettings: ok, api.WorkerKeys: ok, api.BoxRm: answersRm,
		}, nil)
	}()
	go s.AttachWorker(ctx, id, id, left)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := s.worker(id); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s didn't connect", id)
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// The claim's copy outranks every snapshot the box takes where it is, so a stop
// before the restore was recorded must not leave it: the destination
// reconnects without the box, and the copy goes.
func TestStoppedClaimIsTakenBackWhenTheDestinationReconnectsEmpty(t *testing.T) {
	ctx := t.Context()
	s, mem, store, claimed := stoppedClaim(t)
	if !durable.Newer(claimed.Owner, 3, "", 4) {
		t.Fatal("the stale copy doesn't outrank the box's later snapshot: this test shows nothing")
	}
	connect(t, s, "w-dst", nil)
	eventually(t, "the claim was kept", func() bool { return claimRows(t, s) == 0 })
	eventually(t, "the claimed copy was kept", func() bool { return !hasManifest(t, mem, store, claimed.Owner, 3) })
	if owner, gen, err := s.latestSnapshot(ctx, store); err != nil || owner != "" || gen != 4 {
		t.Fatalf("the newest snapshot: %q %d %v, want the box's own 4", owner, gen, err)
	}
	if b, _ := s.store.box("x"); b.Worker != "w-src" || b.Owner != "" {
		t.Fatalf("the box moved: %+v", b)
	}
}

// The restore had finished and the source is lost: the destination reports the
// box at the claimed number, reconcile adopts it, and the copy stays as the
// box's snapshot.
func TestStoppedClaimStaysWhenTheDestinationHasTheBox(t *testing.T) {
	ctx := t.Context()
	s, mem, store, claimed := stoppedClaim(t)
	if err := s.store.setWorkerGone("w-src"); err != nil {
		t.Fatal(err)
	}
	connect(t, s, "w-dst", []api.Box{{ID: "x", State: "asleep", Owner: claimed.Owner, Environment: "p", UID: "b-x", Generation: 3}})
	eventually(t, "the claim wasn't cleared", func() bool { return claimRows(t, s) == 0 })
	if !hasManifest(t, mem, store, claimed.Owner, 3) {
		t.Fatal("the copy of the box the destination holds was deleted")
	}
	if b, _ := s.store.box("x"); b.Worker != "w-dst" || b.Owner != claimed.Owner {
		t.Fatalf("the box: %+v", b)
	}
	if owner, gen, err := s.latestSnapshot(ctx, store); err != nil || owner != claimed.Owner || gen != 3 {
		t.Fatalf("the newest snapshot: %q %d %v", owner, gen, err)
	}
}

// A destination lost for good never reports; the claim goes once the source is
// connected, with the box.
func TestStoppedClaimOfALostDestinationIsTakenBack(t *testing.T) {
	ctx := t.Context()
	s, mem, store, claimed := stoppedClaim(t)
	if err := s.store.setWorkerGone("w-dst"); err != nil {
		t.Fatal(err)
	}
	s.settleLost(ctx)
	if claimRows(t, s) != 1 {
		t.Fatal("decided while the source is away")
	}
	connect(t, s, "w-src", []api.Box{{ID: "x", State: api.BoxAsleep, Environment: "p", UID: "b-x", Generation: 3}})
	eventually(t, "the claim of a lost destination was kept", func() bool { return !hasManifest(t, mem, store, claimed.Owner, 3) && claimRows(t, s) == 0 })
	if owner, gen, err := s.latestSnapshot(ctx, store); err != nil || owner != "" || gen != 4 {
		t.Fatalf("the newest snapshot: %q %d %v", owner, gen, err)
	}
}

// A destination that is offline but not lost may hold the box: the claim waits,
// and meanwhile its copy is no snapshot of the box, so it can't roll the box back.
func TestStoppedClaimWaitsForAnOfflineDestination(t *testing.T) {
	ctx := t.Context()
	s, mem, store, claimed := stoppedClaim(t)
	s.settleLost(ctx)
	if !hasManifest(t, mem, store, claimed.Owner, 3) || claimRows(t, s) != 1 {
		t.Fatal("the claim of an offline destination was resolved")
	}
	if owner, gen, err := s.latestSnapshot(ctx, store); err != nil || owner != "" || gen != 4 {
		t.Fatalf("the newest snapshot: %q %d %v", owner, gen, err)
	}
	// Another machine reconnecting says nothing about it.
	connect(t, s, "w-src", nil)
	if claimRows(t, s) != 1 {
		t.Fatal("another machine's reconnect resolved the claim")
	}
}

// A claim a running move holds isn't resolved by its destination reconnecting.
func TestLiveClaimIsNotResolved(t *testing.T) {
	ctx := t.Context()
	s, mem, store, _ := stoppedClaim(t)
	live, err := s.claim(ctx, "x", store, "", 3, "w-dst")
	if err != nil {
		t.Fatal(err)
	}
	connect(t, s, "w-dst", nil)
	if !hasManifest(t, mem, store, live.Owner, 3) {
		t.Fatal("a running move's claim was taken back")
	}
	s.abandonMove(ctx, live)
	if hasManifest(t, mem, store, live.Owner, 3) {
		t.Fatal("abandonMove left the copy")
	}
}

// Removing a box takes its move with it.
func TestRemovedBoxTakesItsClaims(t *testing.T) {
	s, _, _, _ := stoppedClaim(t)
	if err := s.store.deleteBox("x", "removed"); err != nil {
		t.Fatal(err)
	}
	if n := claimRows(t, s); n != 0 {
		t.Fatalf("%d claims left", n)
	}
}

// A move that succeeds leaves no claim, and one that fails leaves none either.
func TestMoveLeavesNoClaim(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mem := bucket.NewMem()
	s.vault.Store(&vault{bucket: mem})
	info := func(name string) api.Worker {
		return api.Worker{Name: name, Class: "intel", CPUs: 8, MemMiB: 16384}
	}
	fail := true
	serveWorker(t, s, "w-src", info("src"), rpc.Mux{api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil }})
	serveWorker(t, s, "w-dst", info("dst"), rpc.Mux{api.BoxRm: answersRm, api.BoxRestore: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
		if fail {
			return nil, io.ErrUnexpectedEOF
		}
		var p api.RestoreParams
		json.Unmarshal(raw, &p)
		return api.Box{ID: p.ID, State: "asleep", Generation: p.Generation, VCPUs: 2, MemMiB: 4096, Class: "intel", Created: time.Now()}, nil
	}})
	store := storedBox(t, s, mem, "x", "w-src", 3)

	if _, err := s.move(ctx, "x", moveOpts{to: "dst"}, io.Discard, io.Discard); err == nil {
		t.Fatal("the failing restore moved the box")
	}
	if n := claimRows(t, s); n != 0 {
		t.Fatalf("a failed move left %d claims", n)
	}
	fail = false
	if _, err := s.move(ctx, "x", moveOpts{to: "dst"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := claimRows(t, s); n != 0 {
		t.Fatalf("a move left %d claims", n)
	}
	b, _ := s.store.box("x")
	if owner, gen, err := s.latestSnapshot(ctx, store); err != nil || owner != b.Owner || gen != 3 || b.Owner == "" {
		t.Fatalf("after the move: newest snapshot %q %d %v, box owner %q", owner, gen, err, b.Owner)
	}
}

// answersRm is a worker removing a box, or finding it has none, as every one does.
func answersRm(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil }
