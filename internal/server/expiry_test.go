package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A ttl at creation becomes an expiry on the box; a bad one creates nothing.
func TestBoxTTLRecordsExpiry(t *testing.T) {
	s := newTestServer(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 32, MemMiB: 65536}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, Created: time.Now().UTC()}, nil
		},
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxFiles:        func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
	}, nil)
	boot := func(id, ttl string) (api.Box, error) {
		raw, _ := json.Marshal(api.BootParams{ID: id, Image: "base", TTL: ttl})
		res, err := s.boxBoot(t.Context(), raw, nil)
		if err != nil {
			return api.Box{}, err
		}
		return res.(api.Box), nil
	}

	before := time.Now()
	b, err := boot("short", "90m")
	if err != nil {
		t.Fatal(err)
	}
	if b.Expires == nil || b.Expires.Before(before.Add(90*time.Minute)) || b.Expires.After(time.Now().Add(90*time.Minute)) {
		t.Fatalf("created box expires %v, want 90m from now", b.Expires)
	}
	if got, err := s.store.box("short"); err != nil || got.Expires == nil || !got.Expires.Equal(*b.Expires) {
		t.Fatalf("stored box = %+v, %v; want the same expiry", got, err)
	}
	if b, err := boot("forever", ""); err != nil || b.Expires != nil {
		t.Fatalf("a box without a ttl = %+v, %v; want no expiry", b, err)
	}

	// The same through POST /v1/boxes, and the spec says so.
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	body := wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", admin.Secret, map[string]any{"id": "api", "image": "base", "ttl": "2h"}), http.StatusCreated, "create with ttl")
	var created api.Box
	if err := json.Unmarshal(body, &created); err != nil || created.Expires == nil || time.Until(*created.Expires) < time.Hour {
		t.Fatalf("created = %s, %v; want an expiry about 2h out", body, err)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", admin.Secret, map[string]any{"id": "api-bad", "image": "base", "ttl": "soon"}), http.StatusBadRequest, "create with a bad ttl")
	if spec := wantStatus(t, doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/openapi.json", "", nil), http.StatusOK, "spec"); !strings.Contains(string(spec), `"ttl"`) {
		t.Fatal("the OpenAPI spec doesn't describe ttl")
	}

	for _, ttl := range []string{"soon", "-1h", "0s"} {
		if _, err := boot("bad-"+ttl, ttl); rpc.KindOf(err) != rpc.Invalid {
			t.Fatalf("ttl %q: %v, want invalid", ttl, err)
		}
		if _, err := s.store.box("bad-" + ttl); err == nil {
			t.Fatalf("ttl %q: a box was created", ttl)
		}
	}
}

