package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guesttest"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// fakeMachine is a machine that connects as a worker does, has the boxes it
// connected with, and records what it's asked to remove, but for another box
// than the one meant.
type fakeMachine struct {
	id    string
	mu    sync.Mutex
	rms   []string
	has   []api.Box
	fails atomic.Bool // box.rm fails
	onRm  func(call, box, when string)
	busy  sync.Locker // what a removal waits for, as a real machine's does
	lost  bool        // it loses its next connection before it's taken in
	close func()
}

func (m *fakeMachine) removed() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.rms)
}

func (m *fakeMachine) connect(t *testing.T, s *Server, boxes []api.Box, mux rpc.Mux) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	left, right := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Server(right, cfg)
	if err != nil {
		t.Fatal(err)
	}
	m.close = func() { sess.Close() }
	m.mu.Lock()
	m.has = slices.Clone(boxes)
	m.mu.Unlock()
	ok := func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil }
	all := rpc.Mux{
		api.WorkerHello: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return api.Worker{Name: m.id, Class: "intel", CPUs: 8, MemMiB: 16384, Link: api.LinkProtocol, Boxes: boxes}, nil
		},
		api.WorkerSettings: ok, api.WorkerKeys: ok, api.BoxFiles: ok, api.BoxCreated: ok,
		api.BoxExec: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return rpc.ExitCode(0), nil },
		api.BoxRm: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.RemoveParams
			json.Unmarshal(raw, &p)
			if m.fails.Load() {
				return nil, errors.New("busy")
			}
			if m.busy != nil {
				m.busy.Lock()
				defer m.busy.Unlock()
			}
			if m.onRm != nil {
				m.onRm("rm", p.ID, "before")
				defer m.onRm("rm", p.ID, "after")
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			i := slices.IndexFunc(m.has, func(b api.Box) bool { return b.ID == p.ID })
			if i >= 0 && !p.Means(m.has[i]) {
				return nil, nil
			}
			if i >= 0 {
				m.has = slices.Delete(m.has, i, i+1)
			}
			m.rms = append(m.rms, p.ID)
			return nil, nil
		},
	}
	for method, h := range mux {
		all[method] = h
	}
	fakeNetwork(s, all)
	go rpc.Serve(ctx, sess, all, guesttest.Streams(all, nil))
	var before *workerConn
	before, _ = s.worker(m.id)
	go s.AttachWorker(ctx, m.id, m.id, left)
	if m.lost {
		return
	}
	eventually(t, m.id+" didn't connect", func() bool {
		w, err := s.worker(m.id)
		return err == nil && w != before
	})
}

