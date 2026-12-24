//go:build linux

package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A sleeping box without a place in the bucket is given one once: its newest
// generation is then pending upload, and a second call is refused.
func TestSetStore(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	for _, id := range []string{"plain", "awake", "stored"} {
		if err := os.MkdirAll(filepath.Join(w.Root, "boxes", id), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	existing := &Store{Environment: "p", Prefix: "environments/x/boxes/b-1"}
	for _, b := range []*Box{
		{ID: "plain", State: Asleep, Generation: 3},
		{ID: "awake", State: Running, Generation: 1},
		{ID: "stored", State: Asleep, Generation: 2, Uploaded: 2, Store: existing},
	} {
		if err := w.save(b); err != nil {
			t.Fatal(err)
		}
	}
	store := &Store{Environment: "box:b-2", Prefix: "environments/y/boxes/b-2"}

	if b, err := w.load("plain"); err != nil || b.Pending() {
		t.Fatalf("before: %+v, %v", b, err)
	}
	b, err := w.SetStore("plain", store)
	if err != nil || b.Store == nil || *b.Store != *store || !b.Pending() {
		t.Fatalf("SetStore = %+v, %v; want it stored and pending upload", b, err)
	}
	if b, err := w.load("plain"); err != nil || b.Store == nil || *b.Store != *store || b.Uploaded != 0 {
		t.Fatalf("saved box = %+v, %v", b, err)
	}
	other := &Store{Environment: "box:b-3", Prefix: "environments/z/boxes/b-3"}
	if _, err := w.SetStore("plain", other); err == nil || !strings.Contains(err.Error(), "already stored") {
		t.Fatalf("second SetStore: %v", err)
	}
	if b, _ := w.load("plain"); *b.Store != *store {
		t.Fatalf("second SetStore replaced the store: %+v", b.Store)
	}
	if _, err := w.SetStore("stored", other); err == nil {
		t.Fatal("a box with an environment's place got another")
	}
	if b, _ := w.load("stored"); *b.Store != *existing || b.Uploaded != 2 {
		t.Fatalf("a refused SetStore changed the box: %+v", b)
	}
	if _, err := w.SetStore("awake", other); err == nil || !strings.Contains(err.Error(), "asleep") {
		t.Fatalf("SetStore of a running box: %v", err)
	}
	if _, err := w.SetStore("plain", nil); err == nil {
		t.Fatal("SetStore without a store succeeded")
	}
}