// The sweep removes expired boxes, running or asleep, from their worker and
// with their snapshots, and leaves the rest. The expiry survives a restart and
// the database copy a handover sends.
func TestExpiredBoxesAreRemoved(t *testing.T) {
	s := newTestServer(t)
	mem := bucket.NewMem()
	s.vault.Store(&vault{bucket: mem})
	var (
		mu      sync.Mutex
		removed []string
	)
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "m1"}, rpc.Mux{
		api.BoxRm: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			removed = append(removed, p.ID)
			mu.Unlock()
			return nil, nil
		},
	})
	past, future := time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	prefixes := map[string]string{}
	add := func(id string, state api.BoxState, expires *time.Time) {
		t.Helper()
		if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: state, Class: "intel", Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.putMeta(id, boxMeta{environment: "p", kind: api.BoxWork, uid: "b-" + id}); err != nil {
			t.Fatal(err)
		}
		store := s.boxStore("p", "b-"+id, "")
		prefixes[id] = store.Prefix
		m := &durable.Manifest{Created: time.Now(), Files: map[string]*durable.File{}}
		if err := (&durable.Store{Bucket: mem}).PutManifest(t.Context(), s.master.EnvironmentKey("p"), durable.ManifestName(store.Prefix, "", 1), m); err != nil {
			t.Fatal(err)
		}
		if expires != nil {
			if err := s.store.setBoxExpiry(id, *expires); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("running-old", api.BoxRunning, &past)
	add("asleep-old", api.BoxAsleep, &past)
	add("not-yet", api.BoxRunning, &future)
	add("no-ttl", api.BoxAsleep, nil)

	// The expiry is in the store a restarted lead opens, and in the copy a
	// handover sends.
	copied, err := s.handoverCopy(t.Context(), "w1", "127.0.0.1", 2)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "handover.db"), copied, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "handover.db"), filepath.Join(s.cfg.Dir, "hutch.db")} {
		st, err := openStore(path, s.master.Derive("user-layer"))
		if err != nil {
			t.Fatal(err)
		}
		if b, err := st.box("running-old"); err != nil || b.Expires == nil || b.Expires.Unix() != past.Unix() {
			t.Fatalf("%s: running-old = %+v, %v; want its expiry kept", filepath.Base(path), b, err)
		}
		st.close()
	}

	s.removeExpired(t.Context())

	mu.Lock()
	slices.Sort(removed)
	mu.Unlock()
	if !slices.Equal(removed, []string{"asleep-old", "running-old"}) {
		t.Fatalf("removed from the worker: %v", removed)
	}
	for id, want := range map[string]bool{"running-old": false, "asleep-old": false, "not-yet": true, "no-ttl": true} {
		if _, err := s.store.box(id); (err == nil) != want {
			t.Fatalf("box %s kept = %v, want %v", id, err == nil, want)
		}
		objs, _ := mem.List(t.Context(), prefixes[id]+"/")
		if (len(objs) > 0) != want {
			t.Fatalf("box %s has %d snapshot objects, want kept = %v", id, len(objs), want)
		}
	}
}