// cutOff is a lead with box x's create begun on w1 and no longer run, as after
// hutchd was killed, and a snapshot of it in the bucket. recorded says the
// machine had answered.
func cutOff(t *testing.T, uid string, recorded bool) (*Server, *bucket.Mem, *api.Store) {
	t.Helper()
	s := newTestServer(t)
	mem := bucket.NewMem()
	s.vault.Store(&vault{bucket: mem})
	if err := s.store.ensureWorker("w1", "w1"); err != nil {
		t.Fatal(err)
	}
	in := intent{id: "create 1", kind: intentCreate, target: "x", worker: "w1", intentData: intentData{UID: uid}}
	if err := s.store.putCreate(in, true); err != nil {
		t.Fatal(err)
	}
	var store *api.Store
	if uid != "" {
		store = s.boxStore("", uid, "")
		if err := (&durable.Store{Bucket: mem}).PutManifest(t.Context(), s.master.EnvironmentKey(store.Environment), durable.ManifestName(store.Prefix, "", 1),
			&durable.Manifest{Created: time.Now(), Box: &durable.BoxInfo{Creating: true}}); err != nil {
			t.Fatal(err)
		}
	}
	if recorded {
		if err := s.store.putBox(api.Box{ID: "x", Worker: "w1", State: api.BoxRunning, Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	return s, mem, store
}

func intentsLeft(t *testing.T, s *Server) []intent {
	t.Helper()
	left, err := s.store.intents()
	if err != nil {
		t.Fatal(err)
	}
	return left
}

func objectsUnder(t *testing.T, mem *bucket.Mem, store *api.Store) int {
	t.Helper()
	objs, err := mem.List(t.Context(), store.Prefix+"/")
	if err != nil {
		t.Fatal(err)
	}
	return len(objs)
}

func gone(t *testing.T, s *Server, box string) {
	t.Helper()
	if b, err := s.store.box(box); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("%s is left: %+v, %v", box, b, err)
	}
}

func TestCutOffCreateIsRemoved(t *testing.T) {
	asleep := func(uid, creating string) api.Box {
		b := api.Box{ID: "x", State: api.BoxAsleep, UID: uid, Creating: creating, Created: time.Now()}
		if uid != "" {
			b.Environment = storageNS("", uid)
		}
		return b
	}
	for name, c := range map[string]struct {
		uid      string
		recorded bool
		reported []api.Box
		other    bool // what's reported is another box, which is left alone
	}{
		"not reported, maybe still starting": {uid: "b-1"},
		"reported, not yet recorded":         {uid: "b-1", reported: []api.Box{asleep("b-1", api.CreatingSetup)}},
		"reported and recorded":              {uid: "b-1", recorded: true, reported: []api.Box{asleep("b-1", api.CreatingSetup)}},
		"a Hutch box, still marked":          {recorded: true, reported: []api.Box{asleep("", api.CreatingSetup)}},
		"another box under the name":         {uid: "b-1", reported: []api.Box{asleep("b-2", "")}, other: true},
		"another box, still being made":      {uid: "b-1", reported: []api.Box{asleep("b-2", api.CreatingSetup)}, other: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, mem, store := cutOff(t, c.uid, c.recorded)
			m := &fakeMachine{id: "w1"}
			m.connect(t, s, c.reported, nil)
			eventually(t, "the intent is left", func() bool { return len(intentsLeft(t, s)) == 0 })
			if store != nil && objectsUnder(t, mem, store) != 0 {
				t.Error("its place in the bucket is left")
			}
			if c.other {
				if len(m.removed()) != 0 {
					t.Fatalf("removed %v", m.removed())
				}
				eventually(t, "the other box wasn't adopted", func() bool { _, err := s.store.box("x"); return err == nil })
				return
			}
			if !slices.Equal(m.removed(), []string{"x"}) {
				t.Fatalf("asked to remove %v", m.removed())
			}
			gone(t, s, "x")
			gone(t, s, "x-returned")
			if err := s.store.putCreate(intent{id: "create 2", kind: intentCreate, target: "x", worker: "w1"}, true); err != nil {
				t.Fatalf("the name isn't free: %v", err)
			}
		})
	}
}

// The machine no longer marks the box, so its create ended and the record of
// that was lost: it's kept, with its place in the bucket.
func TestEndedCreateWhoseRecordWasLostIsKept(t *testing.T) {
	for _, uid := range []string{"b-1", ""} {
		s, mem, store := cutOff(t, uid, true)
		m := &fakeMachine{id: "w1"}
		box := api.Box{ID: "x", State: api.BoxAsleep, UID: uid, Environment: storageNS("", uid), Created: time.Now()}
		m.connect(t, s, []api.Box{box}, nil)
		b, err := s.store.box("x")
		if err != nil || b.Creating != "" || len(intentsLeft(t, s)) != 0 || len(m.removed()) != 0 {
			t.Fatalf("box %+v, %v; intents %+v, removed %v", b, err, intentsLeft(t, s), m.removed())
		}
		if store != nil && objectsUnder(t, mem, store) != 1 {
			t.Error("its place in the bucket was deleted")
		}
	}
}

// A box the lead has no record of at all, still marked, says what was lost.
func TestAdoptedBoxStillBeingCreatedSaysSo(t *testing.T) {
	s := newTestServer(t)
	m := &fakeMachine{id: "w1"}
	m.connect(t, s, []api.Box{{ID: "x", State: api.BoxAsleep, UID: "b-1", Environment: storageNS("", "b-1"), Creating: api.CreatingSetup, Created: time.Now()}}, nil)
	b, err := s.store.box("x")
	if err != nil || len(b.Warnings) != 1 || !strings.Contains(b.Warnings[0], "lost its record") {
		t.Fatalf("%+v, %v", b, err)
	}
}

// Offline, the box shows as being created; lost, the lead's side goes at once.
func TestCutOffCreateOnAMachineThatIsAway(t *testing.T) {
	s, mem, store := cutOff(t, "b-1", true)
	s.settleLost(t.Context())
	if b, err := s.store.box("x"); err != nil || b.Creating != api.CreatingSetup {
		t.Fatalf("offline: %+v, %v", b, err)
	}
	err := s.store.putCreate(intent{id: "create 2", kind: intentCreate, target: "x", worker: "w1"}, true)
	if rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("a second create: %v", err)
	}
	if err := s.store.setWorkerGone("w1"); err != nil {
		t.Fatal(err)
	}
	s.settleLost(t.Context())
	gone(t, s, "x")
	// Its copy is still on the lost machine, which may be added again.
	if left := intentsLeft(t, s); len(left) != 1 || left[0].kind != intentRemove || objectsUnder(t, mem, store) != 0 {
		t.Fatalf("left: %+v, %d objects", left, objectsUnder(t, mem, store))
	}
}

