package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func expiringBox(t *testing.T, s *Server, id string, kind api.BoxKind, state api.BoxState, expires time.Duration) {
	t.Helper()
	if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: state, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta(id, boxMeta{kind: kind}); err != nil {
		t.Fatal(err)
	}
	if expires != 0 {
		if err := s.store.setBoxExpiry(id, time.Now().Add(expires)); err != nil {
			t.Fatal(err)
		}
	}
}

// PATCH /v1/boxes/{id} and hutch_update_box set, move and remove a box's
// deletion time from now, and the events stream has it at once.
func TestChangeBoxDeletionTime(t *testing.T) {
	s := newTestServer(t)
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "m1"}, rpc.Mux{
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
	})
	expiringBox(t, s, "running", api.BoxWork, api.BoxRunning, 0)
	expiringBox(t, s, "asleep", api.BoxWork, api.BoxAsleep, 3*time.Second)
	old := time.Now().Add(3 * time.Second)
	expiringBox(t, s, "shorter", api.BoxWork, api.BoxAsleep, time.Hour)
	expiringBox(t, s, "other", api.BoxWork, api.BoxAsleep, 0)
	expiringBox(t, s, "tmpl", api.BoxTemplate, api.BoxAsleep, 0)
	expiringBox(t, s, "ver", api.BoxVersion, api.BoxAsleep, 0)
	expiringBox(t, s, "snap", api.BoxSnapshot, api.BoxAsleep, 0)
	token := func(name string, scopes, boxes []string) string {
		tok, err := s.createToken(api.TokenCreateParams{Name: name, Scopes: scopes, Boxes: boxes})
		if err != nil {
			t.Fatal(err)
		}
		return tok.Secret
	}
	admin := token("admin", []string{"admin"}, nil)
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	patch := func(id, tok string, body map[string]any, want int) api.Box {
		t.Helper()
		var b api.Box
		raw := wantStatus(t, doHTTPJSON(t, http.MethodPatch, ts.URL+"/v1/boxes/"+id, tok, body), want, fmt.Sprintf("patch %s %v", id, body))
		_ = json.Unmarshal(raw, &b)
		return b
	}
	about := func(b api.Box, d time.Duration) {
		t.Helper()
		if b.Expires == nil || time.Until(*b.Expires) > d || time.Until(*b.Expires) < d-time.Minute {
			t.Fatalf("%s expires %v, want %s from now", b.ID, b.Expires, d)
		}
	}

	events, _ := s.events.subscribe()
	defer s.events.unsubscribe(events)
	if err := s.refreshEvents(); err != nil {
		t.Fatal(err)
	}
	seen := func(id string) (b *api.Box) {
		t.Helper()
		if err := s.refreshEvents(); err != nil {
			t.Fatal(err)
		}
		for {
			select {
			case e := <-events:
				if e.Type == api.EventBox && e.Box.ID == id {
					b = e.Box
				}
			default:
				return b
			}
		}
	}
	seen("")

	about(patch("running", admin, map[string]any{"ttl": "2d"}, http.StatusOK), 48*time.Hour)
	if b := seen("running"); b == nil {
		t.Fatal("no event for a new deletion time")
	}
	about(patch("running", admin, map[string]any{}, http.StatusOK), 48*time.Hour)
	patch("running", admin, map[string]any{"tll": "1h"}, http.StatusBadRequest)
	patch("running", admin, map[string]any{"ttl": "soon"}, http.StatusBadRequest)
	about(patch("shorter", admin, map[string]any{"ttl": "500ms"}, http.StatusOK), 500*time.Millisecond)
	about(patch("asleep", admin, map[string]any{"ttl": "1h"}, http.StatusOK), time.Hour)
	if b := patch("running", admin, map[string]any{"ttl": ""}, http.StatusOK); b.Expires != nil {
		t.Fatalf("removed time: %v", b.Expires)
	}
	if b := seen("running"); b == nil || b.Expires != nil {
		t.Fatalf("event after removing the time: %+v", b)
	}

	// Past the old time of the extended box, only the shortened one goes.
	time.Sleep(time.Until(old) + 100*time.Millisecond)
	s.removeExpired(t.Context())
	for id, want := range map[string]bool{"running": true, "asleep": true, "shorter": false} {
		if _, err := s.store.box(id); (err == nil) != want {
			t.Fatalf("box %s kept = %v, want %v", id, err == nil, want)
		}
	}

	patch("running", token("others", []string{"boxes:write"}, []string{"other"}), map[string]any{"ttl": "1h"}, http.StatusForbidden)
	patch("running", token("reader", []string{"boxes:read"}, nil), map[string]any{"ttl": "1h"}, http.StatusForbidden)
	for _, id := range []string{"tmpl", "ver", "snap"} {
		patch(id, admin, map[string]any{"ttl": "1h"}, http.StatusConflict)
		if b, _ := s.store.box(id); b.Expires != nil {
			t.Fatalf("%s got a deletion time", id)
		}
	}
	// A time that has passed is the sweep's, swept yet or not.
	expiringBox(t, s, "due", api.BoxWork, api.BoxAsleep, -time.Second)
	for _, ttl := range []string{"1h", ""} {
		patch("due", admin, map[string]any{"ttl": ttl}, http.StatusConflict)
	}
	s.creatingNames.Store("running", struct{}{})
	patch("running", admin, map[string]any{"ttl": "1h"}, http.StatusConflict)
	s.creatingNames.Delete("running")

	tok := &api.APIToken{Scopes: []string{"admin"}}
	for ttl, want := range map[string]bool{"3h": true, "": false} {
		if _, err := mcpTool(t, s, tok, "hutch_update_box", map[string]any{"box": "other", "ttl": ttl}); err != nil {
			t.Fatal(err)
		}
		if b, _ := s.store.box("other"); (b.Expires != nil) != want {
			t.Fatalf("hutch_update_box ttl %q: expires %v", ttl, b.Expires)
		}
	}
}

