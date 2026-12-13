package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// reported is a box as its worker reports it: the storage namespace as its
// project, and the last part of its prefix as its bucket ID (agent.toAPI).
func reported(b api.Box, st *api.Store) api.Box {
	if st != nil {
		b.Project, b.UID, b.Owner = st.Project, path.Base(st.Prefix), st.Owner
	}
	return b
}

// A box outside a project, however it's made (booted from an image, forked from
// the default template, forked from another box), is stored under a namespace
// of its own: its own key and prefix, handed to the worker before the box is,
// and never shown as its project.
func TestBoxOutsideProjectIsStored(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.vault.Store(&vault{bucket: bucket.NewMem()})
	var (
		mu     sync.Mutex
		stores = map[string]*api.Store{} // what the worker was told for each box
	)
	made := func(id string, st *api.Store) api.Box {
		mu.Lock()
		defer mu.Unlock()
		if st != nil {
			stores[id] = st
		}
		return reported(api.Box{ID: id, State: "running", Image: "base", VCPUs: 2, MemMiB: 2048, Created: time.Now().UTC()}, st)
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Online: true, CPUs: 4, MemMiB: 8192}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return made(p.ID, p.Store), nil
		},
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			return made(p.ID, p.Store), nil
		},
	}, nil)
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}

	boot := func(p api.BootParams) api.Box {
		t.Helper()
		raw, _ := json.Marshal(p)
		res, err := s.bootBox(ctx, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.(api.Box)
	}
	fork := func(p api.ForkParams) api.Box {
		t.Helper()
		p.Credentials = []string{"*"}
		raw, _ := json.Marshal(p)
		res, err := s.forkBox(ctx, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.(api.Box)
	}
	boxes := []api.Box{
		boot(api.BootParams{ID: "img", Image: "alpine", VCPUs: 2, MemMiB: 2048}),
		boot(api.BootParams{ID: "dflt", Image: api.DefaultImage, Agents: true, VCPUs: 2, MemMiB: 2048}),
		fork(api.ForkParams{Source: "img", ID: "copy"}),
	}

	namespaces, prefixes, uids := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, b := range boxes {
		if b.Project != "" {
			t.Errorf("%s: project %q, want none: the namespace isn't a project", b.ID, b.Project)
		}
		got, err := s.store.box(b.ID)
		if err != nil || got.Project != "" || !strings.HasPrefix(got.UID, "b-") {
			t.Fatalf("%s: stored as %+v, %v; want no project and its own bucket ID", b.ID, got, err)
		}
		ns := boxNSPrefix + got.UID
		st, err := s.storeOf(got)
		if err != nil || st.Project != ns || st.Prefix != s.projectPrefix(ns)+"/boxes/"+got.UID {
			t.Fatalf("%s: storeOf = %+v, %v; want namespace %s", b.ID, st, err, ns)
		}
		if told := stores[b.ID]; told == nil || *told != *st {
			t.Errorf("%s: the worker was told %+v, want %+v", b.ID, told, st)
		}
		s.mu.Lock()
		hosted := w.projects[ns]
		s.mu.Unlock()
		if !hosted {
			t.Errorf("%s: the worker wasn't given the key of %s", b.ID, ns)
		}
		namespaces[ns], prefixes[st.Prefix], uids[got.UID] = true, true, true
		// Reports map the namespace back to no project.
		if m, _ := s.store.meta(b.ID); m.project != "" || m.uid != got.UID {
			t.Errorf("%s: meta %+v", b.ID, m)
		}
	}
	if len(namespaces) != 3 || len(prefixes) != 3 || len(uids) != 3 {
		t.Fatalf("namespaces %v, prefixes %v, uids %v: want one of each per box", namespaces, prefixes, uids)
	}
	var keys []durable.Key
	for ns := range namespaces {
		keys = append(keys, s.master.ProjectKey(ns))
	}
	if keys[0] == keys[1] || keys[1] == keys[2] || keys[0] == keys[2] {
		t.Fatal("two boxes share a key")
	}

	// The worker is sent each namespace's key, and can read only those it hosts.
	p, err := s.workerSettings(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	for ns := range namespaces {
		if k := s.master.ProjectKey(ns); string(p.Keys[ns]) != string(k[:]) {
			t.Errorf("the worker's key for %s is %x, want its own", ns, p.Keys[ns])
		}
	}
	mine, other := boxes[0], boxes[1]
	gm, _ := s.store.box(mine.ID)
	go2, _ := s.store.box(other.ID)
	sm, _ := s.storeOf(gm)
	so, _ := s.storeOf(go2)
	if !s.readable(sm.Prefix+"/"+durable.ManifestName("", "", 1), map[string]bool{sm.Project: true}) ||
		s.readable(so.Prefix+"/"+durable.ManifestName("", "", 1), map[string]bool{sm.Project: true}) {
		t.Error("a worker hosting one box's namespace can read another's snapshots")
	}
}

// storedAnywhere is a box outside a project, asleep on worker, with generation
// gen in the bucket under its own namespace.
func storedAnywhere(t *testing.T, s *Server, mem *bucket.Mem, id, worker string, gen int) *api.Store {
	t.Helper()
	if err := s.store.putBox(api.Box{ID: id, Worker: worker, State: "asleep", Generation: gen, VCPUs: 2, MemMiB: 4096, Class: "intel", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta(id, boxMeta{uid: "b-" + id}); err != nil {
		t.Fatal(err)
	}
	store := s.boxStore("", "b-"+id, "")
	m := &durable.Manifest{Created: time.Now(), Files: map[string]*durable.File{}}
	if err := (&durable.Store{Bucket: mem}).PutManifest(t.Context(), s.master.ProjectKey(store.Project), durable.ManifestName(store.Prefix, "", gen), m); err != nil {
		t.Fatal(err)
	}
	return store
}

// Removing a machine moves its boxes outside projects, warm, through the bucket;
// a box made before they were stored stops the drain, saying why.
func TestDrainMovesBoxesOutsideProjects(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mem := bucket.NewMem()
	s.vault.Store(&vault{bucket: mem})
	info := func(name string) api.Worker {
		return api.Worker{Name: name, Class: "intel", CPUs: 8, MemMiB: 16384}
	}
	var (
		mu       sync.Mutex
		restores = map[string]api.RestoreParams{}
	)
	serveWorker(t, s, "w-src", info("src"), rpc.Mux{})
	serveWorker(t, s, "w-dst", info("dst"), rpc.Mux{api.BoxRestore: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
		var p api.RestoreParams
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		restores[p.ID] = p
		mu.Unlock()
		return reported(api.Box{ID: p.ID, State: "asleep", Generation: p.Generation}, &p.Store), nil
	}})
	storedAnywhere(t, s, mem, "x", "w-src", 3)
	storedAnywhere(t, s, mem, "y", "w-src", 2)

	if r, err := s.move(ctx, "x", moveOpts{to: "dst"}, io.Discard, io.Discard); err != nil || r.Kind != "warm" || r.To != "dst" {
		t.Fatalf("move of a box outside a project: %+v, %v", r, err)
	}
	rm := func(id string) error {
		_, err := s.workerRm(ctx, mustJSON(api.IDParams{ID: id}), nil)
		return err
	}
	if err := rm("w-src"); err != nil {
		t.Fatalf("rm of a machine with a box outside a project: %v", err)
	}
	for id, gen := range map[string]int{"x": 3, "y": 2} {
		b, err := s.store.box(id)
		if err != nil || b.Worker != "w-dst" || b.Project != "" {
			t.Fatalf("%s after the drain: %+v, %v", id, b, err)
		}
		p := restores[id]
		if p.Generation != gen || p.Store.Project != boxNSPrefix+"b-"+id || p.Store.Owner == "" {
			t.Errorf("%s restored as %+v, want generation %d of namespace %s%s at a new ownership number", id, p, gen, boxNSPrefix, "b-"+id)
		}
	}
	dst, _ := s.worker("w-dst")
	s.mu.Lock()
	hosted := dst.projects[boxNSPrefix+"b-x"] && dst.projects[boxNSPrefix+"b-y"]
	s.mu.Unlock()
	if !hosted {
		t.Error("the new machine wasn't given the boxes' keys before they were restored on it")
	}

	// One made before this has no place in the bucket yet.
	for _, id := range []string{"x", "y"} {
		if err := s.store.deleteBox(id, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.putBox(api.Box{ID: "old", Worker: "w-dst", State: "asleep", Generation: 1, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := rm("w-dst"); err == nil || !strings.Contains(err.Error(), "old") || !strings.Contains(err.Error(), "isn't stored in the bucket yet") {
		t.Fatalf("rm with an unstored box on the machine: %v", err)
	}
}

// What a worker reports as a box's project is its storage namespace; the lead
// keeps no project for a box outside one, and adopts a namespace only for the
// box's own, with a snapshot in it sealed by its key.
func TestReconcileBoxNamespaces(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mem := bucket.NewMem()
	s.vault.Store(&vault{bucket: mem})
	var (
		mu      sync.Mutex
		renames []api.RenameParams
	)
	serveWorker(t, s, "w-old", api.Worker{ID: "w-old", Name: "old", Online: true}, rpc.Mux{
		api.BoxRename: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.RenameParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			renames = append(renames, p)
			mu.Unlock()
			return reported(api.Box{ID: p.NewID, State: "asleep"}, p.Store), nil
		},
	})
	if err := s.store.ensureWorker("w-new", "new"); err != nil {
		t.Fatal(err)
	}
	w, _ := s.worker("w-old")

	// "known" is the lead's already; "stale" is on w-new at a higher ownership
	// number than w-old's copy.
	if err := s.store.putBox(api.Box{ID: "known", Worker: "w-old", State: "asleep", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("known", boxMeta{uid: "b-known"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "stale", Worker: "w-new", State: "asleep", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("stale", boxMeta{uid: "b-stale"}); err != nil {
		t.Fatal(err)
	}
	s.store.setOwner("stale", "1.9")
	// Snapshots: "backed" is its own, "victim" is another box's.
	for _, uid := range []string{"b-backed", "b-victim"} {
		st := s.boxStore("", uid, "")
		m := &durable.Manifest{Created: time.Now(), Box: &durable.BoxInfo{}, Files: map[string]*durable.File{}}
		if err := (&durable.Store{Bucket: mem}).PutManifest(ctx, s.master.ProjectKey(st.Project), durable.ManifestName(st.Prefix, "", 1), m); err != nil {
			t.Fatal(err)
		}
	}
	ns := func(uid string) string { return boxNSPrefix + uid }
	report := []api.Box{
		{ID: "known", State: "asleep", Project: ns("b-known"), UID: "b-known"},
		{ID: "backed", State: "asleep", Project: ns("b-backed"), UID: "b-backed"},
		{ID: "unbacked", State: "asleep", Project: ns("b-unbacked"), UID: "b-unbacked"},
		{ID: "thief", State: "asleep", Project: ns("b-victim"), UID: "b-thief"},
		{ID: "stale", State: "asleep", Project: ns("b-stale-old"), UID: "b-stale-old", Owner: "1.5"},
	}
	keep, _ := s.reconcile(ctx, w, report)
	byID := map[string]api.Box{}
	for _, b := range keep {
		byID[b.ID] = b
		if b.Project != "" {
			t.Errorf("%s is kept in project %q: a namespace isn't one", b.ID, b.Project)
		}
	}
	for id, uid := range map[string]string{"known": "b-known", "backed": "b-backed", "unbacked": "", "thief": ""} {
		if _, ok := byID[id]; !ok {
			t.Errorf("%s isn't kept", id)
		}
		if m, _ := s.store.meta(id); m.uid != uid || m.project != "" {
			t.Errorf("%s: meta %+v, want bucket ID %q and no project", id, m, uid)
		}
	}
	if b, err := s.store.box("backed"); err != nil || b.Worker != "w-old" {
		t.Errorf("a box with its own snapshot wasn't adopted: %+v, %v", b, err)
	}

	// The stale copy is kept asleep as a new box with a namespace of its own.
	r, ok := byID["stale-returned"]
	if !ok || len(renames) != 1 {
		t.Fatalf("stale copy: kept %v, renames %+v", byID, renames)
	}
	st := renames[0].Store
	m, _ := s.store.meta(r.ID)
	if st == nil || m.uid == "" || m.uid == "b-stale-old" || m.uid == "b-stale" || m.project != "" ||
		st.Project != ns(m.uid) || st.Prefix != s.projectPrefix(ns(m.uid))+"/boxes/"+m.uid {
		t.Errorf("the returned copy got store %+v, meta %+v; want its own namespace", st, m)
	}
}

// A box outside a project made before they were stored is given its place in the
// bucket by its worker when the lead sees it asleep, once, and the worker is
// sent the key. A worker too old for the call leaves it as it was.
func TestBackUnstoredBoxes(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.vault.Store(&vault{bucket: bucket.NewMem()})
	var (
		mu    sync.Mutex
		calls []api.SetStoreParams
	)
	serveWorker(t, s, "w-new", api.Worker{ID: "w-new", Name: "new", Online: true}, rpc.Mux{
		api.BoxSetStore: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.SetStoreParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			calls = append(calls, p)
			mu.Unlock()
			return reported(api.Box{ID: p.ID, State: "asleep", Generation: 2}, &p.Store), nil
		},
	})
	serveWorker(t, s, "w-old", api.Worker{ID: "w-old", Name: "old", Online: true}, rpc.Mux{})
	for id, worker := range map[string]string{"a": "w-new", "b": "w-old"} {
		if err := s.store.putBox(api.Box{ID: id, Worker: worker, State: "asleep", Generation: 2, Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}

	asleep := api.Box{State: "asleep"}
	known := api.Box{State: "asleep", Kind: api.BoxWork}
	for name, c := range map[string]struct {
		known, reported api.Box
		want            bool
	}{
		"asleep, unstored":   {known, asleep, true},
		"archived":           {known, api.Box{State: "archived"}, true},
		"running":            {known, api.Box{State: "running"}, false},
		"the worker has one": {known, api.Box{State: "asleep", UID: "b-1"}, false},
		"the lead has one":   {api.Box{Kind: api.BoxWork, UID: "b-1"}, asleep, false},
		"in a project":       {api.Box{Kind: api.BoxWork, Project: "p"}, asleep, false},
		"a template":         {api.Box{Kind: api.BoxTemplate}, asleep, false},
		"the default":        {api.Box{Kind: api.BoxDefault}, asleep, false},
		"a template version": {api.Box{Kind: api.BoxVersion}, asleep, false},
	} {
		if got := needsStore(c.known, c.reported); got != c.want {
			t.Errorf("needsStore for %s = %v, want %v", name, got, c.want)
		}
	}

	// Reports of the box asleep give it a place once, however many arrive.
	report := func(worker, id string) {
		t.Helper()
		raw, _ := json.Marshal(api.Report{Boxes: []api.BoxReport{{Box: api.Box{ID: id, State: "asleep", Generation: 2}}}})
		if _, err := s.workerMux(worker)[api.WorkerReport](ctx, raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		report("w-new", "a")
		report("w-old", "b")
	}
	deadline := time.Now().Add(5 * time.Second)
	var m boxMeta
	for time.Now().Before(deadline) {
		if m, _ = s.store.meta("a"); m.uid != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.HasPrefix(m.uid, "b-") || m.project != "" {
		t.Fatalf("the box wasn't given a bucket ID: %+v", m)
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	ns := boxNSPrefix + m.uid
	if len(calls) != 1 || calls[0].ID != "a" || calls[0].Store.Project != ns || calls[0].Store.Prefix != s.projectPrefix(ns)+"/boxes/"+m.uid {
		t.Fatalf("the worker was asked %+v, want one call for a, with namespace %s", calls, ns)
	}
	a, _ := s.store.box("a")
	if st, err := s.storeOf(a); err != nil || *st != calls[0].Store {
		t.Errorf("storeOf(a) = %+v, %v; want %+v", st, err, calls[0].Store)
	}
	nw, _ := s.worker("w-new")
	s.mu.Lock()
	hosted := nw.projects[ns]
	s.mu.Unlock()
	if !hosted {
		t.Error("the worker wasn't given the new key")
	}
	// The old worker refused the call: nothing was recorded, and the box can't move yet.
	if m, _ := s.store.meta("b"); m.uid != "" {
		t.Errorf("a box on a worker too old for it got bucket ID %q", m.uid)
	}
	if b, _ := s.store.box("b"); b.UID != "" {
		if _, err := s.storeOf(b); err == nil {
			t.Error("storeOf accepted a box with no place")
		}
	}
}

// Removing a box outside a project deletes its snapshots, and what its namespace
// left: its record in the bucket and the key its worker was given.
func TestRemoveBoxOutsideProject(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mem := bucket.NewMem()
	s.vault.Store(&vault{bucket: mem})
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "a", Online: true}, rpc.Mux{
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
	})
	store := storedAnywhere(t, s, mem, "x", "w1", 2)
	s.projectRecord(ctx, store.Project)
	w, _ := s.worker("w1")
	s.mu.Lock()
	w.projects[store.Project] = true
	s.mu.Unlock()
	if _, err := mem.Head(ctx, s.projectPrefix(store.Project)+"/id"); err != nil {
		t.Fatalf("the namespace has no record: %v", err)
	}

	s.store.setOwner("x", "1.4")
	if err := s.removeBox(ctx, "x"); err != nil {
		t.Fatal(err)
	}
	if left, _ := mem.List(ctx, store.Prefix+"/"); len(left) != 0 {
		t.Errorf("snapshots left in the bucket: %v", left)
	}
	if _, err := mem.Head(ctx, s.projectPrefix(store.Project)+"/id"); err == nil {
		t.Error("the namespace's record is still in the bucket")
	}
	s.mu.Lock()
	hosted := w.projects[store.Project]
	s.mu.Unlock()
	if hosted {
		t.Error("the worker still has the removed box's key")
	}
	if owner, ok := s.store.deleted("b-x"); !ok || owner != "1.4" {
		t.Errorf("the removed box's bucket ID and ownership number were kept as %q, %v", owner, ok)
	}
}

// A typed refusal undoes the namespace granted before boot or fork. An untyped
// failure may mean the worker made the box but its reply was lost: keep its
// namespace so later backups still have their record.
func TestFailedCreateNamespace(t *testing.T) {
	for _, kind := range []string{"boot", "default", "fork"} {
		for _, failure := range []string{"refused", "canceled", "failed boot"} {
			t.Run(kind+"/"+failure, func(t *testing.T) {
				wantRecord := failure != "refused"
				s := newTestServer(t)
				mem := bucket.NewMem()
				s.vault.Store(&vault{bucket: mem})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var store *api.Store
				fail := func(st *api.Store) (any, error) {
					store = st
					if _, err := mem.Head(t.Context(), s.projectPrefix(st.Project)+"/id"); err != nil {
						t.Errorf("no record before worker refused create: %v", err)
					}
					if failure == "canceled" {
						cancel()
						return nil, context.Canceled
					}
					if failure == "failed boot" {
						return nil, errors.New("guest failed to start")
					}
					return nil, rpc.Errorf(rpc.NotFound, "no box %q", "probe")
				}
				serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", CPUs: 4, MemMiB: 8192}, rpc.Mux{
					api.BoxBoot: rpc.Typed(func(_ context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
						if p.ID == "probe" {
							return fail(p.Store)
						}
						return api.Box{ID: p.ID, State: api.BoxRunning, Created: time.Now()}, nil
					}),
					api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
						return fail(p.Store)
					}),
				}, nil)
				var err error
				if kind == "fork" {
					if err := s.store.putBox(api.Box{ID: "source", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}); err != nil {
						t.Fatal(err)
					}
					_, err = s.forkBox(ctx, mustJSON(api.ForkParams{ID: "probe", Source: "source", Credentials: []string{"*"}}), nil)
				} else {
					_, err = s.bootBox(ctx, mustJSON(api.BootParams{ID: "probe", Agents: kind == "default", VCPUs: 1, MemMiB: 1024}), nil)
				}
				if err == nil || store == nil {
					t.Fatalf("create = %v, store = %+v; want a failed worker call", err, store)
				}
				if !wantRecord && rpc.KindOf(err) != rpc.NotFound {
					t.Fatalf("no box error lost its kind: %v", err)
				}
				checkRecord := func() {
					t.Helper()
					_, err := mem.Head(t.Context(), s.projectPrefix(store.Project)+"/id")
					if wantRecord && err != nil {
						t.Errorf("uncertain create lost its id record: %v", err)
					} else if !wantRecord && !errors.Is(err, bucket.ErrNotFound) {
						t.Errorf("refused create left its id record: %v", err)
					}
				}
				checkRecord()
				if _, cached := s.recorded.Load(store.Project); cached != wantRecord {
					t.Errorf("record cached = %v, want %v", cached, wantRecord)
				}
				w, _ := s.worker("w1")
				s.mu.Lock()
				hosted := w.projects[store.Project]
				s.mu.Unlock()
				if hosted != wantRecord {
					t.Errorf("namespace granted = %v, want %v", hosted, wantRecord)
				}
				// A settings refresh preserves the same decision about the record.
				if _, err := s.workerSettings(t.Context(), w); err != nil {
					t.Fatal(err)
				}
				checkRecord()
			})
		}
	}
}
