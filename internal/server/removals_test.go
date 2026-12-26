package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// deleting is a lead with box x, outside environments, on machine w1, which
// isn't connected, and its snapshot in the bucket.
type deleting struct {
	t    *testing.T
	s    *Server
	down *noDelete // the bucket, whose deletes can fail
	at   *api.Store
	m    *fakeMachine
}

func newDeleting(t *testing.T) *deleting {
	t.Helper()
	d := &deleting{t: t, s: newTestServer(t), down: &noDelete{Mem: bucket.NewMem()}, m: &fakeMachine{id: "w1"}}
	d.s.vault.Store(&vault{bucket: d.down})
	for _, id := range []string{"w1", "w2", "w3"} {
		if err := d.s.store.ensureWorker(id, id); err != nil {
			t.Fatal(err)
		}
	}
	d.at = storedAnywhere(t, d.s, d.down.Mem, "x", "w1", 1)
	d.s.environmentRecord(t.Context(), d.at.Environment)
	return d
}

// onMachine is box id as a machine has it.
func onMachine(id, environment, uid, owner string) api.Box {
	return api.Box{ID: id, State: api.BoxAsleep, Environment: environment, UID: uid, Owner: owner, Generation: 1, Class: "intel", Created: time.Now()}
}

func (d *deleting) x() api.Box { return onMachine("x", d.at.Environment, "b-x", "") }

// restart is the lead killed and started again on what it had on disk.
func (d *deleting) restart() {
	d.t.Helper()
	d.s.mu.Lock()
	for _, w := range d.s.workers {
		w.sess.Close()
	}
	d.s.mu.Unlock()
	s, err := New(Config{Dir: d.s.cfg.Dir})
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() { s.keyProxy.Shutdown(); s.store.close() })
	s.vault.Store(&vault{bucket: d.down})
	d.s = s
}

func (d *deleting) rm(id string) string {
	d.t.Helper()
	r, err := d.s.boxRm(d.t.Context(), mustJSON(api.RmParams{ID: id, Force: true}), rpc.NewOutWriters(io.Discard, io.Discard))
	if err != nil {
		d.t.Fatal(err)
	}
	return r.(api.RmResult).Pending
}

func (d *deleting) objects() int {
	d.t.Helper()
	objs, err := d.down.List(d.t.Context(), durable.EnvironmentsPrefix)
	if err != nil {
		d.t.Fatal(err)
	}
	return len(objs)
}

// allGone waits until nothing is left to do, and says what is there all the same.
func (d *deleting) allGone(machines ...*fakeMachine) {
	d.t.Helper()
	eventually(d.t, "something is left to do", func() bool { return len(intentsLeft(d.t, d.s)) == 0 })
	for _, m := range machines {
		m.mu.Lock()
		if len(m.has) != 0 {
			d.t.Errorf("%s still has %+v", m.id, m.has)
		}
		m.mu.Unlock()
	}
	if n := d.objects(); n != 0 {
		d.t.Errorf("%d objects are left in the bucket", n)
	}
	if boxes, err := d.s.store.boxes(); err != nil || len(boxes) != 0 {
		d.t.Errorf("the lead has %+v, %v", boxes, err)
	}
}

// A lead killed after any step of a delete finishes it when it's back.
func TestDeleteKilledAfterEachStep(t *testing.T) {
	for name, c := range map[string]struct{ machine, bucket bool }{
		"decided":                 {},
		"removed on the machine":  {machine: true},
		"gone from the bucket":    {bucket: true},
		"both, neither one noted": {machine: true, bucket: true},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDeleting(t)
			d.down.fail.Store(true)
			if said := d.rm("x"); !strings.Contains(said, "w1 is offline") || !strings.Contains(said, "the bucket still has") {
				t.Fatalf("the answer says %q", said)
			}
			gone(t, d.s, "x")
			d.down.fail.Store(false)
			has := []api.Box{d.x()}
			if c.machine {
				has = nil
			}
			if c.bucket {
				if err := d.s.deletePrefix(t.Context(), d.s.environmentPrefix(d.at.Environment)); err != nil {
					t.Fatal(err)
				}
			}
			d.restart()
			d.m.connect(t, d.s, has, nil)
			d.s.finishRemovals(t.Context())
			d.allGone(d.m)
		})
	}
}

// With its machine and the bucket there, the answer means all of it is free.
func TestDeleteWaitsForItsMachine(t *testing.T) {
	d := newDeleting(t)
	release := make(chan struct{})
	d.m.connect(t, d.s, []api.Box{d.x()}, rpc.Mux{api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
		<-release
		return nil, nil
	}})
	done := background(func() error {
		if said := d.rm("x"); said != "" {
			return errors.New(said)
		}
		return nil
	})
	eventually(t, "x is left", func() bool { _, err := d.s.store.box("x"); return rpc.KindOf(err) == rpc.NotFound })
	waits(t, done)
	close(release)
	if err := ends(t, done); err != nil {
		t.Fatal(err)
	}
	d.allGone()
}

