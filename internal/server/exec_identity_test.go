package server

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A command connects again by its box's name, and never to another box that has
// since been given it, while a box that moved keeps its command (HUTCH-344).
func TestCommandKeepsToItsBox(t *testing.T) {
	s := newTestServer(t)
	made := time.Now().UTC()
	box := api.Box{ID: "b", Worker: "w-a", State: api.BoxRunning, Created: made}
	// during runs while the machine is opening the stream.
	during := func() {}
	serveWorkerWithStreams(t, s, "w-a", api.Worker{Name: "a"}, rpc.Mux{}, rpc.Streams{
		api.BoxGuest: func(context.Context, json.RawMessage, net.Conn) error { return nil },
	})
	replace := func() {
		if err := s.store.deleteBox("b", "test"); err != nil {
			t.Error(err)
		}
		next := box
		next.Created = made.Add(time.Second)
		if err := s.store.putBox(next); err != nil {
			t.Error(err)
		}
	}
	dialer := func() func() error {
		if err := s.store.putBox(box); err != nil {
			t.Fatal(err)
		}
		w, err := s.worker("w-a")
		if err != nil {
			t.Fatal(err)
		}
		dial := s.commandConn(w, "b", false)
		return func() error {
			during()
			conn, err := dial(t.Context())
			if err == nil {
				conn.Close()
			}
			return err
		}
	}

	// A move: the destination's record was made later, the lead's was not.
	dial := dialer()
	moved := box
	moved.Created = made.Add(time.Hour)
	for range 2 {
		if err := dial(); err != nil {
			t.Fatalf("to the box it was for: %v", err)
		}
		if err := s.store.putBox(moved); err != nil {
			t.Fatal(err)
		}
	}
	// Replaced between connections.
	during = replace
	if err := dial(); rpc.KindOf(err) != rpc.NotFound {
		t.Errorf("connecting again to a box given its name: %v", err)
	}
	// Replaced before the first one reached the machine.
	if err := s.store.deleteBox("b", "test"); err != nil {
		t.Fatal(err)
	}
	during = replace
	dial = dialer()
	if err := dial(); rpc.KindOf(err) != rpc.NotFound {
		t.Errorf("a first connection to a box given its name: %v", err)
	}
}

// A request that waited for a box to wake isn't forwarded to another box given
// its name meanwhile.
func TestWakeKeepsToItsBox(t *testing.T) {
	s := newTestServer(t)
	box := api.Box{ID: "b", Worker: "w-a", State: api.BoxAsleep, Created: time.Now().UTC()}
	serveWorkerWithStreams(t, s, "w-a", api.Worker{Name: "a"}, rpc.Mux{
		api.BoxWake: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			if err := s.store.deleteBox("b", "test"); err != nil {
				return nil, err
			}
			next := box
			next.State, next.Created = api.BoxRunning, box.Created.Add(time.Second)
			if err := s.store.putBox(next); err != nil {
				return nil, err
			}
			woken := box
			woken.State = api.BoxRunning
			return woken, nil
		},
	}, nil)
	if err := s.store.putBox(box); err != nil {
		t.Fatal(err)
	}
	if err := s.store.recordBoxNetwork("b", keys.EgressOpen, nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.awake(t.Context(), "b"); rpc.KindOf(err) != rpc.NotFound {
		t.Errorf("forwarded to a box given its name: %v", err)
	}
}
