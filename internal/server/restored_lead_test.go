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
	"github.com/mouizahmed/hutch/internal/bucket"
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
	onPut     func() // called after each change of what it has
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
	if m.onPut != nil {
		defer m.onPut()
	}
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
			if d, err := s.bucketStore(); err == nil {
				if have, err := d.GetManifest(context.Background(), s.master.EnvironmentKey(p.Store.Environment), durable.ManifestName(p.Store.Prefix, p.Store.Owner, p.Generation)); err == nil && have.Box != nil && have.Box.Snapshot {
					b.Kind = api.BoxSnapshot
				}
			}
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
			if p.Snapshot {
				b.State, b.Kind, b.Generation, b.Size, b.Creating = api.BoxAsleep, api.BoxSnapshot, 1, 5<<20, api.CreatingSetup
			}
			return m.put(p.ID, b), nil
		}),
		// A snapshot is uploaded from then on.
		api.BoxCreated: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			b, ok := m.named(p.ID)
			if b.Creating = ""; !ok || b.Kind != api.BoxSnapshot {
				return nil, nil
			}
			b.Uploaded = 1
			m.put(p.ID, b)
			at := &api.Store{Environment: b.Environment, Prefix: s.environmentPrefix(b.Environment) + "/boxes/" + b.UID}
			s.environmentRecord(context.Background(), b.Environment)
			return nil, (&durable.Store{Bucket: s.vault.Load().bucket}).PutManifest(context.Background(), s.master.EnvironmentKey(b.Environment), durable.ManifestName(at.Prefix, "", 1),
				&durable.Manifest{Created: time.Now(), Box: &durable.BoxInfo{Image: "img", VCPUs: 1, MemMiB: 1024, Class: "intel", Snapshot: true}})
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
		api.BoxArchive: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			b, _ := m.named(p.ID)
			b.State, b.Generation = api.BoxArchived, b.Generation+1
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

// putBack replaces a lead's database. A reader still open as it closed leaves its WAL,
// with what was written since.
func putBack(older, db string) error {
	os.Remove(db + "-wal")
	os.Remove(db + "-shm")
	return os.Rename(older, db)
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
	d.must(putBack(older, d.s.store.path))
	d.restart()
	d.must(restored(d.t.Context(), d.s.store, d.down, ""))
}

func backupsOf(d *deleting, uid string) (n int) {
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
// its backup in the bucket.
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
		d.t.Fatalf("the lead has no %s: %v; machines: %q; %d of its backups in the bucket", id, err, on, backupsOf(d, uid))
	}
	for _, m := range machines {
		if _, ok := m.named(id); ok && m.id == b.Worker {
			return
		}
	}
	if lost, _ := d.s.workerLost(b.Worker); lost && backupsOf(d, uid) > 0 && len(on) == 0 {
		return
	}
	d.t.Fatalf("the lead has %s on %s (%s, owner %s); machines: %q; %d backups", id, b.Worker, b.State, b.Owner, on, backupsOf(d, uid))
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