// Whichever comes first, the machine's connection or the delete's giving up on it.
func TestDeleteWhileItsMachineConnects(t *testing.T) {
	t.Run("it connects first", func(t *testing.T) {
		d := newDeleting(t)
		d.m.fails.Store(true)
		d.m.connect(t, d.s, []api.Box{d.x()}, nil)
		if said := d.rm("x"); !strings.Contains(said, "w1 hasn't removed its copy of x (busy)") || !strings.Contains(said, "every minute") {
			t.Fatalf("the answer says %q", said)
		}
		d.m.fails.Store(false)
		d.s.finishRemovals(t.Context())
		d.allGone(d.m)
	})
	t.Run("the delete gives up first", func(t *testing.T) {
		d := newDeleting(t)
		d.rm("x")
		d.m.connect(t, d.s, []api.Box{d.x()}, nil)
		d.allGone(d.m)
	})
	// Its list is from before the delete, which went over the connection it had.
	t.Run("between its list and its being taken in", func(t *testing.T) {
		d := newDeleting(t)
		if err := errors.Join(d.s.store.deleteBox("x", "removed"), d.s.store.syncWorkerBoxes("w1", []api.Box{d.x()}, nil)); err != nil {
			t.Fatal(err)
		}
		gone(t, d.s, "x")
	})
}

func TestDeleteWithTheBucketDown(t *testing.T) {
	d := newDeleting(t)
	d.m.connect(t, d.s, []api.Box{d.x()}, nil)
	d.down.fail.Store(true)
	if said := d.rm("x"); !strings.Contains(said, "the bucket still has snapshots of x (the bucket is down)") {
		t.Fatalf("the answer says %q", said)
	}
	for range 3 {
		d.s.finishRemovals(t.Context())
	}
	if left := intentsLeft(t, d.s); len(left) != 1 || left[0].kind != intentPurge {
		t.Fatalf("left %+v", left)
	}
	if _, err := d.down.Head(t.Context(), d.s.environmentPrefix(d.at.Environment)+"/id"); err != nil {
		t.Fatalf("the ID that opens what's left went first: %v", err)
	}
	d.down.fail.Store(false)
	d.s.finishRemovals(t.Context())
	d.allGone(d.m)
}

