package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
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
	s.workers["w-1"] = &workerConn{id: "w-1", info: info, projects: map[string]bool{}}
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

func TestUserLoginBoxValidatesAdaptersBeforePlacement(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	// Even with a tiny worker that cannot fit any box, adapter validation must fail first.
	info := api.Worker{Name: "tiny", Class: "intel", CPUs: 1, MemMiB: 512}
	if err := s.store.ensureWorker("w-1", "tiny"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.workerSeen("w-1", info); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(api.LoginParams{Adapters: []string{"nonexistent"}})
	_, err = s.userLoginBox(context.Background(), raw, &rpc.Out{})
	if err == nil || !strings.Contains(err.Error(), `no login for "nonexistent"`) {
		t.Fatalf("got %v, want adapter validation error", err)
	}
}

func TestUserLoginBoxFallsBackToSmallerSizeOn4GBHost(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	// A 4096 MiB host has ~3481 MiB usable after default memory margin, so 4096 MiB
	// does not fit, and userLoginBox should fall back to 2048 MiB / 2 vCPU.
	info := api.Worker{Name: "small4g", Class: "intel", CPUs: 2, MemMiB: 4096}
	if err := s.store.ensureWorker("w-1", "small4g"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.workerSeen("w-1", info); err != nil {
		t.Fatal(err)
	}

	c1, c2 := net.Pipe()
	t.Cleanup(func() { c1.Close(); c2.Close() })
	clientSess, err := yamux.Client(c1, yamuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	serverSess, err := yamux.Server(c2, yamuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clientSess.Close(); serverSess.Close() })

	var mu sync.Mutex
	var booted api.BootParams
	go rpc.Serve(t.Context(), serverSess, rpc.Mux{
		api.BoxBoot: func(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			mu.Lock()
			booted = p
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
	}, nil)

	s.mu.Lock()
	s.workers["w-1"] = &workerConn{id: "w-1", sess: clientSess, info: info, projects: map[string]bool{}}
	s.mu.Unlock()

	ac1, ac2 := net.Pipe()
	t.Cleanup(func() { ac1.Close(); ac2.Close() })
	apiClient, err := yamux.Client(ac1, yamuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	apiServer, err := yamux.Server(ac2, yamuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { apiClient.Close(); apiServer.Close() })
	go rpc.Serve(t.Context(), apiServer, s.apiMux(), nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var b api.Box
	if err := rpc.CallOutput(ctx, apiClient, api.UserLoginBox, api.LoginParams{}, &b, io.Discard, io.Discard); err != nil {
		t.Fatalf("userLoginBox on 4 GB host failed: %v", err)
	}
	mu.Lock()
	gotMem, gotCPU := booted.MemMiB, booted.VCPUs
	mu.Unlock()
	if gotMem != 2048 || gotCPU != 2 {
		t.Fatalf("booted with %d MiB / %d vCPUs, want 2048 MiB / 2 vCPUs", gotMem, gotCPU)
	}
}

func TestUserLoginBoxFailsFastWhenNoSizeFits(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	info := api.Worker{Name: "tiny", Class: "intel", CPUs: 1, MemMiB: 512}
	if err := s.store.ensureWorker("w-1", "tiny"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.workerSeen("w-1", info); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(api.LoginParams{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = s.userLoginBox(ctx, raw, &rpc.Out{})
	if err == nil || !strings.Contains(err.Error(), "doesn't fit any machine") {
		t.Fatalf("got %v, want checkFits error", err)
	}
}
