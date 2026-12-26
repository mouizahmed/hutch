package server

import (
	"context"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A lead restored from a backup has records older than the truth: the machines and the
// bucket say who has a box, and which copy is the newest.

// keeper is a machine whose boxes are what the calls it got made of them.
type keeper struct {
	fakeMachine
	onRestore func(p api.RestoreParams)
	onBoot    func()
}

func (m *keeper) list() []api.Box {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.has)
}

func (m *keeper) named(id string) (api.Box, bool) {
	l := m.list()
	i := slices.IndexFunc(l, func(b api.Box) bool { return b.ID == id })
	if i < 0 {
		return api.Box{}, false
	}
	return l[i], true
}

func (m *keeper) put(old string, b api.Box) api.Box {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.has = append(slices.DeleteFunc(m.has, func(o api.Box) bool { return o.ID == old }), b)
	return b
}

func (m *keeper) join(t *testing.T, s *Server) {
	t.Helper()
	m.connect(t, s, m.list(), rpc.Mux{
		api.BoxRestore: rpc.Typed(func(_ context.Context, p api.RestoreParams, _ *rpc.Out) (any, error) {
			if m.onRestore != nil {
				m.onRestore(p)
			}
			b := onMachine(p.ID, p.Store.Environment, path.Base(p.Store.Prefix), p.Store.Owner)
			b.Generation, b.Uploaded, b.VCPUs, b.MemMiB = p.Generation, p.Generation, 2, 2048
			return m.put(p.ID, b), nil
		}),
		api.BoxBoot: rpc.Typed(func(_ context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
			m.onBoot()
			return m.put(p.ID, api.Box{ID: p.ID, State: api.BoxRunning, Class: "intel", VCPUs: 1, MemMiB: 1024, Created: time.Now(), UID: path.Base(p.Store.Prefix), Environment: p.Store.Environment}), nil
		}),
		api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
			b := api.Box{ID: p.ID, State: api.BoxRunning, Class: "intel", VCPUs: 1, MemMiB: 1024, Created: time.Now()}
			if p.Store != nil {
				b.UID, b.Environment = path.Base(p.Store.Prefix), p.Store.Environment
			}
			return m.put(p.ID, b), nil
		}),
		api.BoxSleep: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			b, _ := m.named(p.ID)
			if b.State == api.BoxRunning {
				b.State, b.Generation = api.BoxAsleep, b.Generation+1
				b.Uploaded = b.Generation
				if v := s.vault.Load(); v != nil {
					name := durable.ManifestName(s.environmentPrefix(b.Environment)+"/boxes/"+b.UID, b.Owner, b.Generation)
					(&durable.Store{Bucket: v.bucket}).PutManifest(context.Background(), s.master.EnvironmentKey(b.Environment), name, &durable.Manifest{Created: time.Now(), Box: &durable.BoxInfo{Image: "img", VCPUs: 1, MemMiB: 1024, Class: "intel"}})
				}
			}
			return m.put(p.ID, b), nil
		}),
		api.BoxWake: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			b, _ := m.named(p.ID)
			b.State = api.BoxRunning
			return m.put(p.ID, b), nil
		}),
		api.BoxRename: rpc.Typed(func(_ context.Context, p api.RenameParams, _ *rpc.Out) (any, error) {
			b, ok := m.named(p.ID)
			if !ok {
				return nil, rpc.Errorf(rpc.NotFound, "no box %q", p.ID)
			}
			b.ID, b.Environment, b.UID, b.Owner = p.NewID, p.Store.Environment, path.Base(p.Store.Prefix), p.Store.Owner
			return m.put(p.ID, b), nil
		}),
	})
}

// two is a lead with x asleep on w1 and in the bucket, and w1 and w2 connected.
func two(t *testing.T) (d *deleting, w1, w2 *keeper) {
	d = newDeleting(t)
	_, err := d.s.store.exec(`UPDATE workers SET linked = 1`)
	d.must(err)
	w1, w2 = &keeper{fakeMachine: fakeMachine{id: "w1"}}, &keeper{fakeMachine: fakeMachine{id: "w2"}}
	x := d.x()
	x.Uploaded = 1
	w1.has = []api.Box{x}
	w1.join(t, d.s)
	w2.join(t, d.s)
	return d, w1, w2
}