// A deleted box's manifests that never go keep no chunks.
func TestCollectionWithADeleteUnfinished(t *testing.T) {
	d := newDeleting(t)
	ctx := t.Context()
	st := &durable.Store{Bucket: d.down}
	if err := st.Init(ctx); err != nil {
		t.Fatal(err)
	}
	k := d.s.master.EnvironmentKey(d.at.Environment)
	name := durable.ManifestName(d.at.Prefix, "", 2)
	// One the collection can't even open.
	if err := d.down.Put(ctx, name, []byte("torn"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetManifest(ctx, k, name); err == nil {
		t.Fatal("it opens")
	}
	if _, err := d.s.gc(ctx); err == nil {
		t.Fatal("before the delete, a manifest that can't be read must stop the collection")
	}
	d.down.fail.Store(true)
	d.rm("x")
	r, err := d.s.gc(ctx)
	if err != nil || r.Manifests != 0 {
		t.Fatalf("read %d manifests, %v", r.Manifests, err)
	}
}

// A cut-off move's copy of a snapshot doesn't count as the box's newest.
func TestPruningSparesABoxWithACutOffMove(t *testing.T) {
	s, mem, store, claimed := stoppedClaim(t)
	moves := intentsLeft(t, s)
	if _, err := pruneBoxSnapshots(t.Context(), mem, 1, false, moves); err != nil {
		t.Fatal(err)
	}
	if !hasManifest(t, mem, store, "", 4) || hasManifest(t, mem, store, "", 3) || !hasManifest(t, mem, store, claimed.Owner, 3) {
		t.Fatal("the box's own newest snapshot, 4, isn't the one kept")
	}
}

// The key's record of a box the lead never had goes once it's old, if nothing is
// stored with it.
func TestCollectionTakesAForgottenBoxsRecord(t *testing.T) {
	d := newDeleting(t)
	ctx := t.Context()
	st := &durable.Store{Bucket: d.down}
	if err := st.Init(ctx); err != nil {
		t.Fatal(err)
	}
	d.s.environmentRecord(ctx, storageNS("", "b-forgotten"))
	d.s.environmentRecord(ctx, "env_gone")
	left := func(grace time.Duration, uid string) bool {
		if _, err := d.s.pruneTemplates(ctx, st, false, grace, map[string]durable.Key{}); err != nil {
			t.Fatal(err)
		}
		_, err := d.down.Head(ctx, d.s.environmentPrefix(storageNS("", uid))+"/id")
		return err == nil
	}
	if !left(time.Hour, "b-forgotten") {
		t.Fatal("a new one went: its box may still be being made")
	}
	_, err := d.down.Head(ctx, d.s.environmentPrefix("env_gone")+"/id")
	if err != nil {
		t.Fatal(err)
	}
	if left(0, "b-forgotten") || !left(0, "b-x") {
		t.Fatal("it's left, or that of a box the lead has went")
	}
	if _, err := d.down.Head(ctx, d.s.environmentPrefix("env_gone")+"/id"); err == nil {
		t.Fatal("that of an environment that's gone is left")
	}
}

// Nothing written of a box after its delete brings it back.
func TestLateEventsLeaveADeletedBoxDeleted(t *testing.T) {
	d := newDeleting(t)
	d.m.connect(t, d.s, []api.Box{d.x()}, nil)
	d.rm("x")
	d.s.store.event("x", "network", "written late")
	report := func() {
		if _, err := d.s.workerMux("w1")[api.WorkerReport](t.Context(), mustJSON(api.Report{Boxes: []api.BoxReport{{Box: d.x()}}}), nil); err != nil {
			t.Fatal(err)
		}
	}
	report()
	gone(t, d.s, "x")
	d.restart()
	d.s.store.event("x", "network", "and later")
	report()
	gone(t, d.s, "x")
	d.allGone(d.m)
}

// The name is free at once, and what's left of the old box is never the new one.
func TestNameUsedAgainAfterADelete(t *testing.T) {
	again := func(d *deleting, worker string) api.Box {
		b := onMachine("x", storageNS("", "b-2"), "b-2", "")
		if err := errors.Join(d.s.store.putCreate(intent{id: "c", kind: intentCreate, target: "x", worker: worker}, true), d.s.store.dropIntent("c")); err != nil {
			d.t.Fatal(err)
		}
		b.Worker = worker
		if err := errors.Join(d.s.store.putBox(b), d.s.store.putMeta("x", boxMeta{uid: "b-2"})); err != nil {
			d.t.Fatal(err)
		}
		return b
	}
	t.Run("on another machine", func(t *testing.T) {
		d := newDeleting(t)
		d.rm("x")
		m2 := &fakeMachine{id: "w2"}
		m2.connect(t, d.s, []api.Box{again(d, "w2")}, nil)
		d.m.connect(t, d.s, []api.Box{d.x()}, nil)
		eventually(t, "the old copy is left", func() bool { return len(intentsLeft(t, d.s)) == 0 })
		if b, err := d.s.store.box("x"); err != nil || b.Worker != "w2" || b.UID != "b-2" || len(m2.removed()) != 0 || !slices.Equal(d.m.removed(), []string{"x"}) {
			t.Fatalf("%+v, %v; removed on w2 %v, on w1 %v", b, err, m2.removed(), d.m.removed())
		}
	})
	t.Run("on the same machine", func(t *testing.T) {
		d := newDeleting(t)
		d.m.fails.Store(true)
		d.m.connect(t, d.s, []api.Box{d.x()}, nil)
		d.rm("x")
		w, _ := d.s.worker("w1")
		if err := d.s.clearName(t.Context(), w, "x"); err == nil {
			t.Fatal("a box was let in over one that couldn't be removed")
		}
		d.m.fails.Store(false)
		if err := d.s.clearName(t.Context(), w, "x"); err != nil || !slices.Equal(d.m.removed(), []string{"x"}) {
			t.Fatalf("%v, removed %v", err, d.m.removed())
		}
		again(d, "w1")
		d.s.finishRemovals(t.Context())
		if b, err := d.s.store.box("x"); err != nil || b.UID != "b-2" || len(d.m.removed()) != 1 {
			t.Fatalf("%+v, %v, removed %v", b, err, d.m.removed())
		}
	})
}

// A box the lead has no record of deleting is never deleted, nor one that has
// become newer than the one deleted.
func TestUnknownBoxesAreKept(t *testing.T) {
	d := newDeleting(t)
	d.rm("x")
	newer := d.x()
	newer.Owner = "2.1"
	other := onMachine("other", storageNS("", "b-other"), "b-other", "")
	renamed := func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
		var p api.RenameParams
		json.Unmarshal(raw, &p)
		return onMachine(p.NewID, p.Store.Environment, "b-new", ""), nil
	}
	d.m.connect(t, d.s, []api.Box{newer, other}, rpc.Mux{api.BoxRename: renamed})
	for _, id := range []string{"other", "x-returned"} {
		if _, err := d.s.store.box(id); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
	gone(t, d.s, "x")
	if len(d.m.removed()) != 0 {
		t.Fatalf("removed %v", d.m.removed())
	}
}

// A version goes with its builds and every copy, that of a machine that is away
// once it's back, and its environment can be deleted meanwhile.
func TestDeleteAVersionCopiedOnThreeMachines(t *testing.T) {
	d := newDeleting(t)
	d.rm("x")
	d.m.connect(t, d.s, nil, nil)
	eventually(t, "x is left", func() bool { return len(intentsLeft(t, d.s)) == 0 })
	const env = "env_a"
	if _, err := d.s.store.addEnvironment(api.Environment{ID: env, Slug: "app"}, false); err != nil {
		t.Fatal(err)
	}
	for v, id := range []string{1: "app-v1", 2: "app-v2"} {
		if id == "" {
			continue
		}
		if err := errors.Join(
			d.s.store.putBox(api.Box{ID: id, Worker: "w1", State: api.BoxAsleep, Class: "intel", Created: time.Now()}),
			d.s.store.putMeta(id, boxMeta{environment: env, kind: api.BoxVersion, uid: fmt.Sprint("b-v", v)}),
			d.s.store.addTemplate(api.Template{Environment: env, Version: v, Box: id, Created: time.Now()}),
			d.down.Put(t.Context(), d.s.versionStore(env, fmt.Sprint("b-v", v)).Prefix+"/0000000001", []byte("x"), false),
		); err != nil {
			t.Fatal(err)
		}
	}
	for _, w := range []string{"w2", "w3"} {
		in := intent{id: "copy " + w, kind: intentCopy, target: "app-v1", worker: w}
		if err := d.s.store.putIntent(in); err != nil {
			t.Fatal(err)
		}
		// w3's copy has yet to be recorded.
		if w == "w2" {
			if err := d.s.store.copied(in); err != nil {
				t.Fatal(err)
			}
		}
	}
	v1 := onMachine("app-v1", env, "b-v1", "")
	m2, m3 := &fakeMachine{id: "w2"}, &fakeMachine{id: "w3"}
	d.m.connect(t, d.s, []api.Box{v1, onMachine("app-v2", env, "b-v2", "")}, nil)
	m2.connect(t, d.s, []api.Box{v1}, nil)

	still, err := d.s.removeTemplateVersion(t.Context(), api.TemplateRmParams{Environment: env, Version: 1})
	if err != nil || still != "w3 is offline: its copy of app-v1 is removed when it connects again" {
		t.Fatalf("%q, %v", still, err)
	}
	if !slices.Equal(d.m.removed(), []string{"x", "app-v1"}) || !slices.Equal(m2.removed(), []string{"app-v1"}) {
		t.Fatalf("removed on w1 %v, on w2 %v", d.m.removed(), m2.removed())
	}
	if err := d.s.store.copied(intent{id: "copy w3", kind: intentCopy, target: "app-v1", worker: "w3"}); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("a copy that ended after the delete: %v", err)
	}
	w, err := d.s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	d.s.hostEnvironment(t.Context(), w, env)
	d.s.recorded.Delete(env) // as when the bucket was down for it
	if _, err := d.s.environmentRm(t.Context(), mustJSON(api.EnvironmentParams{Environment: env}), nil); err != nil {
		t.Fatal(err)
	}
	// Its key's record isn't written again with the machine's next settings.
	d.s.sendWorkerSettings(t.Context(), w)
	d.restart()
	m3.connect(t, d.s, []api.Box{v1}, nil)
	d.allGone(d.m, m2, m3)
}

// All of a delete is decided or none of it.
func TestDeleteIsOneTransaction(t *testing.T) {
	d := newDeleting(t)
	storedAnywhere(t, d.s, d.down.Mem, "y", "w2", 1)
	boom := errors.New("boom")
	if _, err := d.s.removeBoxes(t.Context(), []string{"y", "x"}, func(*sql.Tx) ([]intent, error) { return nil, boom }); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	for _, id := range []string{"x", "y"} {
		if _, err := d.s.store.box(id); err != nil {
			t.Error(err)
		}
	}
	if left := intentsLeft(t, d.s); len(left) != 0 {
		t.Fatalf("left %+v", left)
	}
	holdsNothing(t, d.s)
}

// A lost machine added again, under a new ID, still has the old one's copies.
func TestDeletedBoxesOfALostMachine(t *testing.T) {
	d := newDeleting(t)
	if err := d.s.store.setWorkerGone("w1"); err != nil {
		t.Fatal(err)
	}
	if said := d.rm("x"); said != "" {
		t.Fatalf("a delete waits for a machine that's gone for good: %q", said)
	}
	template := onMachine("hutch-default-w1", durable.SharedPrefix+"b-t", "b-t", "")
	building := onMachine("hutch-default-w0", "", "", "")
	again := &fakeMachine{id: "w9"}
	again.connect(t, d.s, []api.Box{d.x(), template, building}, nil)
	d.allGone(again)
}

func TestDoctorListsOverdueRemovals(t *testing.T) {
	d := newDeleting(t)
	d.rm("x")
	if out, err := d.s.overdueRemovals(time.Now()); err != nil || len(out) != 0 {
		t.Fatalf("at once: %v, %v", out, err)
	}
	later := time.Now().Add(6 * time.Minute)
	if out, err := d.s.overdueRemovals(later); err != nil || len(out) != 1 || !strings.HasPrefix(out[0], "x on w1 since ") {
		t.Fatalf("later: %v, %v", out, err)
	}
	if err := d.s.store.setWorkerGone("w1"); err != nil {
		t.Fatal(err)
	}
	if out, err := d.s.overdueRemovals(later); err != nil || len(out) != 0 {
		t.Fatalf("its machine is gone for good: %v, %v", out, err)
	}
}

func TestRemovalMeans(t *testing.T) {
	b := onMachine("x", "p", "b-1", "1.2")
	b.Generation = 3
	with := func(f func(*api.Box)) api.Box { c := b; f(&c); return c }
	for name, c := range map[string]struct {
		p    api.RemoveParams
		b    api.Box
		want bool
	}{
		"the box":                   {api.RemoveParams{ID: "x", Environment: "p", UID: "b-1", Owner: "1.2"}, b, true},
		"an older copy":             {api.RemoveParams{ID: "x", Environment: "p", UID: "b-1", Owner: "1.3"}, b, true},
		"a newer copy":              {api.RemoveParams{ID: "x", Environment: "p", UID: "b-1", Owner: "1.1"}, b, false},
		"another box":               {api.RemoveParams{ID: "x", Environment: "p", UID: "b-2", Owner: "1.2"}, b, false},
		"another environment's":     {api.RemoveParams{ID: "x", Environment: "q", UID: "b-1", Owner: "1.2"}, b, false},
		"a moved copy":              {api.RemoveParams{ID: "x", UID: "b-1", Owner: "1.2", Gen: 3}, b, true},
		"a moved copy, saved since": {api.RemoveParams{ID: "x", UID: "b-1", Owner: "1.2", Gen: 2}, b, false},
		"a moved copy, awake":       {api.RemoveParams{ID: "x", UID: "b-1", Owner: "1.2", Gen: 3}, with(func(b *api.Box) { b.State = api.BoxRunning }), false},
		"stored nowhere":            {api.RemoveParams{ID: "x"}, with(func(b *api.Box) { b.UID = "" }), true},
		"being made":                {api.RemoveParams{ID: "x", Creating: true}, with(func(b *api.Box) { b.UID, b.Creating = "", api.CreatingSetup }), true},
		"made":                      {api.RemoveParams{ID: "x", Creating: true}, with(func(b *api.Box) { b.UID = "" }), false},
	} {
		if got := c.p.Means(c.b); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func (d *deleting) must(errs ...error) {
	d.t.Helper()
	if err := errors.Join(errs...); err != nil {
		d.t.Fatal(err)
	}
}

// environment is one with these boxes on w1, and its key's record in the bucket.
func (d *deleting) environment(boxes map[string]api.BoxKind) string {
	d.t.Helper()
	const env = "env_a"
	_, err := d.s.store.addEnvironment(api.Environment{ID: env, Slug: "app"}, false)
	d.must(err)
	for id, kind := range boxes {
		uid := ""
		if kind == api.BoxWork {
			uid = "b-" + id
		} else if kind == api.BoxVersion {
			uid = "b-" + strings.TrimPrefix(id, "app-")
		}
		d.must(d.s.store.putBox(api.Box{ID: id, Worker: "w1", State: api.BoxAsleep, Class: "intel", Generation: 1, Created: time.Now()}),
			d.s.store.putMeta(id, boxMeta{environment: env, kind: kind, uid: uid}))
		if v, ok := strings.CutPrefix(id, "app-v"); ok && !strings.Contains(v, "-") {
			n, err := strconv.Atoi(v)
			d.must(err, d.s.store.addTemplate(api.Template{Environment: env, Version: n, Box: id, Created: time.Now()}))
		}
	}
	d.s.environmentRecord(d.t.Context(), env)
	return env
}

func (d *deleting) snapshot(at *api.Store) (name string) {
	d.t.Helper()
	name = durable.ManifestName(at.Prefix, at.Owner, 1)
	d.must((&durable.Store{Bucket: d.down}).PutManifest(d.t.Context(), d.s.master.EnvironmentKey(at.Environment), name, &durable.Manifest{Created: time.Now()}))
	return name
}

func (d *deleting) stored(name string) bool {
	_, err := d.down.Head(d.t.Context(), name)
	return err == nil
}

func renames(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.RenameParams
	json.Unmarshal(raw, &p)
	return onMachine(p.NewID, p.Store.Environment, path.Base(p.Store.Prefix), ""), nil
}

// A box brought back from the bucket after w1 was lost, and deleted on w2: w1's
// copy, which may hold work that never got there, comes back under its own name,
// also when w2 is lost with its copy, and however much later.
func TestDeleteLeavesAnotherLostMachinesCopy(t *testing.T) {
	for name, lost := range map[string]bool{"its machine connected": false, "its machine lost too": true} {
		t.Run(name, func(t *testing.T) {
			d := newDeleting(t)
			there := d.x()
			there.Worker, there.Owner = "w2", "1.5"
			d.must(d.s.store.setWorkerGone("w1"), d.s.store.putBox(there), d.s.store.setOwner("x", "1.5"))
			if !lost {
				(&fakeMachine{id: "w2"}).connect(t, d.s, []api.Box{there}, nil)
			}
			d.rm("x")
			if lost {
				d.must(d.s.store.setWorkerGone("w2"))
			}
			d.s.archiveIdle(t.Context())
			_, err := d.s.store.writeDB.Exec(`UPDATE removed_boxes SET removed = ?`, time.Now().AddDate(-5, 0, 0))
			d.must(err)
			d.s.archiveIdle(t.Context())
			again, newer := &fakeMachine{id: "w9"}, d.x()
			newer.Generation = 7
			again.connect(t, d.s, []api.Box{newer}, rpc.Mux{api.BoxRename: renames})
			if len(again.removed()) != 0 {
				t.Fatalf("removed %v", again.removed())
			}
			gone(t, d.s, "x")
			_, err = d.s.store.box("x-returned")
			d.must(err)
		})
	}
}

// never answers a call, until the test ends.
func never(t *testing.T) rpc.Handler {
	end := make(chan struct{})
	t.Cleanup(func() { close(end) })
	return func(context.Context, json.RawMessage, *rpc.Out) (any, error) { <-end; return nil, nil }
}

// A machine that is connected and doesn't answer holds up neither the delete nor
// anything else: not the name, the environment's other versions, nor other deletes.
func TestDeleteOnAMachineThatDoesNotAnswer(t *testing.T) {
	defer func(was time.Duration) { removeLimit = was }(removeLimit)
	removeLimit = 200 * time.Millisecond
	d := newDeleting(t)
	env := d.environment(map[string]api.BoxKind{"app-v1": api.BoxVersion, "app-v2": api.BoxVersion})
	d.m.connect(t, d.s, []api.Box{d.x(), onMachine("app-v1", env, "b-v1", ""), onMachine("app-v2", env, "b-v2", "")}, rpc.Mux{api.BoxRm: never(t)})
	if said := d.rm("x"); !strings.Contains(said, "w1 hasn't removed its copy of x") {
		t.Fatalf("the answer says %q", said)
	}
	if _, err := d.s.removeTemplateVersion(t.Context(), api.TemplateRmParams{Environment: env, Version: 1}); err != nil {
		t.Fatal(err)
	}
	holdsNothing(t, d.s)
	d.must(ends(t, background(func() error {
		_, unpin, err := d.s.selectTemplate(env)
		if err == nil {
			unpin()
		}
		return err
	})))

	// More of its removals than are done at once, with other boxes' to do.
	for i := range 20 {
		d.must(d.s.store.putIntent(intent{id: fmt.Sprint("r", i), kind: intentRemove, target: fmt.Sprint("b", i), worker: "w1", intentData: intentData{UID: "u"}}))
	}
	d.down.fail.Store(true)
	var others []*api.Store
	for i := range 6 {
		id := fmt.Sprint("y", i)
		others = append(others, storedAnywhere(t, d.s, d.down.Mem, id, "w2", 1))
		d.rm(id)
	}
	d.down.fail.Store(false)
	began := time.Now()
	d.s.finishRemovals(t.Context())
	if took := time.Since(began); took > 5*removeLimit {
		t.Fatalf("it took %s", took)
	}
	for _, at := range others {
		if objectsUnder(t, d.down.Mem, at) != 0 {
			t.Fatalf("%s is left", at.Prefix)
		}
	}
}

// The lead's own machine writes to the bucket itself, until its copy is removed:
// a snapshot that lands as it goes, or before a removal that failed is tried
// again, goes too.
func TestPurgeComesAfterTheLastUpload(t *testing.T) {
	for name, fails := range map[string]bool{"as it's removed": false, "after a removal that failed": true} {
		t.Run(name, func(t *testing.T) {
			d := newDeleting(t)
			d.must((&durable.Store{Bucket: d.down}).Init(t.Context()))
			env := d.environment(map[string]api.BoxKind{"y": api.BoxWork})
			at := d.s.boxStore(env, "b-y", "")
			var snapshot string
			var busy atomic.Bool
			busy.Store(fails)
			d.m.connect(t, d.s, []api.Box{onMachine("y", env, "b-y", "")}, rpc.Mux{api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
				if busy.Load() {
					return nil, errors.New("busy")
				}
				time.Sleep(100 * time.Millisecond) // long enough for a purge that doesn't wait
				snapshot = d.snapshot(at)
				return nil, nil
			}})
			if said := d.rm("y"); fails != strings.Contains(said, "go once w1 has removed its copy") {
				t.Fatalf("the answer says %q", said)
			}
			busy.Store(false)
			d.s.finishRemovals(t.Context())
			if left := intentsLeft(t, d.s); len(left) != 0 || d.stored(snapshot) {
				t.Fatalf("left %+v; the snapshot is stored: %v", left, d.stored(snapshot))
			}
		})
	}
}

// Nothing comes back into an environment that's gone: its purge, still to be
// done, would take a box that did.
func TestReturnedBoxOfADeletedEnvironment(t *testing.T) {
	d := newDeleting(t)
	env := d.environment(map[string]api.BoxKind{"y": api.BoxWork})
	d.must(d.s.lose(t.Context(), api.Worker{ID: "w1", Name: "w1"}, rpc.NewOutWriters(io.Discard, io.Discard)))
	d.down.fail.Store(true)
	_, err := d.s.environmentRm(t.Context(), mustJSON(api.EnvironmentParams{Environment: env}), nil)
	d.must(err)
	(&fakeMachine{id: "w9"}).connect(t, d.s, []api.Box{onMachine("y", env, "b-y", ""), onMachine("z", env, "b-z", "")}, rpc.Mux{api.BoxRename: renames})
	var snapshots []string
	for _, id := range []string{"y-returned", "z-returned"} { // the lead never had z
		b, err := d.s.store.box(id)
		d.must(err)
		at, err := d.s.storeOf(b)
		d.must(err)
		if b.Environment != "" {
			t.Errorf("%s is in %s", id, b.Environment)
		}
		snapshots = append(snapshots, d.snapshot(at))
	}
	d.down.fail.Store(false)
	d.s.finishRemovals(t.Context())
	for _, name := range snapshots {
		if !d.stored(name) {
			t.Errorf("%s, of a box the lead has, was deleted", name)
		}
	}
}

// A box made while an environment's delete waits for its template box refuses it.
func TestEnvironmentDeleteWithABoxMadeMeanwhile(t *testing.T) {
	d := newDeleting(t)
	env := d.environment(map[string]api.BoxKind{"app-template": api.BoxTemplate})
	_, release, err := d.s.hold(t.Context(), "app-template", holdOpen, "being built", nil)
	d.must(err)
	done := background(func() error {
		_, err := d.s.environmentRm(t.Context(), mustJSON(api.EnvironmentParams{Environment: env}), nil)
		return err
	})
	waits(t, done)
	d.must(d.s.store.putBox(api.Box{ID: "y", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}), d.s.store.putMeta("y", boxMeta{environment: env, uid: "b-y"}))
	snapshot := d.snapshot(d.s.boxStore(env, "b-y", ""))
	release()
	if err := ends(t, done); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("the delete: %v", err)
	}
	for _, id := range []string{"y", "app-template"} {
		if _, err := d.s.store.box(id); err != nil {
			t.Error(err)
		}
	}
	if _, err := d.s.store.environment(env); err != nil || !d.stored(snapshot) {
		t.Fatalf("the environment: %v; y's snapshot is stored: %v", err, d.stored(snapshot))
	}
}

// A copy of a version isn't begun once the version is gone.
func TestCopyOfAVersionDeletedMeanwhile(t *testing.T) {
	d := newDeleting(t)
	env := d.environment(map[string]api.BoxKind{"app-v1": api.BoxVersion})
	d.snapshot(d.s.versionStore(env, "b-v1"))
	v, err := d.s.store.latestTemplate(env)
	d.must(err)
	asked, goOn := make(chan struct{}, 9), make(chan struct{})
	var ready, restored atomic.Bool
	m2 := &fakeMachine{id: "w2"}
	m2.connect(t, d.s, nil, rpc.Mux{
		api.WorkerSettings: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			if ready.Load() {
				asked <- struct{}{}
				<-goOn
			}
			return nil, nil
		},
		api.BoxRestore: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { restored.Store(true); return nil, nil },
	})
	ready.Store(true)
	w, err := d.s.worker("w2")
	d.must(err)
	done := background(func() error { return d.s.copyVersion(t.Context(), w, v, "app-v1", io.Discard) })
	<-asked
	ready.Store(false)
	_, err = d.s.environmentRm(t.Context(), mustJSON(api.EnvironmentParams{Environment: env}), nil)
	d.must(err)
	close(goOn)
	if err := ends(t, done); err == nil || restored.Load() {
		t.Fatalf("the copy: %v, restored %v", err, restored.Load())
	}
}