// Looking for what a lost machine left mustn't hold the box of any other: its
// machine, connecting at that moment, would take it in half made.
func TestSettleLostHoldsNoOtherBox(t *testing.T) {
	s := newTestServer(t)
	if err := errors.Join(s.store.ensureWorker("w1", "m1"), s.store.putCreate(intent{id: "c", kind: intentCreate, target: "b", worker: "w1"}, true)); err != nil {
		t.Fatal(err)
	}
	_, release, _ := s.tryHold(t.Context(), "b", holdOpen, "being used")
	defer release()
	done := background(func() error { s.settleLost(t.Context()); return nil })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("it waits for a box whose machine isn't lost")
	}
}

// errorThat runs as an error is put into words, which is just before it's recorded.
type errorThat func()

func (f errorThat) Error() string { f(); return "no such box" }

// A box removed while its network policy fails to be set stays removed, whatever
// is written of it after, and with its machine's next report.
func TestUnsyncedNetworkOfARemovedBox(t *testing.T) {
	s := newTestServer(t)
	s.store.ensureWorker("w1", "m1")
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1"}, rpc.Mux{
		api.BoxSleep: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, errors.New("no such box") },
	}, nil)
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	b := api.Box{ID: "b", Worker: "w1", State: api.BoxRunning, Created: time.Now().UTC()}
	if err := s.store.putBox(b); err != nil {
		t.Fatal(err)
	}
	s.sleepUnsynced(t.Context(), w, b, errorThat(func() { s.store.deleteBox("b", "removed") }))
	s.store.event("b", "network", "written late")
	if _, err := s.store.putReport("w1", []api.BoxReport{{Box: b}}, nil); err != nil {
		t.Fatal(err)
	}
	gone(t, s, "b")
}