// backTo is the lead lost and restored from a backup taken as copyTo wrote older.
func (d *deleting) backTo(older string) {
	d.t.Helper()
	d.s.mu.Lock()
	for _, w := range d.s.workers {
		w.sess.Close()
	}
	d.s.mu.Unlock()
	eventually(d.t, "the machines are connected", func() bool { return len(d.s.connectedWorkers()) == 0 })
	d.s.store.close()
	os.Remove(d.s.store.path + "-wal")
	os.Remove(d.s.store.path + "-shm")
	d.must(os.Rename(older, d.s.store.path))
	d.restart()
	d.must(restored(d.t.Context(), d.s.store, d.down, ""))
}

func snapshotsOf(d *deleting, uid string) (n int) {
	objs, err := d.down.List(d.t.Context(), "")
	d.must(err)
	for _, o := range objs {
		if strings.Contains(o.Key, "/boxes/"+uid+"/") {
			n++
		}
	}
	return n
}

// whereIs fails unless the lead has x on a machine that has it, or on a lost one with
// its snapshot in the bucket.
func whereIs(d *deleting, id, uid string, machines ...*keeper) {
	d.t.Helper()
	b, err := d.s.store.box(id)
	var on []string
	for _, m := range machines {
		for _, h := range m.list() {
			on = append(on, m.id+" has "+h.ID+" "+string(h.State)+" owner "+h.Owner)
		}
	}
	if err != nil {
		d.t.Fatalf("the lead has no %s: %v; machines: %q; %d of its snapshots in the bucket", id, err, on, snapshotsOf(d, uid))
	}
	for _, m := range machines {
		if _, ok := m.named(id); ok && m.id == b.Worker {
			return
		}
	}
	if lost, _ := d.s.workerLost(b.Worker); lost && snapshotsOf(d, uid) > 0 && len(on) == 0 {
		return
	}
	d.t.Fatalf("the lead has %s on %s (%s, owner %s); machines: %q; %d snapshots", id, b.Worker, b.State, b.Owner, on, snapshotsOf(d, uid))
}

// cutCreate is x, whose create the restored lead has as begun on w1, though it ended
// there and x was then moved to w2 and used.
func cutCreate(t *testing.T) (d *deleting, w1, w2 *keeper) {
	d, w1, w2 = two(t)
	in := intent{id: "create x", kind: intentCreate, target: "x", worker: "w1", intentData: intentData{UID: "b-x"}}
	_, err := d.s.store.exec(intentInsert, in.id, in.kind, in.target, in.worker, in.payload(), time.Now().UTC())
	d.must(err)
	older := path.Join(d.s.cfg.Dir, "older.db")
	d.must(d.s.store.copyTo(t.Context(), older), d.s.store.dropIntentOnDisk(in.id))
	_, err = d.s.move(t.Context(), "x", moveOpts{to: "w2"}, io.Discard, io.Discard)
	d.must(err)
	x, _ := w2.named("x")
	at := d.s.boxStore("", "b-x", x.Owner)
	x.State, x.Generation, x.Uploaded = api.BoxRunning, 2, 2
	w2.put("x", x)
	d.must((&durable.Store{Bucket: d.down}).PutManifest(t.Context(), d.s.master.EnvironmentKey(at.Environment), durable.ManifestName(at.Prefix, at.Owner, 2),
		&durable.Manifest{Created: time.Now(), Box: &durable.BoxInfo{Image: "img", VCPUs: 2, MemMiB: 2048, Class: "intel"}}))
	d.backTo(older)
	return d, w1, w2
}