// A removed version is known again by what its machine calls it.
func TestRemovedVersionIsRemembered(t *testing.T) {
	d := newDeleting(t)
	env := d.environment(map[string]api.BoxKind{"app-v1": api.BoxVersion})
	d.must(d.s.store.deleteBox("app-v1", "removed"))
	if !d.s.store.removed(onMachine("app-v1", env, "b-v1", "")) {
		t.Fatal("it's a box the lead never had")
	}
}

// A new box isn't taken for one removed before that had its name.
func TestNewBoxUnderARemovedName(t *testing.T) {
	d := newDeleting(t)
	d.must(d.s.store.putBox(api.Box{ID: "y", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}), d.s.store.deleteBox("y", "removed"))
	d.m.connect(t, d.s, []api.Box{d.x(), onMachine("y", storageNS("", "b-new"), "b-new", "")}, nil)
	if _, err := d.s.store.box("y"); err != nil || len(d.m.removed()) != 0 {
		t.Fatalf("%v; removed %v", err, d.m.removed())
	}
}

// An environment's delete and a box on its way in never miss each other: while the
// box is being made, and has no row, the delete is refused, and once it's decided
// nothing is made or recorded there.
func TestEnvironmentDeleteAndABoxOnItsWayIn(t *testing.T) {
	d := newDeleting(t)
	env := d.environment(map[string]api.BoxKind{"app-v1": api.BoxVersion})
	d.must(d.s.store.setBoxCredentials("app-v1", []string{}), d.s.store.addTemplateBuild(env, 1, "intel", "app-v1"))
	rm := func() error {
		_, err := d.s.environmentRm(t.Context(), mustJSON(api.EnvironmentParams{Environment: env}), nil)
		return err
	}
	var during error
	d.m.connect(t, d.s, []api.Box{d.x(), onMachine("app-v1", env, "v1", "")}, rpc.Mux{
		api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
			during = rm()
			return api.Box{ID: p.ID, State: api.BoxAsleep, Class: "intel", Created: time.Now()}, nil
		}),
	})
	_, err := d.s.forkEnvironment(t.Context(), api.ForkParams{ID: "y", Environment: env, Credentials: []string{}}, api.Box{}, io.Discard, io.Discard)
	d.must(err)
	if rpc.KindOf(during) != rpc.Conflict || !strings.Contains(during.Error(), "y is being made in it") {
		t.Fatalf("the delete, as y was being made: %v", during)
	}

	// Cut off on a machine that's away, which may say that it had ended.
	d.rm("y")
	in := intent{id: "cut", kind: intentCreate, target: "z", worker: "w2", intentData: intentData{Environment: env, UID: "b-z"}}
	d.must(d.s.store.putCreate(in, true))
	if err := rm(); rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "z was being made in it on w2") {
		t.Fatalf("the delete, with z cut off: %v", err)
	}
	d.must(d.s.store.dropIntent("cut"), rm())

	if err := d.s.store.putCreate(in, true); !errors.Is(err, errEnvironmentGone) {
		t.Errorf("a create after the delete: %v", err)
	}
	d.must(d.s.store.putBox(api.Box{ID: "late", Worker: "w1", Created: time.Now()}))
	if err := d.s.store.putMeta("late", boxMeta{environment: env}); !errors.Is(err, errEnvironmentGone) {
		t.Errorf("a box recorded there after the delete: %v", err)
	}
}

