package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// awakeWorker serves a worker that notes what it's told to keep awake.
func awakeWorker(t *testing.T, s *Server) (told chan api.KeepAwakeParams, woken chan string) {
	t.Helper()
	told, woken = make(chan api.KeepAwakeParams, 16), make(chan string, 16)
	state := func(st api.BoxState) rpc.Handler {
		return rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			if st == api.BoxRunning {
				woken <- p.ID
			}
			return api.Box{ID: p.ID, State: st}, nil
		})
	}
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "m1"}, rpc.Mux{
		api.BoxWake: state(api.BoxRunning), api.BoxSleep: state(api.BoxAsleep),
		api.BoxKeepAwake: rpc.Typed(func(_ context.Context, p api.KeepAwakeParams, _ *rpc.Out) (any, error) {
			told <- p
			return nil, nil
		}),
	})
	return told, woken
}

func wasTold(t *testing.T, told chan api.KeepAwakeParams, id string, d time.Duration) {
	t.Helper()
	select {
	case p := <-told:
		if left := time.Until(p.Until); p.ID != id || left > d || left < d-time.Minute {
			t.Fatalf("machine told %s for %s, want %s for %s", p.ID, left, id, d)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the machine wasn't told about %s", id)
	}
}

func TestKeepABoxAwake(t *testing.T) {
	s := newTestServer(t)
	told, woken := awakeWorker(t, s)
	expiringBox(t, s, "running", api.BoxWork, api.BoxRunning, 0)
	expiringBox(t, s, "asleep", api.BoxWork, api.BoxAsleep, 0)
	expiringBox(t, s, "other", api.BoxWork, api.BoxAsleep, 0)
	expiringBox(t, s, "tmpl", api.BoxTemplate, api.BoxAsleep, 0)
	expiringBox(t, s, "ver", api.BoxVersion, api.BoxAsleep, 0)
	token := func(name string, scopes, boxes []string) string {
		tok, err := s.createToken(api.TokenCreateParams{Name: name, Scopes: scopes, Boxes: boxes})
		if err != nil {
			t.Fatal(err)
		}
		return tok.Secret
	}
	admin := token("admin", []string{"admin"}, nil)
	if err := s.store.setBoxNetwork("asleep", keys.EgressOpen, nil, api.InboundProxy); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	patch := func(path, tok, value string, want int) api.Box {
		t.Helper()
		var b api.Box
		raw := wantStatus(t, doHTTPJSON(t, http.MethodPatch, ts.URL+"/v1/boxes/"+path, tok, map[string]any{"keep_awake": value}), want, path+" "+value)
		_ = json.Unmarshal(raw, &b)
		return b
	}
	events, _ := s.events.subscribe()
	defer s.events.unsubscribe(events)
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

	b := patch("running", admin, "4h", http.StatusOK)
	if at, err := time.Parse(time.RFC3339, b.KeepAwake); err != nil || time.Until(at) > 4*time.Hour || time.Until(at) < 4*time.Hour-time.Minute {
		t.Fatalf("keep_awake %q: %v", b.KeepAwake, err)
	}
	wasTold(t, told, "running", 4*time.Hour)
	if e := seen("running"); e == nil || e.KeepAwake != b.KeepAwake {
		t.Fatalf("event: %+v", e)
	}
	if b := patch("running", admin, "on", http.StatusOK); b.KeepAwake != "on" {
		t.Fatalf("on: %q", b.KeepAwake)
	}
	<-told
	if b := patch("running", admin, "", http.StatusOK); b.KeepAwake != "" {
		t.Fatalf("off: %q", b.KeepAwake)
	}
	wasTold(t, told, "running", 0)
	if e := seen("running"); e == nil || e.KeepAwake != "" {
		t.Fatalf("event after turning it off: %+v", e)
	}

	// A sleeping box follows the usual wake rule, and turning it off wakes none.
	patch("asleep?wake=0", admin, "1h", http.StatusConflict)
	patch("asleep?wake=0", admin, "", http.StatusOK)
	bad := doHTTPJSON(t, http.MethodPatch, ts.URL+"/v1/boxes/asleep?wake=1", admin, map[string]any{"keep_awake": "1h", "ttl": "soon"})
	wantStatus(t, bad, http.StatusBadRequest, "a bad ttl beside it")
	if len(woken) != 0 || len(told) != 0 {
		t.Fatalf("woke %d, told %d", len(woken), len(told))
	}
	patch("asleep?wake=1", admin, "1h", http.StatusOK)
	if len(woken) != 1 {
		t.Fatalf("woke %d boxes", len(woken))
	}
	wasTold(t, told, "asleep", time.Hour)

	// Sleeping it by hand turns it off.
	slept, err := s.sleepBoxByID(t.Context(), "asleep")
	if err != nil || slept.KeepAwake != "" {
		t.Fatalf("slept by hand: %+v, %v", slept.KeepAwake, err)
	}
	wasTold(t, told, "asleep", 0)
	if b, _ := s.store.box("asleep"); b.KeepAwake != "" {
		t.Fatalf("still kept awake: %q", b.KeepAwake)
	}

	patch("running", token("others", []string{"boxes:write"}, []string{"other"}), "on", http.StatusForbidden)
	patch("running", token("reader", []string{"boxes:read"}, nil), "on", http.StatusForbidden)
	patch("tmpl", admin, "on", http.StatusConflict)
	patch("ver", admin, "on", http.StatusConflict)
	patch("running", admin, "soon", http.StatusBadRequest)
	patch("running", admin, "-1h", http.StatusBadRequest)
	// A refused request changes nothing, its other half neither.
	wantStatus(t, doHTTPJSON(t, http.MethodPatch, ts.URL+"/v1/boxes/running", admin, map[string]any{"ttl": "1h", "keep_awake": "soon"}), http.StatusBadRequest, "ttl with a bad keep_awake")
	if b, _ := s.store.box("running"); b.Expires != nil || b.KeepAwake != "" {
		t.Fatalf("changed by a refused request: %+v", b)
	}

	tok := &api.APIToken{Scopes: []string{"admin"}}
	text, err := mcpTool(t, s, tok, "hutch_update_box", map[string]any{"box": "running", "keep_awake": "on"})
	if err != nil || !strings.Contains(text, `"keep_awake"`) {
		t.Fatalf("hutch_update_box: %s, %v", text, err)
	}
	if text, err = mcpTool(t, s, tok, "hutch_get_box", map[string]any{"box": "running"}); err != nil || !strings.Contains(text, `"keep_awake"`) {
		t.Fatalf("hutch_get_box: %s, %v", text, err)
	}
}

// The setting is the lead's: it holds after the lead restarts, and a machine
// that doesn't have it, one the box moved to among them, is told.
func TestKeepAwakeIsRetoldToItsMachine(t *testing.T) {
	s := newTestServer(t)
	told, _ := awakeWorker(t, s)
	expiringBox(t, s, "b", api.BoxWork, api.BoxRunning, 0)
	if err := s.setKeepAwake(t.Context(), "b", "2h"); err != nil {
		t.Fatal(err)
	}
	<-told
	st, err := openStore(s.store.path, s.master.Derive("user-layer"))
	if err != nil {
		t.Fatal(err)
	}
	s.store.close()
	s.store = st
	b, err := s.store.box("b")
	if err != nil || b.KeepAwake == "" {
		t.Fatalf("after a restart: %q, %v", b.KeepAwake, err)
	}
	until, _ := time.Parse(time.RFC3339, b.KeepAwake)
	report := func(has time.Time) {
		t.Helper()
		r := api.Report{Boxes: []api.BoxReport{{Box: api.Box{ID: "b", State: api.BoxRunning, AwakeUntil: has}}}}
		if _, err := s.workerMux("w1")[api.WorkerReport](t.Context(), mustJSON(r), nil); err != nil {
			t.Fatal(err)
		}
	}
	report(time.Time{})
	wasTold(t, told, "b", 2*time.Hour)
	report(until)
	select {
	case p := <-told:
		t.Fatalf("told again what it has: %+v", p)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestKeepAwakeAndTheLimits(t *testing.T) {
	s := newTestServer(t)
	told, _ := awakeWorker(t, s)
	d, err := s.store.config("machine")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putConfig("machine", d.Version, "limits.box_max_awake = \"1m\"\n"); err != nil {
		t.Fatal(err)
	}
	long := time.Now().Add(-time.Hour).UTC()
	for _, id := range []string{"kept", "ended", "plain", "pressed"} {
		expiringBox(t, s, id, api.BoxWork, api.BoxRunning, 0)
	}
	if _, err := s.store.writeDB.Exec(`UPDATE boxes SET state_since = ?`, long); err != nil {
		t.Fatal(err)
	}
	// ended was kept awake until just now: its time is counted from then.
	for id, until := range map[string]time.Time{"kept": api.KeptUntilOff, "ended": time.Now().Add(-time.Second), "pressed": api.KeptUntilOff} {
		if err := s.store.setBoxAwake(id, until); err != nil {
			t.Fatal(err)
		}
	}
	s.sleepOverdue(t.Context())
	for id, want := range map[string]api.BoxState{"kept": api.BoxRunning, "ended": api.BoxRunning, "plain": api.BoxAsleep, "pressed": api.BoxRunning} {
		if b, _ := s.store.box(id); b.State != want {
			t.Errorf("%s is %s, want %s", id, b.State, want)
		}
	}

	// Its machine, short of memory, slept one all the same: it says why.
	r := api.Report{ForceSlept: []string{"pressed"}, Boxes: []api.BoxReport{{Box: api.Box{ID: "pressed", State: api.BoxAsleep, AwakeUntil: api.KeptUntilOff}}}}
	if _, err := s.workerMux("w1")[api.WorkerReport](t.Context(), mustJSON(r), nil); err != nil {
		t.Fatal(err)
	}
	b, err := s.store.box("pressed")
	if err != nil || b.KeepAwake != "on" || !strings.Contains(b.AsleepWhy, "memory") || !strings.Contains(b.AsleepWhy, "stays kept awake") {
		t.Fatalf("after memory pressure: %q %q, %v", b.KeepAwake, b.AsleepWhy, err)
	}
	if len(told) != 0 {
		t.Fatalf("told: %+v", <-told)
	}
}
