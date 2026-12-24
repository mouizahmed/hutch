//go:build linux

package worker

import (
	"os"
	"testing"
	"time"
)

// Every save of a box's record raises its number: past what another hutchd
// process wrote (hutchd box …, or this one before a restart), past a clock set
// back, and past a box removed under the same name.
func TestSaveRaisesRev(t *testing.T) {
	root := t.TempDir()
	w := &Worker{Root: root}
	save := func(w *Worker, b *Box) int64 {
		t.Helper()
		if err := os.MkdirAll(w.boxDir(b.ID), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := w.save(b); err != nil {
			t.Fatal(err)
		}
		return b.Rev
	}
	first := save(w, &Box{ID: "x", State: Running})
	other := &Worker{Root: root}
	b, err := other.load("x")
	if err != nil {
		t.Fatal(err)
	}
	second := save(other, b)
	if second <= first {
		t.Fatalf("rev %d after %d", second, first)
	}
	b.Rev = time.Now().Add(time.Hour).UnixNano() // saved by a clock ahead of this one
	ahead := b.Rev
	if got := save(w, b); got != ahead+1 {
		t.Fatalf("rev %d after %d", got, ahead)
	}
	if err := os.RemoveAll(w.boxDir("x")); err != nil {
		t.Fatal(err)
	}
	if again := save(w, &Box{ID: "x", State: Running}); again <= second {
		t.Fatalf("a box made again has rev %d, its predecessor had %d", again, second)
	}
}
