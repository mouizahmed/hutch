package server

import (
	"errors"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
)

// MOU-95: on a bucket with Object Lock, a box's newest snapshot is named by a
// locked head, so deleting its manifests rolls nothing back even when the lead's
// own record is older, as after restoring the lead from an old backup.
func TestLockedHeads(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	lm := bucket.NewLockMem()
	lm.Now = func() time.Time { return now }
	s.vault.Store(&vault{bucket: lm})
	if err := s.store.ensureWorker("w1", "w1"); err != nil {
		t.Fatal(err)
	}
	store := storedBox(t, s, lm.Mem, "x", "w1", 2)
	s.environmentRecord(ctx, "p")
	put := func(gen int) {
		t.Helper()
		m := &durable.Manifest{Created: now, Files: map[string]*durable.File{}}
		if err := (&durable.Store{Bucket: lm}).PutManifest(ctx, s.master.EnvironmentKey("p"), durable.ManifestName(store.Prefix, "", gen), m); err != nil {
			t.Fatal(err)
		}
		if err := s.recordSnapshot(ctx, store, "", gen); err != nil {
			t.Fatal(err)
		}
	}
	put(3)
	put(4)

	// Someone with the bucket's key deletes generations 3 and 4, their heads
	// (which only hides them), and the lead forgets, as an old backup would.
	for _, g := range []int{3, 4} {
		lm.Delete(ctx, durable.ManifestName(store.Prefix, "", g))
		lm.Delete(ctx, durable.ManifestName(headDir(store.Prefix), "", g))
	}
	if err := s.store.dropAnchors(store.Prefix); err != nil {
		t.Fatal(err)
	}
	// A head they forge, without the environment's key, counts for nothing.
	lm.PutLocked(ctx, durable.ManifestName(headDir(store.Prefix), "", 9), []byte("forged"), now.Add(time.Hour))

	if _, gen, err := s.latestSnapshot(ctx, store); !errors.Is(err, errRolledBack) {
		t.Fatalf("restore after the newest snapshots were deleted: gen %d, %v", gen, err)
	}
	if o, g, ok, _ := s.lockedHead(ctx, store); !ok || o != "" || g != 4 {
		t.Fatalf("locked head %q %d %v, want generation 4", o, g, ok)
	}

	// Collection keeps a box's newest head; older ones go once unlocked.
	put(5)
	s.pruneHeads(ctx)
	if vs, _ := lm.Versions(ctx, headDir(store.Prefix)); len(vs) < 4 {
		t.Fatalf("heads deleted while locked: %v", vs)
	}
	now = now.Add(31 * 24 * time.Hour)
	s.pruneHeads(ctx)
	vs, _ := lm.Versions(ctx, headDir(store.Prefix))
	if len(vs) != 1 || vs[0].Key != durable.ManifestName(headDir(store.Prefix), "", 5) {
		t.Fatalf("after retention the heads are %v, want generation 5's alone", vs)
	}
	// A removed box's heads all go.
	s.deletePrefix(ctx, store.Prefix)
	s.pruneHeads(ctx)
	if vs, _ := lm.Versions(ctx, headDir(store.Prefix)); len(vs) != 0 {
		t.Fatalf("a removed box keeps heads %v", vs)
	}
}