// A version is recorded with its box, or neither is: a box that is a version of
// nothing can't be deleted.
func TestVersionIsRecordedWithItsBox(t *testing.T) {
	d := newDeleting(t)
	env := d.environment(map[string]api.BoxKind{"app-template": api.BoxTemplate})
	in := intent{id: "p", kind: intentPublish, target: "app-template", worker: "w1", intentData: intentData{Environment: env, UID: "b-v1",
		Publish: &publishing{Template: api.Template{Environment: env, Version: 1, Box: "app-v1"}}}}
	_, err := d.s.store.exec(`CREATE TRIGGER boom BEFORE INSERT ON templates BEGIN SELECT RAISE(ABORT, 'boom'); END`)
	d.must(err, d.s.store.putIntent(in))
	if err := d.s.store.recordVersion(in, api.Box{ID: "app-v1", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatal(err)
	}
	gone(t, d.s, "app-v1")
	if _, err := d.s.store.box("app-template"); err != nil || len(intentsLeft(t, d.s)) != 1 {
		t.Fatal(err, intentsLeft(t, d.s))
	}
}

// Nor do a delete and a box that comes back: it's in the environment, which is
// then refused, before it's given a place there.
func TestEnvironmentDeleteAsABoxReturns(t *testing.T) {
	d := newDeleting(t)
	env := d.environment(map[string]api.BoxKind{"y": api.BoxWork})
	d.must(d.s.lose(t.Context(), api.Worker{ID: "w1", Name: "w1"}, rpc.NewOutWriters(io.Discard, io.Discard)))
	var during error
	(&fakeMachine{id: "w9"}).connect(t, d.s, []api.Box{onMachine("y", env, "b-y", "")}, rpc.Mux{
		api.BoxRename: func(ctx context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			_, during = d.s.environmentRm(ctx, mustJSON(api.EnvironmentParams{Environment: env}), nil)
			return renames(ctx, raw, out)
		}})
	b, err := d.s.store.box("y-returned")
	d.must(err)
	if rpc.KindOf(during) != rpc.Conflict || b.Environment != env {
		t.Fatalf("the delete: %v; y-returned is in %q", during, b.Environment)
	}
}

// The lead's copies of an environment's code go with it, though it's killed, and
// a fetch that was under way leaves none.
func TestMirrorsGoWithTheirEnvironment(t *testing.T) {
	d := newDeleting(t)
	env := d.environment(nil)
	dir := d.s.mirrorDir(env)
	d.must(os.MkdirAll(filepath.Dir(dir), 0o755), os.WriteFile(dir, nil, 0o600), os.Chmod(filepath.Dir(dir), 0o500))
	t.Cleanup(func() { os.Chmod(filepath.Dir(dir), 0o700) })
	if os.Geteuid() == 0 {
		t.Skip("root removes it all the same")
	}
	_, err := d.s.environmentRm(t.Context(), mustJSON(api.EnvironmentParams{Environment: env}), nil)
	d.must(err)
	d.restart()
	d.must(os.Chmod(filepath.Dir(dir), 0o700))
	d.s.finishRemovals(t.Context())
	left := func() bool { _, err := os.Lstat(dir); return err == nil }
	if left() || len(intentsLeft(t, d.s)) != 0 {
		t.Fatalf("its code is left: %v; intents %+v", left(), intentsLeft(t, d.s))
	}
	if _, _, err := d.s.fetchMirror(t.Context(), d.s.mirrorPath(env, "example.com/a/b"), "example.com/a/b"); !errors.Is(err, errEnvironmentGone) || left() {
		t.Fatalf("a fetch for it: %v; its code is left: %v", err, left())
	}
}

// A build cut off on a machine that's away holds on to neither the name of its
// environment, once that's deleted, nor that of its template box.
func TestNamesOfACutOffBuild(t *testing.T) {
	cut := func(t *testing.T) (*deleting, api.Environment) {
		d := newDeleting(t)
		e, err := d.s.store.environment(d.environment(nil))
		d.must(err)
		_, _, _, err = d.s.beginCreate(t.Context(), &newBox{row: buildingTemplate, env: e, ForkParams: api.ForkParams{ID: "app-template"}}, &workerConn{id: "w1"})
		d.must(err)
		d.restart()
		return d, e
	}
	t.Run("its environment's", func(t *testing.T) {
		d, e := cut(t)
		_, err := d.s.environmentRm(t.Context(), mustJSON(api.EnvironmentParams{Environment: e.ID}), nil)
		d.must(err)
		_, err = d.s.store.addEnvironment(api.Environment{Slug: e.Slug}, true)
		d.must(err)
		if left := intentsLeft(t, d.s); !slices.ContainsFunc(left, func(in intent) bool { return in.kind == intentRemove && in.worker == "w1" }) {
			t.Fatalf("nothing removes what w1 may have: %+v", left)
		}
	})
	for _, row := range []boxRow{templateFromScratch, templateFromVersion, buildingTemplate} {
		t.Run(row.name, func(t *testing.T) {
			d, e := cut(t)
			_, _, done, err := d.s.beginCreate(t.Context(), &newBox{row: row, env: e, ForkParams: api.ForkParams{ID: "app-template"}}, &workerConn{id: "w2"})
			d.must(err)
			done()
		})
	}
}

// lostWithNewerWork is x brought back on w2 after w1 was lost, and w1's copy.
func lostWithNewerWork(t *testing.T) (*deleting, api.Box) {
	t.Helper()
	d := newDeleting(t)
	there := d.x()
	there.Worker, there.Owner = "w2", "1.5"
	d.must(d.s.store.setWorkerGone("w1"), d.s.store.putBox(there), d.s.store.setOwner("x", "1.5"),
		d.s.store.recordBoxNetwork("x", keys.EgressDeny, nil, nil, api.InboundProxy))
	return d, d.x()
}

// A lead killed once a machine has set its old copy aside has all it needs to run
// that copy, which may hold the only newer work.
func TestLeadKilledAsACopyIsSetAside(t *testing.T) {
	d, old := lostWithNewerWork(t)
	(&fakeMachine{id: "w9"}).connect(t, d.s, []api.Box{old}, rpc.Mux{api.BoxRename: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
		egress, _, _ := d.s.store.boxNetwork("x-returned")
		meta, err := d.s.store.meta("x-returned")
		if b, berr := d.s.store.box("x-returned"); berr != nil || b.Worker != "w9" || err != nil || meta.uid == "" || egress != keys.EgressDeny {
			t.Errorf("as it's renamed: %+v, %v; %+v, %v; egress %q", b, berr, meta, err, egress)
		}
		return nil, errors.New("the lead is killed")
	}})
}

