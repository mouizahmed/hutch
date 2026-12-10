package server

import (
	"context"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// hutch_wait follows a box through the events hub: it sees the box change, and
// a removed box ends the wait.
func TestMCPWatch(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{Name: "host1"}, rpc.Mux{}, rpc.Streams{})
	box := api.Box{ID: "wb", Worker: "w1", State: api.BoxRunning, Created: time.Now(),
		Threads: []api.Thread{{Box: "wb", N: 1, Agent: "claude", State: api.ThreadWorking}}}
	if err := s.store.putBox(box); err != nil {
		t.Fatal(err)
	}
	// The hub lists what workers report; this test reports for them.
	s.events.update([]api.Box{box}, nil)
	b := &tokenMCPBackend{s: s, tok: &api.APIToken{Scopes: []string{"admin"}}}

	got := make(chan []mcpserver.ThreadInfo, 1)
	go func() {
		err := b.Watch(context.Background(), "wb", func(_ mcpserver.BoxInfo, threads []mcpserver.ThreadInfo) bool {
			if len(threads) == 1 && threads[0].State == string(api.ThreadWaiting) {
				got <- threads
				return true
			}
			return false
		})
		if err != nil {
			t.Error(err)
		}
	}()
	time.Sleep(50 * time.Millisecond)
	box.Threads = []api.Thread{{Box: "wb", N: 1, Agent: "claude", State: api.ThreadWaiting}}
	s.events.update([]api.Box{box}, nil)
	select {
	case threads := <-got:
		if threads[0].N != 1 || threads[0].Agent != "claude" {
			t.Fatalf("got %+v", threads)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the wait didn't see the thread stop working")
	}

	done := make(chan error, 1)
	go func() {
		done <- b.Watch(context.Background(), "wb", func(mcpserver.BoxInfo, []mcpserver.ThreadInfo) bool { return false })
	}()
	time.Sleep(50 * time.Millisecond)
	s.events.update(nil, nil)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a removed box ended the wait without an error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the wait didn't end when its box was removed")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	scoped := &tokenMCPBackend{s: s, tok: &api.APIToken{Scopes: []string{"boxes:read"}, Boxes: []string{"other"}}}
	if err := scoped.Watch(ctx, "wb", func(mcpserver.BoxInfo, []mcpserver.ThreadInfo) bool { return true }); err == nil {
		t.Fatal("a token for another box watched this one")
	}
	if _, err := scoped.ForkBox(ctx, mcpserver.ForkBoxRequest{Box: "wb"}); err == nil {
		t.Fatal("a read-only token forked a box")
	}
}