// A removal that fails leaves the intent for the next connection, and the box
// isn't adopted meanwhile, from the machine's list or its reports.
func TestCutOffCreateIsTriedAgain(t *testing.T) {
	s, _, _ := cutOff(t, "b-1", false)
	m := &fakeMachine{id: "w1"}
	m.fails.Store(true)
	box := api.Box{ID: "x", State: api.BoxAsleep, UID: "b-1", Environment: storageNS("", "b-1"), Creating: api.CreatingSetup, Created: time.Now()}
	m.connect(t, s, []api.Box{box}, nil)
	if _, err := s.workerMux("w1")[api.WorkerReport](t.Context(), mustJSON(api.Report{Boxes: []api.BoxReport{{Box: box}}}), nil); err != nil {
		t.Fatal(err)
	}
	gone(t, s, "x")
	if !slices.ContainsFunc(intentsLeft(t, s), func(in intent) bool { return in.kind == intentRemove }) {
		t.Fatalf("intents: %+v", intentsLeft(t, s))
	}
	m.fails.Store(false)
	m.connect(t, s, []api.Box{box}, nil)
	eventually(t, "the intent is left", func() bool { return len(intentsLeft(t, s)) == 0 })
	gone(t, s, "x")
}

// The machine's list can be from just before its copy went, over the connection
// it had until then: there is no box to take in.
func TestCutOffCreateGoneSinceTheList(t *testing.T) {
	for _, uid := range []string{"b-1", ""} {
		s, _, _ := cutOff(t, uid, false)
		m := &fakeMachine{id: "w1"}
		m.connect(t, s, nil, nil)
		eventually(t, "the intent is left", func() bool { return len(intentsLeft(t, s)) == 0 })
		box := api.Box{ID: "x", State: api.BoxAsleep, UID: uid, Environment: storageNS("", uid), Creating: api.CreatingSetup, Created: time.Now()}
		m.connect(t, s, []api.Box{box}, nil)
		gone(t, s, "x")
	}
}

// What a build makes is recorded before it starts, and one the lead has lost the
// record of, to a power cut say, goes: the next build isn't refused its name.
func TestBuildCutOffAsItsBoxStarts(t *testing.T) {
	s := newTestServer(t)
	m := &fakeMachine{id: "w1"}
	started := make(chan []intent, 1)
	mux := rpc.Mux{api.BoxBoot: rpc.Typed(func(_ context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
		left, err := s.store.intents()
		if !p.Creating || err != nil {
			t.Errorf("creating %v, %v", p.Creating, err)
		}
		started <- left
		return nil, errors.New("the VM didn't start")
	})}
	m.connect(t, s, nil, mux)
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ensureDefaultTemplate(t.Context(), w, io.Discard); err == nil {
		t.Fatal("the build worked")
	}
	if left := <-started; len(left) != 1 || left[0].kind != intentCreate || left[0].worker != "w1" {
		t.Fatalf("as its box starts: %+v", left)
	}

	// The lead had an earlier box of the name, which made it keep this as -returned.
	if err := errors.Join(s.store.putBox(api.Box{ID: "app-template", Worker: "w1", Created: time.Now()}), s.store.deleteBox("app-template", "removed")); err != nil {
		t.Fatal(err)
	}
	m.connect(t, s, []api.Box{{ID: "app-template", State: api.BoxRunning, Creating: api.CreatingSetup, Created: time.Now()}}, mux)
	eventually(t, "it's still to be removed", func() bool { return len(intentsLeft(t, s)) == 0 })
	if !slices.Contains(m.removed(), "app-template") {
		t.Fatalf("removed %v", m.removed())
	}
	gone(t, s, "app-template")
	gone(t, s, "app-template-returned")
}

// A build's box is on the lead's record, as what it is, before its machine forgets
// that it's being made.
func TestBuildIsRecordedBeforeItsMachineIsTold(t *testing.T) {
	s := newTestServer(t)
	m := &fakeMachine{id: "w1"}
	told := make(chan api.BoxKind, 1)
	m.connect(t, s, nil, rpc.Mux{
		api.BoxBoot: rpc.Typed(func(_ context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
			return api.Box{ID: p.ID, State: api.BoxRunning, Created: time.Now().UTC()}, nil
		}),
		api.BoxCreated: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			if b, err := s.store.box(p.ID); err == nil && b.Creating == "" {
				select {
				case told <- b.Kind:
				default:
				}
			}
			return nil, nil
		}),
	})
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	s.ensureDefaultTemplate(t.Context(), w, io.Discard)
	select {
	case kind := <-told:
		if kind != api.BoxDefault {
			t.Fatalf("recorded as %q", kind)
		}
	default:
		t.Fatal("its machine was never told, or before it was recorded")
	}
}