// A removed or extended time holds after a restart.
func TestChangedDeletionTimeOutlastsARestart(t *testing.T) {
	s := newTestServer(t)
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "m1"}, rpc.Mux{
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
	})
	expiringBox(t, s, "kept", api.BoxWork, api.BoxAsleep, 3*time.Second)
	expiringBox(t, s, "later", api.BoxWork, api.BoxAsleep, 3*time.Second)
	old := time.Now().Add(3 * time.Second)
	for id, ttl := range map[string]string{"kept": "", "later": "1h"} {
		if err := s.setBoxTTL(id, ttl); err != nil {
			t.Fatal(err)
		}
	}
	st, err := openStore(s.store.path, s.master.Derive("user-layer"))
	if err != nil {
		t.Fatal(err)
	}
	s.store.close()
	s.store = st
	time.Sleep(time.Until(old) + 100*time.Millisecond)
	s.removeExpired(t.Context())
	for _, id := range []string{"kept", "later"} {
		if _, err := s.store.box(id); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
}

// A change made as the time passes wins, and the box stays, or is refused.
func TestDeletionTimeChangeRacingTheSweep(t *testing.T) {
	s := newTestServer(t)
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "m1"}, rpc.Mux{
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
	})
	stop := make(chan struct{})
	var sweeping sync.WaitGroup
	sweeping.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				s.removeExpired(t.Context())
			}
		}
	})
	won := map[string]bool{}
	refused := 0
	for i := range 300 {
		id := fmt.Sprintf("b%d", i)
		// From just after the time to just before it.
		left := time.Duration(i%30) * 300 * time.Microsecond
		expiringBox(t, s, id, api.BoxWork, api.BoxAsleep, left+time.Microsecond)
		switch err := s.setBoxTTL(id, "1h"); rpc.KindOf(err) {
		case "":
			if err != nil {
				t.Fatal(err)
			}
			won[id] = true
		case rpc.Conflict, rpc.NotFound:
			refused++
		default:
			t.Fatal(err)
		}
	}
	close(stop)
	sweeping.Wait()
	for id := range won {
		if _, err := s.store.box(id); err != nil {
			t.Errorf("%s was given an hour and then removed: %v", id, err)
		}
	}
	t.Logf("%d won, %d refused", len(won), refused)
}