// Undone, it would take the box's backups with it.
func TestCutOffCreateOfABoxThatMoved(t *testing.T) {
	for _, first := range []string{"w1", "w2"} {
		t.Run(first+" connects first", func(t *testing.T) {
			d, w1, w2 := cutCreate(t)
			before := backupsOf(d, "b-x")
			if first == "w1" {
				w1.join(t, d.s)
				w2.join(t, d.s)
			} else {
				w2.join(t, d.s)
				w1.join(t, d.s)
			}
			eventually(t, "the intents are left", func() bool { return len(intentsLeft(t, d.s)) == 0 })
			if n := backupsOf(d, "b-x"); n < before {
				b, err := d.s.store.box("x")
				t.Errorf("%d of x's %d backups are left; the lead has %s on %s, %v", n, before, b.ID, b.Worker, err)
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
		t.Fatalf("%v, though %d of its backups are in the bucket", err, backupsOf(d, "b-x"))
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
	before := backupsOf(d, "b-x")
	d.s.vault.Store(&vault{bucket: unreadable{d.down}})
	w1.join(t, d.s)
	d.s.settleLost(t.Context())
	if left := intentsLeft(t, d.s); len(left) != 1 || left[0].kind != intentCreate || backupsOf(d, "b-x") != before {
		t.Fatalf("decided: %+v, %d of %d backups", left, backupsOf(d, "b-x"), before)
	}
	d.s.vault.Store(&vault{bucket: d.down})
	d.s.settleLost(t.Context())
	if left := intentsLeft(t, d.s); len(left) != 0 || backupsOf(d, "b-x") != before {
		t.Fatalf("left: %+v, %d of %d backups", left, backupsOf(d, "b-x"), before)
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
	d.must(err, d.s.recordBackup(t.Context(), at, "", 1))
	older := path.Join(d.s.cfg.Dir, "older.db")
	d.must(d.s.store.copyTo(t.Context(), older))
	d.rm("x")
	d.backTo(older)
	d.s.vault.Store(&vault{bucket: unreadable{d.down}})
	w1.join(t, d.s)
	d.s.settleLost(t.Context())
	if _, err := d.s.store.box("x"); err != nil {
		t.Fatalf("decided without the bucket: %v", err)
	}
	d.s.vault.Store(&vault{bucket: d.down})
	d.s.settleLost(t.Context())
	gone(t, d.s, "x")
}

// A lead restored to during a move that ended, whose destination is lost, by when the
// bucket has only the backup the move made. That machine may be added again.
func TestEndedMoveToALostMachine(t *testing.T) {
	for name, again := range map[string]bool{"used from the bucket": false, "its machine is added again": true} {
		t.Run(name, func(t *testing.T) {
			d, w1, w2 := two(t)
			older := path.Join(d.s.cfg.Dir, "older.db")
			w2.onRestore = func(api.RestoreParams) { d.must(d.s.store.copyTo(context.Background(), older)) }
			_, err := d.s.move(t.Context(), "x", moveOpts{to: "w2"}, io.Discard, io.Discard)
			d.must(err)
			_, err = pruneBoxBackups(t.Context(), d.down, 1, false, nil)
			d.must(err)
			d.backTo(older)
			d.must(d.s.store.setWorkerGone("w2"))
			w1.join(t, d.s)
			d.s.settleLost(t.Context())
			if n := backupsOf(d, "b-x"); n != 1 {
				t.Fatalf("%d backups are left", n)
			}
			w9 := &keeper{fakeMachine: fakeMachine{id: "w9"}}
			if again {
				w9.has = w2.list()
				w9.join(t, d.s)
			}
			_, err = d.s.awake(t.Context(), "x")
			d.must(err)
			whereIs(d, "x", "b-x", w1, w9)
			if boxes, err := d.s.store.boxes(); err != nil || len(boxes) != 1 || len(w1.list())+len(w9.list()) != 1 {
				t.Errorf("the lead has %+v, %v; the machines %+v, %+v", boxes, err, w1.list(), w9.list())
			}
		})
	}
}

// A lead restored to during a move that failed: the box went on where it was, and the
// other machine, with the copy that was given up, connects first.
func TestFailedMoveWhoseCopyConnectsFirst(t *testing.T) {
	d, w1, w2 := two(t)
	older := path.Join(d.s.cfg.Dir, "older.db")
	w2.onRestore = func(api.RestoreParams) {
		d.must(d.s.store.copyTo(context.Background(), older))
		w2.close()
	}
	if _, err := d.s.move(t.Context(), "x", moveOpts{to: "w2"}, io.Discard, io.Discard); err == nil {
		t.Fatal("moved")
	}
	eventually(t, "w2 has no copy", func() bool { _, ok := w2.named("x"); return ok })
	x, _ := w1.named("x")
	x.State, x.Generation = api.BoxRunning, 7
	w1.put("x", x)
	d.backTo(older)
	w2.join(t, d.s)
	d.s.settleLost(t.Context())
	if b, err := d.s.store.box("x"); err != nil || b.Worker != "w1" || claimRows(t, d.s) != 1 || len(w2.list()) != 1 {
		t.Fatalf("decided while w1 is away: %+v, %v; w2 has %+v", b, err, w2.list())
	}
	w1.join(t, d.s)
	eventually(t, "the intents are left", func() bool { return len(intentsLeft(t, d.s)) == 0 })
	if b, err := d.s.store.box("x"); err != nil || b.Worker != "w1" || b.Generation != 7 || len(w2.list()) != 0 {
		t.Fatalf("x is at generation 7 on w1; the lead has %+v, %v; w2 has %+v", b, err, w2.list())
	}
}

// hung is a bucket that doesn't answer until its caller gives up.
type hung struct{ bucket.Bucket }

func (hung) List(ctx context.Context, _ string) ([]bucket.Object, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A machine is taken in while the bucket doesn't answer, and what else waits is settled.
func TestMachineConnectsWhileTheBucketHangs(t *testing.T) {
	defer func(was waitLimits) { defaultWaits = was }(defaultWaits)
	defaultWaits.ask = 2 * time.Second
	d, w1, w2 := two(t)
	d.must(d.s.store.putIntent(intent{id: "create y", kind: intentCreate, target: "y", worker: "w1", intentData: intentData{UID: "b-y"}}),
		d.s.store.putIntent(intent{id: "build z", kind: intentBuild, target: "z", worker: "w3"}))
	d.restart()
	d.must(d.s.store.setWorkerGone("w3"))
	x, _ := w1.named("x")
	w1.has = nil // moved, or deleted
	d.s.vault.Store(&vault{bucket: hung{d.down}})
	at := time.Now()
	w1.join(t, d.s)
	w2.join(t, d.s)
	if took := time.Since(at); took > defaultWaits.ask {
		t.Errorf("connected after %s", took)
	}
	d.s.settleLost(t.Context())
	left := intentsLeft(t, d.s)
	slices.SortFunc(left, func(a, b intent) int { return strings.Compare(a.kind, b.kind) })
	if len(left) != 3 || left[0].kind != intentCreate || left[1].kind != intentMissing || left[2].kind != intentRemove || left[2].target != "z" {
		t.Fatalf("left: %+v", left)
	}
	d.s.vault.Store(&vault{bucket: d.down})
	d.s.settleLost(t.Context())
	d.s.settleLost(t.Context())
	var lost int
	d.must(d.s.store.readDB.QueryRow(`SELECT count(*) FROM events WHERE box_id = 'x' AND kind = 'lost'`).Scan(&lost))
	if b, err := d.s.store.box("x"); err != nil || b.Worker != unknownMachine || lost != 1 || len(intentsLeft(t, d.s)) != 1 {
		t.Fatalf("%+v, %v, said %d times; left: %+v", b, err, lost, intentsLeft(t, d.s))
	}
	w2.close()
	eventually(t, "w2 is connected", func() bool { _, err := d.s.worker("w2"); return err != nil })
	w2.has = []api.Box{x}
	w2.join(t, d.s)
	whereIs(d, "x", "b-x", w1, w2)
}

// A box that's missing is left alone while it's in use, and once it's elsewhere.
func TestMissingBoxFoundMeanwhile(t *testing.T) {
	d, w1, w2 := two(t)
	d.restart()
	d.s.vault.Store(&vault{bucket: unreadable{d.down}})
	x, _ := w1.named("x")
	w1.has = nil
	w1.join(t, d.s)
	d.must(d.down.Delete(t.Context(), durable.ManifestName(d.at.Prefix, "", 1))) // as if deleted
	// Held first: the connection settles what's missing in the background.
	var release func()
	eventually(t, "x is still held", func() (free bool) {
		var busy string
		_, release, busy = d.s.tryHold(t.Context(), "x", holdOpen, "being used")
		return busy == ""
	})
	d.s.vault.Store(&vault{bucket: d.down})
	d.s.settleLost(t.Context())
	if _, err := d.s.store.box("x"); err != nil {
		t.Fatalf("dropped while it's held: %v", err)
	}
	release()
	x.Owner = "0.1"
	w2.has = []api.Box{x}
	w2.join(t, d.s)
	d.s.settleLost(t.Context())
	whereIs(d, "x", "b-x", w1, w2)
	if left := intentsLeft(t, d.s); len(left) != 0 {
		t.Fatalf("left: %+v", left)
	}
}
