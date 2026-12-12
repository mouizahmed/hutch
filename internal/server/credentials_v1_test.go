package server

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A /v1 caller picks a box's logins: unset is all for a new box and the
// source's for a fork, [] is none, and a fork is never granted more than its
// source had or less than its snapshot may hold.
func TestRequestLogins(t *testing.T) {
	s := newTestServer(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", Online: true, CPUs: 8, MemMiB: 16384}, rpc.Mux{}, nil)
	for id, creds := range map[string][]string{"all": {"*"}, "none": {}, "gh": {"gh"}} {
		if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: api.BoxRunning, Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.setBoxCredentials(id, creds); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name      string
		requested []string
		source    string
		want      []string
		ok        bool
	}{
		{"new box unset", nil, "", []string{"*"}, true},
		{"new box none", []string{}, "", []string{}, true},
		{"new box some", []string{"gh"}, "", []string{"gh"}, true},
		{"fork unset keeps all", nil, "all", []string{"*"}, true},
		{"fork unset keeps none", nil, "none", []string{}, true},
		{"fork unset keeps some", nil, "gh", []string{"gh"}, true},
		{"fork of unknown history unset", nil, "legacy", []string{"*"}, true},
		{"fork none of none", []string{}, "none", []string{}, true},
		{"fork widens none to all", []string{"*"}, "none", nil, false},
		{"fork widens none to gh", []string{"gh"}, "none", nil, false},
		{"fork widens gh to all", []string{"*"}, "gh", nil, false},
		{"fork widens gh to claude", []string{"gh", "claude"}, "gh", nil, false},
		{"fork narrows all to none", []string{}, "all", nil, false},
		{"fork narrows all to gh", []string{"gh"}, "all", nil, false},
		{"fork same", []string{"gh"}, "gh", []string{"gh"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := s.requestLogins(tt.requested, tt.source)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
			if tt.ok && (!slices.Equal(got, tt.want) || (got == nil) != (tt.want == nil)) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

// The grants are what the box stores,
// through create, run and fork.
func TestV1CredentialsReachBoxes(t *testing.T) {
	s := newTestServer(t)
	var (
		mu    sync.Mutex
		boots = map[string]api.BootParams{}
		forks = map[string]api.ForkParams{}
	)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", Online: true, CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			boots[p.ID] = p
			mu.Unlock()
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, Created: time.Now().UTC()}, nil
		},
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			forks[p.ID] = p
			mu.Unlock()
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: "base", Created: time.Now().UTC()}, nil
		},
		api.BoxSnapshot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: api.BoxRunning, Created: time.Now().UTC()}, nil
		},
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxFiles:        func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
		api.BoxRm:           func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
	}, nil)
	tok := &api.APIToken{Scopes: []string{"boxes:write", "exec"}}
	ctx := t.Context()

	// create: [] is none, unset is all.
	for _, tt := range []struct {
		id    string
		creds []string
		want  []string
	}{
		{"c-none", []string{}, []string{}},
		{"c-gh", []string{"gh"}, []string{"gh"}},
		{"c-all", nil, []string{"*"}},
	} {
		if _, status, err := s.createBoxFromReq(ctx, tok, createBoxHTTPRequest{ID: tt.id, Image: "ubuntu", Egress: "deny", Credentials: tt.creds}); err != nil {
			t.Fatalf("%s: %d %v", tt.id, status, err)
		}
		if stored, _ := s.store.boxCredentials(tt.id); stored == nil || !slices.Equal(stored, tt.want) {
			t.Fatalf("%s: stored grants = %#v, want %#v", tt.id, stored, tt.want)
		}
	}

	// run: its box takes the same field.
	// The test worker serves no exec stream, so the command fails after the box exists.
	_, _, _ = s.runOnce(ctx, tok, runOnceHTTPRequest{Command: "true", Image: "ubuntu", Egress: "deny", Credentials: []string{}, Keep: true})
	mu.Lock()
	var runBoots int
	for id, p := range boots {
		if len(id) > 4 && id[:4] == "box-" {
			runBoots++
			stored, _ := s.store.boxCredentials(id)
			if stored == nil || len(stored) != 0 || p.Egress != "deny" {
				t.Fatalf("run box %s: grants=%#v egress=%q; want [] and deny", id, stored, p.Egress)
			}
		}
	}
	mu.Unlock()
	if runBoots != 1 {
		t.Fatalf("run made %d boxes", runBoots)
	}

	// fork: a source with no logins gives a fork with none, and that fork can't
	// be widened by asking or by default; a source with logins can't be narrowed.
	if err := s.store.putBox(api.Box{ID: "src-none", Worker: "w1", State: api.BoxRunning, Generation: 1, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("src-none", []string{}); err != nil {
		t.Fatal(err)
	}
	for _, req := range []forkHTTPRequest{{Name: "f-none-default"}, {Name: "f-none", Credentials: []string{}}} {
		if _, _, err := s.forkBoxFromReq(ctx, tok, "src-none", req); err != nil {
			t.Fatalf("%+v: %v", req, err)
		}
		mu.Lock()
		got := forks[req.Name].Credentials
		mu.Unlock()
		if len(got) != 0 {
			t.Fatalf("%s: fork credentials = %#v, want none", req.Name, got)
		}
		if stored, _ := s.store.boxCredentials(req.Name); stored == nil || len(stored) != 0 {
			t.Fatalf("%s: stored grants = %#v, want []", req.Name, stored)
		}
	}
	for _, creds := range [][]string{{"*"}, {"gh"}} {
		if _, status, err := s.forkBoxFromReq(ctx, tok, "src-none", forkHTTPRequest{Name: "widened", Credentials: creds}); err == nil || status != http.StatusBadRequest {
			t.Fatalf("fork widened to %v: status=%d err=%v; want 400", creds, status, err)
		}
	}
	if _, ok := forks["widened"]; ok {
		t.Fatal("a widened fork reached the worker")
	}
	// create's from takes the same rule.
	if _, status, err := s.createBoxFromReq(ctx, tok, createBoxHTTPRequest{ID: "widened2", From: "src-none", Credentials: []string{"gh"}}); err == nil || status != http.StatusBadRequest {
		t.Fatalf("create from widened: status=%d err=%v; want 400", status, err)
	}
	if _, _, err := s.createBoxFromReq(ctx, tok, createBoxHTTPRequest{ID: "from-none", From: "src-none"}); err != nil {
		t.Fatal(err)
	}
	if got := forks["from-none"].Credentials; len(got) != 0 {
		t.Fatalf("create from a no-login box granted %v by default", got)
	}
}
