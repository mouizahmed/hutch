package server

import (
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

// A box whose machine is gone for good, but not yet removed with --lost, must
// say which machine and the command that brings the box back, and what it costs.
func TestBoxOnAnOfflineMachineNamesTheLostCommand(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w-a", "a"); err != nil {
		t.Fatal(err)
	}
	b := api.Box{ID: "stored", Worker: "w-a", State: "asleep", Created: time.Now()}
	if err := s.store.putBox(b); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.boxWorker(t.Context(), b)
	if err == nil {
		t.Fatal("a box on an offline machine was reached")
	}
	for _, want := range []string{"stored is on a", "hutch machine rm --lost a", "last checkpoint is lost"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q lacks %q", err, want)
		}
	}
}