// Undone, it would take the box's snapshots with it.
func TestCutOffCreateOfABoxThatMoved(t *testing.T) {
	for _, first := range []string{"w1", "w2"} {
		t.Run(first+" connects first", func(t *testing.T) {
			d, w1, w2 := cutCreate(t)
			before := snapshotsOf(d, "b-x")
			if first == "w1" {
				w1.join(t, d.s)
				w2.join(t, d.s)
			} else {
				w2.join(t, d.s)
				w1.join(t, d.s)
			}
			eventually(t, "the intents are left", func() bool { return len(intentsLeft(t, d.s)) == 0 })
			if n := snapshotsOf(d, "b-x"); n < before {
				b, err := d.s.store.box("x")
				t.Errorf("%d of x's %d snapshots are left; the lead has %s on %s, %v", n, before, b.ID, b.Worker, err)
			}
			whereIs(d, "x", "b-x", w1, w2)
		})
	}
}

// The same, and w1 is lost once w2 has connected: x runs on w2.
func TestLostMachineOfABoxThatMoved(t *testing.T) {
	d, _, w2 := cutCreate(t)
	w2.join(t, d.s)
	b, err := d.s.store.box("x")
	d.must(err)
	if b.Worker != "w2" || b.State != api.BoxRunning {
		t.Fatalf("as w2 connects: %+v", b)
	}
	_, err = d.s.workerRm(t.Context(), mustJSON(api.MachineRmParams{ID: "w1", Lost: true}), rpcOut())
	d.must(err)
	b, err = d.s.store.box("x")
	d.must(err)
	if b.Worker != "w2" || b.State != api.BoxRunning {
		t.Fatalf("x runs on w2; after w1 was lost the lead has it %s on %s", b.State, b.Worker)
	}
}

func rpcOut() *rpc.Out { return rpc.NewOutWriters(io.Discard, io.Discard) }

// A lead restored to during a move of a sleeping box that then ended.
func TestCutOffMoveThatHadEnded(t *testing.T) {
	for _, first := range []string{"w1", "w2"} {
		t.Run(first+" connects first", func(t *testing.T) {
			d, w1, w2 := two(t)
			older := path.Join(d.s.cfg.Dir, "older.db")
			w2.onRestore = func(api.RestoreParams) { d.must(d.s.store.copyTo(context.Background(), older)) }
			_, err := d.s.move(t.Context(), "x", moveOpts{to: "w2"}, io.Discard, io.Discard)
			d.must(err)
			if _, ok := w1.named("x"); ok {
				t.Fatal("w1 still has x")
			}
			d.backTo(older)
			w2.onRestore = nil
			if first == "w1" {
				w1.join(t, d.s)
				w2.join(t, d.s)
			} else {
				w2.join(t, d.s)
				w1.join(t, d.s)
			}
			eventually(t, "the intents are left", func() bool { return len(intentsLeft(t, d.s)) == 0 })
			whereIs(d, "x", "b-x", w1, w2)
			if _, ok := w2.named("x"); !ok {
				t.Error("its new copy, the only one, was removed")
			}
		})
	}
}

// A lead restored to before a move, whose destination was lost with it.
func TestBoxMovedToAMachineLostWithTheLead(t *testing.T) {
	d, w1, _ := two(t)
	older := path.Join(d.s.cfg.Dir, "older.db")
	d.must(d.s.store.copyTo(t.Context(), older))
	_, err := d.s.move(t.Context(), "x", moveOpts{to: "w2"}, io.Discard, io.Discard)
	d.must(err)
	d.backTo(older)
	d.must(d.s.store.setWorkerGone("w2"))
	w1.join(t, d.s)
	if _, err := d.s.store.box("x"); err != nil {
		t.Fatalf("%v, though %d of its snapshots are in the bucket", err, snapshotsOf(d, "b-x"))
	}
	if _, err := d.s.awake(t.Context(), "x"); err != nil {
		t.Fatal(err)
	}
	whereIs(d, "x", "b-x", w1)
}

// A move is recorded between the look at its source's list and the list's record.
func TestMoveRecordedAsItsSourceConnects(t *testing.T) {
	d, w1, w2 := two(t)
	w, err := d.s.worker("w1")
	d.must(err)
	keep, copies := d.s.reconcile(t.Context(), w, w1.list())
	_, err = d.s.move(t.Context(), "x", moveOpts{to: "w2"}, io.Discard, io.Discard)
	d.must(err)
	d.must(d.s.store.syncWorkerBoxes("w1", keep, copies))
	whereIs(d, "x", "b-x", w1, w2)
}