// A build cut off on a machine that is away doesn't keep the next one waiting.
func TestBuildAfterOneCutOffOnAMachineThatIsAway(t *testing.T) {
	s, _, _ := cutOff(t, "", false)
	if err := s.store.ensureWorker("w2", "w2"); err != nil {
		t.Fatal(err)
	}
	_, _, done, err := s.beginCreate(t.Context(), &newBox{row: buildingTemplate, ForkParams: api.ForkParams{ID: "x"}}, &workerConn{id: "w2"})
	if err != nil {
		t.Fatal(err)
	}
	done()
	if left := intentsLeft(t, s); len(left) != 2 || left[0].kind != intentRemove || left[0].worker != "w1" || left[1].kind != intentCreate || left[1].worker != "w2" {
		t.Fatalf("%+v", left)
	}
}

// A create whose machine stops answering removes what it may have left there,
// whichever comes first: the machine's next connection, or its giving up.
func TestCreateThatLosesItsMachine(t *testing.T) {
	const environment = "github.com/me/app"
	for name, c := range map[string]struct {
		at      string // where the connection is lost
		back    bool   // the machine connects again before the create gives up
		refused bool
		stalls  bool
	}{
		"while starting, gives up first":   {at: api.BoxFork},
		"while starting, connects first":   {at: api.BoxFork, back: true},
		"while starting, says nothing":     {at: api.BoxFork, stalls: true},
		"while setting up, gives up first": {at: api.BoxExec},
		"while setting up, connects first": {at: api.BoxExec, back: true},
		"refused, and asked to be sure":    {at: api.BoxFork, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			if c.stalls {
				defer func(was time.Duration) { bootLimit = was }(bootLimit)
				bootLimit = 100 * time.Millisecond
			}
			s := newTestServer(t)
			m := &fakeMachine{id: "w1"}
			reached, release := make(chan struct{}, 8), make(chan struct{})
			t.Cleanup(func() { close(release) })
			var hung atomic.Bool
			fail := make(chan struct{})
			mux := rpc.Mux{
				api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
					if c.refused {
						return nil, errors.New("no")
					}
					if c.at == api.BoxFork {
						reached <- struct{}{}
						<-release
					}
					return api.Box{ID: p.ID, State: api.BoxRunning, Created: time.Now().UTC()}, nil
				}),
				api.BoxExec: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
					if c.at == api.BoxExec && hung.CompareAndSwap(false, true) {
						reached <- struct{}{}
						select {
						case <-fail:
							return nil, errors.New("the box stopped")
						case <-release:
						}
					}
					return rpc.ExitCode(0), nil
				},
			}
			m.connect(t, s, nil, mux)
			if _, err := s.store.addTestEnvironment(environment, "app"); err != nil {
				t.Fatal(err)
			}
			for _, err := range []error{
				s.store.putBox(api.Box{ID: "app-v1", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}),
				s.store.addTemplate(api.Template{Environment: environment, Version: 1, Box: "app-v1", VCPUs: 1, MemMiB: 1024, Created: time.Now()}),
				s.store.addTemplateBuild(environment, 1, "intel", "app-v1"),
			} {
				if err != nil {
					t.Fatal(err)
				}
			}
			create := background(func() error {
				_, err := s.forkEnvironment(context.Background(), api.ForkParams{ID: "work", Environment: environment, Credentials: []string{"*"}}, api.Box{}, io.Discard, io.Discard)
				return err
			})
			before := m.close
			switch {
			case c.refused:
			default:
				select {
				case <-reached:
				case err := <-create:
					t.Fatalf("the create never got there: %v", err)
				}
				if c.stalls {
					break
				}
				if c.back {
					m.connect(t, s, nil, mux)
				} else {
					s.mu.Lock()
					delete(s.workers, "w1")
					s.mu.Unlock()
				}
				// A command outlasts its connection, so here the setup step fails.
				if c.at == api.BoxExec && !c.back {
					close(fail)
				} else {
					before()
				}
			}
			if err := ends(t, create); err == nil {
				t.Fatal("the create worked")
			}
			if !c.back && !c.stalls && !c.refused {
				if left := intentsLeft(t, s); !slices.ContainsFunc(left, func(in intent) bool { return in.kind == intentRemove && in.target == "work" }) {
					t.Fatalf("intents: %+v", left)
				}
				m.connect(t, s, nil, mux)
			}
			eventually(t, "the intent is left", func() bool { return len(intentsLeft(t, s)) == 0 })
			if asked := slices.Contains(m.removed(), "work"); !asked {
				t.Fatalf("asked to remove %v", m.removed())
			}
			gone(t, s, "work")
			holdsNothing(t, s)
		})
	}
}