// A fork's ttl is its own: without one it has no expiry even when its source
// does; with one, the sweep removes the fork and leaves the source. A bad ttl
// is refused before a running source is checkpointed.
func TestForkTTL(t *testing.T) {
	s := newTestServer(t)
	s.vault.Store(&vault{bucket: bucket.NewMem()})
	var (
		mu                    sync.Mutex
		snaps, forks, removed []string
	)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", Online: true, CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxSnapshot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			snaps = append(snaps, p.ID)
			mu.Unlock()
			return api.Box{ID: p.ID, State: api.BoxRunning, Generation: 2, Created: time.Now().UTC()}, nil
		},
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			forks = append(forks, p.ID)
			mu.Unlock()
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: "base", Created: time.Now().UTC()}, nil
		},
		api.BoxRm: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			removed = append(removed, p.ID)
			mu.Unlock()
			return nil, nil
		},
	}, nil)
	if err := s.store.putBox(api.Box{ID: "src", Worker: "w1", State: api.BoxRunning, Generation: 1, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	recordOpen(t, s, "src")
	if err := s.store.setBoxExpiry("src", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	admin := &api.APIToken{Scopes: []string{"admin"}}

	plain, _, err := s.forkBoxFromReq(t.Context(), admin, "src", forkHTTPRequest{Name: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.store.box("plain"); plain.Expires != nil || got.Expires != nil {
		t.Fatalf("fork without ttl expires %v (stored %v); want none, not its source's", plain.Expires, got.Expires)
	}

	before := time.Now()
	short, _, err := s.forkBoxFromReq(t.Context(), admin, "src", forkHTTPRequest{Name: "short", TTL: "30m", VCPUs: 1})
	if err != nil {
		t.Fatal(err)
	}
	if short.Expires == nil || short.Expires.Before(before.Add(30*time.Minute)) || short.Expires.After(time.Now().Add(30*time.Minute)) {
		t.Fatalf("fork with ttl 30m expires %v", short.Expires)
	}

	mu.Lock()
	nSnaps, nForks := len(snaps), len(forks)
	mu.Unlock()
	if _, status, err := s.forkBoxFromReq(t.Context(), admin, "src", forkHTTPRequest{Name: "bad", TTL: "soon"}); status != http.StatusBadRequest || err == nil {
		t.Fatalf("fork with a bad ttl: status %d, %v; want 400", status, err)
	}
	mu.Lock()
	if len(snaps) != nSnaps || len(forks) != nForks {
		t.Fatalf("a fork with a bad ttl reached the worker: snapshots %v, forks %v", snaps, forks)
	}
	mu.Unlock()

	// hutch_fork_box takes the same ttl.
	srv := mcpserver.New(&tokenMCPBackend{s: s, tok: admin}, "test")
	out, _ := srv.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hutch_fork_box","arguments":{"box":"src","name":"viamcp","ttl":"2h"}}}`))
	if got, err := s.store.box("viamcp"); err != nil || got.Expires == nil || time.Until(*got.Expires) < time.Hour {
		t.Fatalf("hutch_fork_box with ttl 2h: %s; stored %+v, %v", out, got, err)
	}

	// Once its ttl passes, the sweep removes the fork and nothing else.
	if err := s.store.setBoxExpiry("short", time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	s.removeExpired(t.Context())
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(removed, []string{"short"}) {
		t.Fatalf("removed %v, want only short", removed)
	}
	for id, want := range map[string]bool{"src": true, "plain": true, "viamcp": true, "short": false} {
		if _, err := s.store.box(id); (err == nil) != want {
			t.Fatalf("box %s kept = %v, want %v", id, err == nil, want)
		}
	}
}

// A create with a ttl whose caller gives up while it waits for room still
// finishes on hutchd's lifetime, and the box it makes carries the expiry.
func TestCreateTTLSurvivesCallerLeaving(t *testing.T) {
	s := newTestServer(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 32, MemMiB: 65536}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			src, _ := s.store.box(p.Source)
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: src.Image, VCPUs: src.VCPUs, MemMiB: src.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
	}, nil)
	// The machine's default template exists already, so the create only waits
	// for room.
	raw, _ := json.Marshal(api.BootParams{ID: "warm", Agents: true})
	if _, err := s.boxBoot(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "hog", Worker: "w1", State: api.BoxRunning, VCPUs: 2, MemMiB: 65536, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	caller, leave := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, _, _, err := s.createBoxIdempotent(caller, &api.APIToken{Scopes: []string{"admin"}}, "", createBoxHTTPRequest{ID: "late", TTL: "10m"})
		done <- err
	}()
	// The create is queued for room; its caller loses patience.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var n int
		_ = s.store.readDB.QueryRow(`SELECT COUNT(*) FROM events WHERE box_id = ? AND kind = 'queued'`, "late").Scan(&n)
		if n > 0 {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("the create never queued")
		}
	}
	leave()
	if err := <-done; err == nil {
		t.Fatal("the caller that left got an answer")
	}
	// Room frees up; the create finishes without its caller.
	if err := s.store.putBox(api.Box{ID: "hog", Worker: "w1", State: api.BoxAsleep, VCPUs: 2, MemMiB: 65536, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if b, err := s.store.box("late"); err == nil {
			if b.Expires == nil {
				t.Fatalf("box %s finished without the expiry its create asked for", b.ID)
			}
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("no box and no failure: %v", err)
		}
	}
}

// A box made with a ttl has its expiry from the moment it exists, counted from
// then and not from when the create began, so the setup after it, and a lead
// that stops during it, never leave it without one.
func TestCreatedBoxHasExpiryAtOnce(t *testing.T) {
	s := newTestServer(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: "base", Created: time.Now().UTC()}, nil
		},
	}, nil)
	s.mu.Lock()
	w := s.workers["w1"]
	s.mu.Unlock()
	ctx := context.WithValue(t.Context(), pendingExpiryKey{}, pendingExpiry{"mine", time.Hour})
	for _, id := range []string{"other", "mine"} {
		if _, err := s.callForBox(ctx, w, api.BoxBoot, api.BootParams{ID: id, Image: "base"}); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := s.store.box("other"); b.Expires != nil {
		t.Fatalf("a box the create didn't ask for got an expiry: %v", b.Expires)
	}
	b, err := s.store.box("mine")
	if err != nil {
		t.Fatal(err)
	}
	if b.Expires == nil || time.Until(*b.Expires) < 59*time.Minute || time.Until(*b.Expires) > time.Hour {
		t.Fatalf("expires = %v, want an hour from now", b.Expires)
	}
}