// A lost machine is added again while its box is being restored elsewhere: its copy,
// with newer work, is the box or stays listed.
func TestLostMachineReturnsDuringARestore(t *testing.T) {
	d, w1, w2 := two(t)
	x, _ := w1.named("x")
	x.State, x.Generation = api.BoxRunning, 7 // work the bucket lacks
	w1.close()
	eventually(t, "w1 is connected", func() bool { _, err := d.s.worker("w1"); return err != nil })
	_, err := d.s.workerRm(t.Context(), mustJSON(api.MachineRmParams{ID: "w1", Lost: true}), rpcOut())
	d.must(err)
	again := &keeper{fakeMachine: fakeMachine{id: "w9"}}
	again.has = []api.Box{x}
	w2.onRestore = func(api.RestoreParams) { again.join(t, d.s) }
	if _, err = d.s.awake(t.Context(), "x"); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("restored over it: %v", err)
	}
	if b, err := d.s.store.box("x"); err != nil || b.Worker != "w9" || b.Generation != 7 {
		t.Fatalf("w9 has x at generation 7; the lead has %+v, %v", b, err)
	}
	eventually(t, "the older copy is left", func() bool { _, there := w2.named("x"); return !there && len(intentsLeft(t, d.s)) == 0 })
}

// A bucket that can't be read decides nothing: the box is as the lead has it until it can.
func TestNothingIsDecidedWithoutTheBucket(t *testing.T) {
	d, w1, w2 := cutCreate(t)
	before := snapshotsOf(d, "b-x")
	d.s.vault.Store(&vault{bucket: unreadable{d.down}})
	w1.join(t, d.s)
	d.s.settleLost(t.Context())
	if left := intentsLeft(t, d.s); len(left) != 1 || left[0].kind != intentCreate || snapshotsOf(d, "b-x") != before {
		t.Fatalf("decided: %+v, %d of %d snapshots", left, snapshotsOf(d, "b-x"), before)
	}
	d.s.vault.Store(&vault{bucket: d.down})
	d.s.settleLost(t.Context())
	if left := intentsLeft(t, d.s); len(left) != 0 || snapshotsOf(d, "b-x") != before {
		t.Fatalf("left: %+v, %d of %d snapshots", left, snapshotsOf(d, "b-x"), before)
	}
	whereIs(d, "x", "b-x", w1)
	w2.join(t, d.s)
	whereIs(d, "x", "b-x", w1, w2)

	d, w1, w2 = two(t)
	older := path.Join(d.s.cfg.Dir, "older.db")
	d.must(d.s.store.copyTo(t.Context(), older))
	_, err := d.s.move(t.Context(), "x", moveOpts{to: "w2"}, io.Discard, io.Discard)
	d.must(err)
	d.backTo(older)
	d.s.vault.Store(&vault{bucket: unreadable{d.down}})
	w1.join(t, d.s)
	if _, err := d.s.store.box("x"); err != nil {
		t.Fatalf("dropped: %v", err)
	}
	d.s.vault.Store(&vault{bucket: d.down})
	w2.join(t, d.s)
	whereIs(d, "x", "b-x", w1, w2)
}

// A box deleted since the backup stays deleted, though its machine and the bucket no
// longer have what the lead's record says.
func TestBoxDeletedSinceTheBackup(t *testing.T) {
	d, w1, _ := two(t)
	x, err := d.s.store.box("x")
	d.must(err)
	at, err := d.s.storeOf(x)
	d.must(err, d.s.recordSnapshot(t.Context(), at, "", 1))
	older := path.Join(d.s.cfg.Dir, "older.db")
	d.must(d.s.store.copyTo(t.Context(), older))
	d.rm("x")
	d.backTo(older)
	w1.join(t, d.s)
	gone(t, d.s, "x")
}