// A box whose on-create.sh, or agents' install, hutchd was stopped during is
// kept, usable, and says so.
func TestCutOffOnCreateIsKeptWithAWarning(t *testing.T) {
	for script, want := range map[bool]string{true: "on-create.sh", false: "agents"} {
		s, _, _ := cutOff(t, "b-1", true)
		in := intentsLeft(t, s)[0]
		in.kind, in.Script = intentOnCreate, script
		if err := s.store.updateIntent(in); err != nil {
			t.Fatal(err)
		}
		if b, _ := s.store.box("x"); b.Creating != api.CreatingOnCreate {
			t.Fatalf("before: %q", b.Creating)
		}
		s.warnCutOff()
		s.warnCutOff()
		b, err := s.store.box("x")
		if err != nil || b.Creating != "" || len(b.Warnings) != 1 || !strings.Contains(b.Warnings[0], "hutchd stopped") || !strings.Contains(b.Warnings[0], want) {
			t.Fatalf("after: %+v, %v", b, err)
		}
		if len(intentsLeft(t, s)) != 0 || s.usable(t.Context(), b) != nil {
			t.Fatalf("left: %+v", intentsLeft(t, s))
		}
	}
}

type noDelete struct {
	*bucket.Mem
	fail atomic.Bool
}

func (b *noDelete) Delete(ctx context.Context, key string) error {
	if b.fail.Load() {
		return errors.New("the bucket is down")
	}
	return b.Mem.Delete(ctx, key)
}

// A move whose copy can't be taken back from the bucket keeps its intent, and
// is settled again.
func TestMoveSettledAgain(t *testing.T) {
	s, mem, store, claimed := stoppedClaim(t)
	down := &noDelete{Mem: mem}
	down.fail.Store(true)
	s.vault.Store(&vault{bucket: down})
	if err := s.store.setWorkerGone("w-dst"); err != nil {
		t.Fatal(err)
	}
	connect(t, s, "w-src", []api.Box{{ID: "x", State: api.BoxAsleep, Environment: "p", UID: "b-x", Generation: 3}})
	eventually(t, "the claim isn't given up", func() bool { return claimRows(t, s) == 0 })
	if !hasManifest(t, mem, store, claimed.Owner, 3) {
		t.Fatal("the bucket isn't down")
	}
	if owner, gen, err := s.latestSnapshot(t.Context(), store); err != nil || owner != "" || gen != 4 {
		t.Fatalf("the newest snapshot while the claim's copy is there: %q %d %v", owner, gen, err)
	}
	down.fail.Store(false)
	s.finishRemovals(t.Context())
	if hasManifest(t, mem, store, claimed.Owner, 3) {
		t.Fatal("not taken back the second time")
	}
}

