package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

// TestAwakeCancelsWhenLastWaiterCancels verifies that shared wakes stay alive
// while any waiter remains, and cancel promptly once the last waiter cancels
// (preventing leaked admitWake goroutines on a full machine).
func TestAwakeCancelsWhenLastWaiterCancels(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	info := api.Worker{Name: "full", Class: "intel", CPUs: 4, MemMiB: 8192}
	if err := s.store.ensureWorker("w-1", "full"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.workerSeen("w-1", info); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.workers["w-1"] = &workerConn{id: "w-1", info: info, environments: map[string]bool{}}
	s.mu.Unlock()

	// Cap machine.max_boxes = 1 and occupy it with a running box so admitWake queues.
	d, err := s.store.config(machineDoc("w-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putConfig(machineDoc("w-1"), d.Version, "machine.max_boxes = 1\n"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "blocker", Worker: "w-1", State: "running", VCPUs: 2, MemMiB: 2048, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "sleepy", Worker: "w-1", State: "asleep", VCPUs: 2, MemMiB: 2048, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel1()
	defer cancel2()

	err1 := make(chan error, 1)
	err2 := make(chan error, 1)
	go func() {
		_, err := s.awake(ctx1, "sleepy")
		err1 <- err
	}()

	// Wait until the first wakeCall is registered.
	var wc *wakeCall
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		wc = s.wakes["sleepy"]
		s.mu.Unlock()
		if wc != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if wc == nil {
		t.Fatal("wakeCall was not registered")
	}

	// Second caller joins the same wakeCall.
	go func() {
		_, err := s.awake(ctx2, "sleepy")
		err2 <- err
	}()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		n := wc.waiters
		s.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.mu.Lock()
	if wc.waiters != 2 {
		s.mu.Unlock()
		t.Fatalf("expected 2 waiters, got %d", wc.waiters)
	}
	s.mu.Unlock()

	// Cancelling the first waiter must not cancel the shared wake.
	cancel1()
	select {
	case err := <-err1:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 1: got %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("caller 1 did not return after cancel")
	}
	select {
	case <-wc.done:
		t.Fatal("shared wake cancelled while second waiter was still waiting")
	case <-time.After(30 * time.Millisecond):
	}

	// Cancelling the last waiter must cancel the underlying wake goroutine promptly.
	cancel2()
	select {
	case err := <-err2:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 2: got %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("caller 2 did not return after cancel")
	}
	select {
	case <-wc.done:
	case <-time.After(2 * time.Second):
		t.Fatal("wake goroutine leaked after last waiter cancelled")
	}
}
