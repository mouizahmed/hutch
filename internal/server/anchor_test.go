package server

import (
	"errors"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
)

// S12: deleting a box's newest manifests doesn't silently roll it back. The
// lead remembers the newest snapshot it knew the bucket had, and refuses to
// restore an older one; a removed box's record goes with it.
func TestRestoreNeverRollsBack(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mem := bucket.NewMem()
	s.vault.Store(&vault{bucket: mem})
	if err := s.store.ensureWorker("w1", "w1"); err != nil {
		t.Fatal(err)
	}
	store := storedBox(t, s, mem, "x", "w1", 2)
	m := &durable.Manifest{Created: time.Now(), Files: map[string]*durable.File{}}
	if err := (&durable.Store{Bucket: mem}).PutManifest(ctx, s.master.EnvironmentKey("p"), durable.ManifestName(store.Prefix, "", 3), m); err != nil {
		t.Fatal(err)
	}
	if _, gen, err := s.latestSnapshot(ctx, store); err != nil || gen != 3 {
		t.Fatalf("latest: %d %v", gen, err)
	}

	// Someone with the bucket's key deletes generation 3.
	if err := mem.Delete(ctx, durable.ManifestName(store.Prefix, "", 3)); err != nil {
		t.Fatal(err)
	}
	if _, gen, err := s.latestSnapshot(ctx, store); !errors.Is(err, errRolledBack) {
		t.Fatalf("after the newest manifest was deleted: gen %d, %v", gen, err)
	}

	// A worker's report of an upload raises the record too.
	if _, err := s.store.raiseAnchor(store.Prefix, "", 2); err != nil {
		t.Fatal(err)
	}
	if o, g, _, _ := s.store.anchor(store.Prefix); g != 3 || o != "" {
		t.Fatalf("an older report lowered the record to %q %d", o, g)
	}
	if _, err := s.store.raiseAnchor(store.Prefix, "1.1", 1); err != nil {
		t.Fatal(err)
	}
	if o, g, _, _ := s.store.anchor(store.Prefix); o != "1.1" || g != 1 {
		t.Fatalf("a higher ownership number didn't raise the record: %q %d", o, g)
	}

	// Removing the box forgets it.
	s.deletePrefix(ctx, s.environmentPrefix("p"))
	if _, _, ok, _ := s.store.anchor(store.Prefix); ok {
		t.Fatal("a removed environment's boxes are still recorded")
	}
}