// A copy deleted while its machine sets it aside stays deleted, on the machine too.
func TestCopyDeletedAsItIsSetAside(t *testing.T) {
	d, old := lostWithNewerWork(t)
	m := &fakeMachine{id: "w9"}
	deleted := make(chan error, 1)
	m.connect(t, d.s, []api.Box{old}, rpc.Mux{api.BoxRename: func(ctx context.Context, raw json.RawMessage, o *rpc.Out) (any, error) {
		go func() {
			_, err := d.s.boxRm(context.WithoutCancel(ctx), mustJSON(api.RmParams{ID: "x-returned", Force: true}), rpc.NewOutWriters(io.Discard, io.Discard))
			deleted <- err
		}()
		select {
		case err := <-deleted:
			t.Errorf("deleted before its machine had it under that name: %v", err)
			deleted <- err
		case <-time.After(100 * time.Millisecond):
		}
		b, err := renames(ctx, raw, o)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.has = []api.Box{b.(api.Box)}
		return b, err
	}})
	d.must(<-deleted)
	d.s.finishRemovals(t.Context())
	if b, err := d.s.store.box("x-returned"); rpc.KindOf(err) != rpc.NotFound || !slices.Contains(m.removed(), "x-returned") {
		t.Fatalf("left %+v, %v; removed on its machine: %v", b, err, m.removed())
	}
}
