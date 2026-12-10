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
		if err := s.store.putMeta(id, boxMeta{project: "p", kind: api.BoxWork, uid: "b-" + id}); err != nil {
			t.Fatal(err)
		}
		store := s.boxStore("p", "b-"+id, "")
		prefixes[id] = store.Prefix
		m := &durable.Manifest{Created: time.Now(), Files: map[string]*durable.File{}}
		if err := (&durable.Store{Bucket: mem}).PutManifest(t.Context(), s.master.ProjectKey("p"), durable.ManifestName(store.Prefix, "", 1), m); err != nil {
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
		st.db.Close()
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