// A destination's copy that was used is the box, though its source is there: it's
// recorded, and the source's old copy goes.
func TestMoveWhoseCopyWasUsed(t *testing.T) {
	for name, state := range map[string]api.BoxState{"awake": api.BoxRunning, "saved since": api.BoxAsleep} {
		t.Run(name, func(t *testing.T) {
			s, _, _, claimed := stoppedClaim(t)
			gen := map[api.BoxState]int{api.BoxRunning: 3, api.BoxAsleep: 4}[state]
			connect(t, s, "w-dst", []api.Box{{ID: "x", State: state, Owner: claimed.Owner, Environment: "p", UID: "b-x", Generation: gen}})
			left := intentsLeft(t, s)
			if b, _ := s.store.box("x"); b.Worker != "w-dst" || b.Owner != claimed.Owner || len(left) != 1 || left[0].kind != intentRemove || left[0].worker != "w-src" {
				t.Fatalf("box %+v, intents %+v", b, left)
			}
		})
	}
}

// A box brought back from the bucket after its machine was lost leaves no order
// to remove the lost machine's copy, which may hold newer work.
func TestCutOffRecoveryKeepsTheLostMachinesCopy(t *testing.T) {
	s, mem, _, _ := stoppedClaim(t)
	if err := s.store.setWorkerGone("w-src"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.dropIntent(intentsLeft(t, s)[0].id); err != nil {
		t.Fatal(err)
	}
	store := s.boxStore("p", "b-x", "")
	m := &durable.Manifest{Created: time.Now(), Files: map[string]*durable.File{}}
	if err := (&durable.Store{Bucket: mem}).PutManifest(t.Context(), s.master.EnvironmentKey("p"), durable.ManifestName(store.Prefix, "", 3), m); err != nil && !errors.Is(err, bucket.ErrExists) {
		t.Fatal(err)
	}
	claimed, err := s.claim(t.Context(), "x", store, "", 3, "w-dst")
	if err != nil {
		t.Fatal(err)
	}
	s.live.end(moveID(claimed))
	connect(t, s, "w-dst", []api.Box{{ID: "x", State: api.BoxAsleep, Owner: claimed.Owner, Environment: "p", UID: "b-x", Generation: 3}})
	if b, _ := s.store.box("x"); b.Worker != "w-dst" || len(intentsLeft(t, s)) != 0 {
		t.Fatalf("box %+v, intents %+v", b, intentsLeft(t, s))
	}
}

// A box and an environment can't take the same name, whichever comes first, and
// however close together.
func TestNamesRacedFromBothSides(t *testing.T) {
	s := newTestServer(t)
	if err := s.store.ensureWorker("w1", "w1"); err != nil {
		t.Fatal(err)
	}
	begin := func(box string, own bool) error {
		return s.store.putCreate(intent{id: "create " + box, kind: intentCreate, target: box, worker: "w1"}, own)
	}

	// A create waiting for room, or running, has its name already.
	if err := begin("web-v1", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addEnvironment(api.Environment{Slug: "web"}, true); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("the slug asked for: %v", err)
	}
	if e, err := s.store.addEnvironment(api.Environment{Slug: "web"}, false); err != nil || e.Slug != "web-2" {
		t.Fatalf("a slug made up: %q, %v", e.Slug, err)
	}
	other, err := s.store.addEnvironment(api.Environment{Slug: "other"}, false)
	if err != nil {
		t.Fatal(err)
	}
	other.Slug = "web"
	if err := s.store.updateEnvironment(other); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("a rename onto it: %v", err)
	}
	if err := begin("other-template", true); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("an environment's name for a box: %v", err)
	}
	if err := begin("other-v1", false); err != nil {
		t.Fatalf("an environment's name for its own box: %v", err)
	}

	for i := range 50 {
		slug := "race" + strings.Repeat("x", i)
		var box, env error
		var wg sync.WaitGroup
		wg.Go(func() { box = begin(slug+"-v1", true) })
		wg.Go(func() { _, env = s.store.addEnvironment(api.Environment{Slug: slug}, true) })
		wg.Wait()
		if (box == nil) == (env == nil) {
			t.Fatalf("%s: box %v, environment %v", slug, box, env)
		}
	}
}
