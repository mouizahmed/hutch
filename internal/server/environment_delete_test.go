package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (d *deleting) rmEnvironment(ctx context.Context, id string, force bool) (string, error) {
	environment, err := d.s.lookupEnvironment(id)
	if err != nil {
		return "", err
	}
	r, err := d.s.removeEnvironment(ctx, environment, force)
	if err != nil {
		return "", err
	}
	return r.(api.RmResult).Pending, nil
}

func (d *deleting) box(e api.Environment, id string) error {
	_, err := d.s.forkEnvironment(context.Background(), api.ForkParams{ID: id, Environment: e.ID, Credentials: []string{}}, api.Box{}, io.Discard, io.Discard)
	return err
}

func (d *deleting) operation(kind string, h rpc.Handler) error {
	p := api.TemplateParams{Environment: "env_a", VCPUs: 1, MemMiB: 1024, BuildTimeout: time.Minute, QuietTimeout: time.Second}
	_, err := d.s.asOp(kind, d.s.templateBoxParam, h)(context.Background(), mustJSON(p), rpc.NewOutWriters(io.Discard, io.Discard))
	return err
}

// busyWork is all that runs in an environment, each with the steps its machine sees.
var busyWork = map[string]struct {
	build string // as newPublishing's
	run   func(d *deleting, e api.Environment) error
	steps string
}{
	"a box": {"", func(d *deleting, e api.Environment) error { return d.box(e, "y") }, "fork before,fork after,run before"},
	"a template box": {"", func(d *deleting, _ api.Environment) error {
		return d.operation(api.OpTemplateBox, d.s.templateBox)
	}, "fork before,fork after,run before"},
	"a build": {"", func(d *deleting, _ api.Environment) error {
		return d.operation(api.OpTemplateBuild, d.s.templateBuild)
	}, "image before,boot before,boot after,run before"},
	"a publish": {"app-template", func(d *deleting, _ api.Environment) error {
		return d.operation(api.OpTemplatePublish, d.s.templatePublish)
	}, "rm before,rm after,boot after,sleep before,sleep after,fork before,fork after,exec before,rename before,rename after"},
	"a refresh": {"", func(d *deleting, e api.Environment) error {
		s := d.s // a restart replaces it
		s.refreshTemplate(context.Background(), e.ID, 1)
		for s.live.has("refresh " + e.ID) {
			time.Sleep(time.Millisecond)
		}
		return nil
	}, "fork before,fork after,run before,sleep before,sleep after,exec before,rename before,rename after"},
	"a build for a class": {classBox + "-build", func(d *deleting, e api.Environment) error { return d.box(e, "y") },
		"image before,boot before,boot after,run before,sleep after,fork after,exec before,rename before,rename after"},
	"a doctor": {"", func(d *deleting, _ api.Environment) error {
		return d.operation(api.OpTemplateDoctor, d.s.doctorTemplate)
	}, "image before,boot before,boot after,run before"},
}

func eachStep(t *testing.T, do func(t *testing.T, d *deleting, m *publisher, e api.Environment, run func() error, at func(f func()))) {
	for name, w := range busyWork {
		for step := range strings.SplitSeq(w.steps, ",") {
			t.Run(name+", "+step, func(t *testing.T) {
				d, m, e := newPublishing(t, w.build)
				m.busy = &m.op
				d.must(d.s.store.setBoxCredentials("app-v1", []string{}))
				reached := false
				do(t, d, m, e, func() error { return w.run(d, e) }, func(f func()) {
					var once sync.Once
					m.at = func(call, _, when string) {
						if call+" "+when == step {
							once.Do(func() { reached = true; f() })
						}
					}
					if strings.HasPrefix(step, "rm") {
						m.onRm = m.at
					}
				})
				if m.idle(); !reached {
					t.Fatal("it never came to that")
				}
			})
		}
	}
}

// Whatever runs in an environment is stopped by its delete, at any moment, and
// nothing of either is left.
func TestEnvironmentDeletedWhileBusy(t *testing.T) {
	eachStep(t, func(t *testing.T, d *deleting, _ *publisher, e api.Environment, run func() error, at func(func())) {
		deleted := make(chan error, 1)
		at(func() {
			go func() { _, err := d.rmEnvironment(context.Background(), e.ID, true); deleted <- err }()
			time.Sleep(50 * time.Millisecond)
		})
		ran := background(run)
		if err := ends(t, ran); err != nil && !errors.Is(err, errEnvironmentGoing) {
			t.Errorf("the work: %v", err)
		}
		d.must(ends(t, deleted))
		d.allGone(d.m)
		var ops int
		d.must(d.s.store.readDB.QueryRow(`SELECT count(*) FROM operations WHERE environment_id = ?`, e.ID).Scan(&ops))
		if ops != 0 {
			t.Errorf("%d of its operations are left", ops)
		}
		_, err := d.s.store.addEnvironment(api.Environment{Slug: "app"}, true)
		d.must(err)
	})
}

// A lead killed while it waits for that work leaves the environment, which can then
// be deleted, unless the delete was decided by then.
func TestLeadKilledAsItStopsWork(t *testing.T) {
	eachStep(t, func(t *testing.T, d *deleting, m *publisher, e api.Environment, run func() error, at func(func())) {
		killed, goOn := make(chan struct{}), make(chan struct{})
		at(func() {
			go d.rmEnvironment(context.Background(), e.ID, true)
			time.Sleep(30 * time.Millisecond)
			close(killed)
			<-goOn
		})
		ran := background(run)
		<-killed
		d.s.store.close()
		d.restart()
		close(goOn)
		ends(t, ran)
		m.join(t, d.s)
		if _, err := d.s.store.environment(e.ID); err == nil {
			eventually(t, "a cut-off create isn't settled", func() bool {
				begun, err := beingMade(d.s.store.writeDB, e.ID)
				return err == nil && !slices.ContainsFunc(begun, func(in intent) bool { return in.UID != "" })
			})
			_, err := d.rmEnvironment(t.Context(), e.ID, true)
			d.must(err)
		}
		d.allGone(d.m)
	})
}

// Killed at any removal its delete asks a machine for, the lead has the whole
// environment when it's back, or finishes the delete.
func TestLeadKilledDuringAnEnvironmentDelete(t *testing.T) {
	for n := 1; n <= 4; n++ {
		for _, when := range []string{"before", "after"} {
			t.Run(fmt.Sprint(when, " removal ", n), func(t *testing.T) {
				d, m, e := newPublishing(t, "app-template")
				d.must(d.s.store.setBoxCredentials("app-v1", []string{}))
				d.backup(d.s.versionStore(e.ID, "b-v1"))
				busy, killed, goOn := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var once, kill sync.Once
				m.at = func(call, _, w string) {
					if call == "fork" && w == "after" {
						once.Do(func() { close(busy); time.Sleep(50 * time.Millisecond) })
					}
				}
				var rms atomic.Int32 // boxes are removed side by side
				m.onRm = func(_, _, w string) {
					if w == when && int(rms.Add(1)) == n {
						kill.Do(func() { close(killed); <-goOn })
					}
				}
				made := background(func() error { return d.box(e, "y") })
				<-busy
				deleted := background(func() error { _, err := d.rmEnvironment(context.Background(), e.ID, true); return err })
				select {
				case <-killed:
				case err := <-deleted:
					d.must(err)
					d.allGone(d.m) // it takes fewer
					return
				}
				d.s.store.close()
				d.restart()
				close(goOn)
				ends(t, made)
				ends(t, deleted)
				m.join(t, d.s)
				if _, err := d.s.store.environment(e.ID); err == nil {
					_, err := d.rmEnvironment(t.Context(), e.ID, true)
					d.must(err)
				}
				d.s.finishRemovals(t.Context())
				d.allGone(d.m)
			})
		}
	}
}

// What waits for room, for an hour or for ever, is stopped too, and what's on the
// machine that's away goes when it's back.
func TestEnvironmentDeletedWithWorkWaitingForRoom(t *testing.T) {
	fastRoomPoll(t)
	for _, name := range []string{"a box", "a template box", "a build", "a refresh", "a doctor"} {
		t.Run(name, func(t *testing.T) {
			d, m, e := newPublishing(t, "")
			d.must(d.s.store.setBoxCredentials("app-v1", []string{}))
			m.close()
			eventually(t, "w1 is still connected", func() bool { _, err := d.s.worker("w1"); return err != nil })
			ran := background(func() error { return busyWork[name].run(d, e) })
			waits(t, ran)
			pending, err := d.rmEnvironment(t.Context(), e.ID, true)
			d.must(err)
			ends(t, ran)
			if !strings.Contains(pending, "w1 is offline") {
				t.Errorf("pending: %q", pending)
			}
			m.join(t, d.s)
			d.s.finishRemovals(t.Context())
			d.allGone(d.m)
		})
	}
}

// Of many starts at once, those a delete of the environment meets are refused or
// stopped. If its caller goes away first, the environment works as before.
func TestStartsDuringAnEnvironmentDelete(t *testing.T) {
	for _, gaveUp := range []bool{false, true} {
		t.Run(fmt.Sprintf("gave up %v", gaveUp), func(t *testing.T) {
			d, _, e := newPublishing(t, "")
			d.must(d.s.store.setBoxCredentials("app-v1", []string{}))
			// It takes its time to stop.
			goOn := make(chan struct{})
			_, err := d.s.startOp(api.OpTemplateDoctor, "app-template", func(context.Context, *rpc.Out) (any, error) { <-goOn; return nil, nil })
			d.must(err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			deleted := background(func() error { _, err := d.rmEnvironment(ctx, e.ID, true); return err })
			eventually(t, "the delete never began", func() bool {
				d.s.live.mu.Lock()
				defer d.s.live.mu.Unlock()
				return d.s.live.deleting[e.ID]
			})
			var wg sync.WaitGroup
			for range 8 {
				for name, w := range busyWork {
					wg.Go(func() {
						if err := w.run(d, e); name != "a refresh" && !errors.Is(err, errEnvironmentGoing) {
							t.Errorf("%s: %v", name, err)
						}
					})
				}
			}
			wg.Wait()
			if _, err := d.rmEnvironment(t.Context(), e.ID, true); !errors.Is(err, errEnvironmentGoing) {
				t.Errorf("a second delete: %v", err)
			}
			if gaveUp {
				cancel()
				if err := ends(t, deleted); !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				d.must(d.box(e, "y"))
				d.rm("y")
				close(goOn)
				deleted = background(func() error { _, err := d.rmEnvironment(t.Context(), e.ID, true); return err })
			} else {
				close(goOn)
			}
			d.must(ends(t, deleted))
			d.allGone(d.m)
		})
	}
}

// Starts that race a delete from before it begins: each made its box, which refuses
// the delete, or left nothing.
func TestStartsRaceAnEnvironmentDelete(t *testing.T) {
	fastRoomPoll(t)
	for i := range 20 {
		d, _, e := newPublishing(t, "")
		d.must(d.s.store.setBoxCredentials("app-v1", []string{}))
		var wg sync.WaitGroup
		for n := range 5 {
			wg.Go(func() {
				time.Sleep(time.Duration(n*i) * time.Millisecond / 10)
				d.box(e, fmt.Sprintf("y%d", n))
				d.s.refreshTemplate(context.Background(), e.ID, 1)
			})
		}
		time.Sleep(time.Duration(i) * time.Millisecond)
		_, err := d.rmEnvironment(t.Context(), e.ID, true)
		wg.Wait()
		if err == nil {
			d.allGone(d.m)
			continue
		}
		if !strings.Contains(err.Error(), "remove its boxes first: y") {
			t.Fatal(err)
		}
		boxes, berr := d.s.store.boxes()
		d.must(berr)
		for _, b := range boxes {
			if strings.HasPrefix(b.ID, "y") {
				d.rm(b.ID)
			}
		}
		_, err = d.rmEnvironment(t.Context(), e.ID, true)
		d.must(err)
		d.allGone(d.m)
	}
}

func TestEnvironmentDeleteSaysWhatDidNotStop(t *testing.T) {
	defer func(was waitLimits) { defaultWaits = was }(defaultWaits)
	defaultWaits.stop = 50 * time.Millisecond
	d := newDeleting(t)
	d.rm("x")
	env := d.environment(map[string]api.BoxKind{"app-template": api.BoxTemplate})
	goOn := make(chan struct{})
	op, err := d.s.startOp(api.OpTemplateBuild, "app-template", func(context.Context, *rpc.Out) (any, error) { <-goOn; return nil, nil })
	d.must(err)
	_, err = d.rmEnvironment(t.Context(), env, true)
	if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), op.info.ID) || strings.Contains(err.Error(), "deadline") {
		t.Fatal(err)
	}
	t.Log(err)
	close(goOn)
	<-op.done
	_, release, err := d.s.hold(t.Context(), "app-template", holdOpen, "being resized", nil)
	d.must(err)
	if _, err = d.rmEnvironment(t.Context(), env, true); rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "what uses app-template") {
		t.Fatal(err)
	}
	t.Log(err)
	release()
	_, err = d.rmEnvironment(t.Context(), env, true)
	d.must(err)
}

// A box whose on-create.sh still runs is one to work in: it refuses the delete, which
// then stops nothing.
func TestEnvironmentDeleteRefusedStopsNothing(t *testing.T) {
	d, m, e := newPublishing(t, "")
	d.must(d.s.store.setBoxCredentials("app-v1", []string{}))
	goOn := make(chan struct{})
	op, err := d.s.startOp(api.OpTemplateBuild, "app-template", func(ctx context.Context, _ *rpc.Out) (any, error) { <-goOn; return nil, ctx.Err() })
	d.must(err)
	asked := false
	m.at = func(call, box, _ string) {
		if b, err := d.s.store.box(box); call == "run" && err == nil && b.Creating == api.CreatingOnCreate {
			asked = true
			if _, err := d.rmEnvironment(t.Context(), e.ID, true); rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "remove its boxes first: y") {
				t.Errorf("the delete: %v", err)
			}
		}
	}
	d.must(d.box(e, "y"))
	close(goOn)
	<-op.done
	b, err := d.s.store.box("y")
	if _, operr := op.outcome(); err != nil || operr != nil || !asked || len(b.Warnings) != 0 {
		t.Fatalf("%+v, %v; the build: %v; asked %v", b, err, operr, asked)
	}
}

// The lead's record can say of a box somebody works in that it's still being made: a
// lead restored from a backup taken then. With the box's machine away, that keeps
// the environment. The machine's word settles it, or that it's lost.
func TestWorkedInBoxTheLeadThinksIsBeingMade(t *testing.T) {
	restored := func(t *testing.T) (*deleting, *publisher, api.Environment) {
		d, m, e := newPublishing(t, "")
		d.must(d.s.store.setBoxCredentials("app-v1", []string{}))
		older := path.Join(d.s.cfg.Dir, "older.db")
		var once sync.Once
		m.at = func(call, box, _ string) {
			if call == "run" && box == "y" {
				once.Do(func() { d.must(d.s.store.copyTo(context.Background(), older)) })
			}
		}
		d.must(d.box(e, "y"))
		uid := ""
		if b, err := d.s.store.box("y"); err != nil || b.Creating != "" {
			t.Fatalf("%+v, %v", b, err)
		} else {
			uid = b.UID
		}
		b := onMachine("y", e.ID, uid, "")
		b.Generation = 7
		m.set("y", b)
		d.s.store.close()
		d.must(putBack(older, d.s.store.path))
		d.restart()
		if b, err := d.s.store.box("y"); err != nil || b.Creating != api.CreatingSetup {
			t.Fatalf("%+v, %v", b, err)
		}
		_, err := d.rmEnvironment(t.Context(), e.ID, true)
		if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "start w1, or if it's gone for good, run hutch machine rm w1 --lost") {
			t.Fatalf("the delete, with w1 away: %v", err)
		}
		return d, m, e
	}
	t.Run("its machine is back", func(t *testing.T) {
		d, m, e := restored(t)
		m.join(t, d.s)
		_, err := d.rmEnvironment(t.Context(), e.ID, true)
		if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "remove its boxes first: y") {
			t.Fatalf("the delete: %v", err)
		}
		if b, ok := m.named("y"); !ok || b.Generation != 7 {
			t.Fatalf("%+v, %v", b, ok)
		}
		d.rm("y")
		_, err = d.rmEnvironment(t.Context(), e.ID, true)
		d.must(err)
		d.allGone(d.m)
	})
	t.Run("its machine is lost", func(t *testing.T) {
		d, _, e := restored(t)
		y, err := d.s.store.box("y")
		d.must(err)
		backup := d.backup(d.s.boxStore(e.ID, y.UID, ""))
		d.must(d.s.lose(t.Context(), api.Worker{ID: "w1", Name: "w1"}, rpc.NewOutWriters(io.Discard, io.Discard)))
		d.s.settleLost(t.Context())
		_, err = d.rmEnvironment(t.Context(), e.ID, true)
		if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "remove its boxes first: y") || !d.stored(backup) {
			t.Fatalf("the delete: %v; y's backup is stored: %v", err, d.stored(backup))
		}
		d.rm("y")
		_, err = d.rmEnvironment(t.Context(), e.ID, true)
		d.must(err)
		if d.stored(backup) {
			t.Error("y's backup is left")
		}
	})
}

// A machine is lost whose box the lead has as being made: by "machine rm --lost", or as
// a lead restored from a backup starts. The bucket says whether the create had ended.
func TestCutOffCreateOnALostMachine(t *testing.T) {
	store := func(d *deleting) *durable.Store { return &durable.Store{Bucket: d.down} }
	for name, recorded := range map[string]bool{"the lead has its record": true, "the lead has only its intent": false} {
		cut := func(t *testing.T) (*deleting, string, *api.Store) {
			d := newDeleting(t)
			env := d.environment(map[string]api.BoxKind{"app-v1": api.BoxVersion})
			d.must(d.s.store.putCreate(intent{id: "create y", kind: intentCreate, target: "y", worker: "w1", intentData: intentData{Environment: env, UID: "b-y"}}, true))
			if recorded {
				d.must(d.s.store.putBox(api.Box{ID: "y", Worker: "w1", State: api.BoxRunning, Image: "img", VCPUs: 1, MemMiB: 1024, Rev: 5, Created: time.Now()}),
					d.s.store.putMeta("y", boxMeta{environment: env, uid: "b-y", version: 1, secrets: secretRecord{".env": {"d"}}}),
					d.s.store.setBoxCredentials("y", []string{"default:claude"}),
					d.s.store.recordBoxNetwork("y", keys.EgressDeny, nil, nil, api.InboundLocked))
			}
			d.must(restored(t.Context(), d.s.store, d.down, ""))
			return d, env, d.s.boxStore(env, "b-y", "")
		}
		t.Run(name+", ended", func(t *testing.T) {
			d, env, at := cut(t)
			at.Owner = "1.4" // it had moved since
			backup := d.backup(at)
			d.s.settleLost(t.Context())
			y, err := d.s.store.box("y")
			d.must(err)
			if y.Creating != "" || y.State != api.BoxAsleep || y.Environment != env || y.UID != "b-y" || y.Owner != "1.4" || y.VCPUs != 2 || y.MemMiB != 2048 ||
				y.Generation != 1 || y.Class != "intel" || y.Image != "img" || y.Created.IsZero() || len(y.Warnings) != 1 {
				t.Errorf("kept as %+v", y)
			}
			logins, err := d.s.store.boxCredentials("y")
			d.must(err)
			m, err := d.s.store.meta("y")
			d.must(err)
			egress, _, inbound := d.s.store.boxNetwork("y")
			if egress != keys.EgressDeny || recorded && (inbound != api.InboundLocked || m.version != 1 || len(m.secrets) != 1 || len(logins) != 1) {
				t.Errorf("network %s, %s; %+v; logins %v", egress, inbound, m, logins)
			}
			if !d.stored(backup) || len(intentsLeft(t, d.s)) != 0 {
				t.Errorf("its backup is stored: %v; intents %+v", d.stored(backup), intentsLeft(t, d.s))
			}
			// Used, it's restored on a machine there is, from that backup.
			from := make(chan api.RestoreParams, 1)
			(&fakeMachine{id: "w2"}).connect(t, d.s, nil, rpc.Mux{api.BoxRestore: rpc.Typed(func(_ context.Context, p api.RestoreParams, _ *rpc.Out) (any, error) {
				from <- p
				return api.Box{ID: p.ID, State: api.BoxAsleep, VCPUs: 2, MemMiB: 2048, Generation: p.Generation, Created: time.Now()}, nil
			})})
			d.s.awake(t.Context(), "y")
			if y, err := d.s.store.box("y"); err != nil || y.Worker != "w2" || y.Environment != env || (<-from).Generation != 1 {
				t.Errorf("used, it's %+v, %v", y, err)
			}
		})
		for what, m := range map[string]*durable.Manifest{"never saved": nil, "saved half made": {Created: time.Now(), Box: &durable.BoxInfo{Creating: true}}} {
			t.Run(name+", "+what, func(t *testing.T) {
				d, _, at := cut(t)
				before := d.objects()
				if m != nil {
					d.must(store(d).PutManifest(t.Context(), d.s.master.EnvironmentKey(at.Environment), durable.ManifestName(at.Prefix, "", 1), m))
				}
				d.s.settleLost(t.Context())
				gone(t, d.s, "y")
				if n := d.objects(); n != before {
					t.Errorf("%d objects in the bucket, %d before", n, before)
				}
			})
		}
		t.Run(name+", never saved, and its machine is added again", func(t *testing.T) {
			d, env, _ := cut(t)
			d.s.settleLost(t.Context())
			m := &fakeMachine{id: "w9"}
			m.connect(t, d.s, []api.Box{onMachine("y", env, "b-y", "")}, rpc.Mux{api.BoxRename: renames})
			if b, err := d.s.store.box("y-returned"); err != nil || b.Environment != env || slices.Contains(m.removed(), "y") {
				t.Fatalf("y, which had ended: %+v, %v; removed %v", b, err, m.removed())
			}
			half := onMachine("y", env, "b-y", "")
			half.Creating = api.CreatingSetup
			d, _, _ = cut(t)
			d.s.settleLost(t.Context())
			m = &fakeMachine{id: "w9"}
			m.connect(t, d.s, []api.Box{half}, rpc.Mux{api.BoxRename: renames})
			if !slices.Contains(m.removed(), "y") {
				t.Fatal("y, half made, is left")
			}
			gone(t, d.s, "y-returned")
		})
		t.Run(name+", the bucket away", func(t *testing.T) {
			d, env, at := cut(t)
			backup := d.backup(at)
			d.s.vault.Store(&vault{bucket: unreadable{d.down}})
			d.s.settleLost(t.Context())
			if left := intentsLeft(t, d.s); len(left) != 1 || left[0].kind != intentCreate || !d.stored(backup) {
				t.Fatalf("decided: %+v; its backup is stored: %v", left, d.stored(backup))
			}
			if _, err := d.rmEnvironment(t.Context(), env, true); rpc.KindOf(err) != rpc.Conflict || strings.Contains(err.Error(), "--lost") {
				t.Fatalf("the delete: %v", err)
			}
			d.s.vault.Store(&vault{bucket: d.down})
			d.s.settleLost(t.Context())
			if y, err := d.s.store.box("y"); err != nil || y.Creating != "" {
				t.Fatalf("%+v, %v", y, err)
			}
		})
	}
}

type unreadable struct{ bucket.Bucket }

func (unreadable) List(context.Context, string) ([]bucket.Object, error) {
	return nil, errors.New("the bucket is away")
}

// A delete that gives up has stopped what it stopped: a create that was called off is
// never handed over, half done.
func TestGivenUpDeleteLeavesNoHalfMadeBox(t *testing.T) {
	for k := 1; ; k++ {
		d, m, e := newPublishing(t, "")
		d.must(d.s.store.setBoxCredentials("app-v1", []string{}))
		n := 0
		m.at = func(call, box, _ string) {
			if call != "run" || box != "y" {
				return
			}
			if n++; n != k {
				return
			}
			tx, err := d.s.store.writeDB.Begin() // a slow write, which the create meets
			d.must(err)
			go func() {
				time.Sleep(30 * time.Millisecond)
				gone, cancel := context.WithCancel(context.Background())
				cancel()
				d.s.live.stop(gone, e.ID)
				tx.Rollback()
			}()
		}
		err := d.box(e, "y")
		if n < k {
			return
		}
		if b, berr := d.s.store.box("y"); err == nil && (berr != nil || len(b.Warnings) > 0) {
			t.Errorf("stopped at call %d, yet given: %q, %v", k, b.Warnings, berr)
		}
	}
}

// A template box or a refresh made from a version isn't the version: once deleted, it
// isn't taken back from a machine that still lists it.
func TestDeletedBoxOfAVersionIsNotTakenBack(t *testing.T) {
	d, m, _ := newPublishing(t, "")
	d.must(d.s.store.setBoxCredentials("app-v1", []string{}), d.operation(api.OpTemplateBox, d.s.templateBox))
	b, ok := m.named("app-template")
	if !ok {
		t.Fatal("it wasn't made")
	}
	d.rm("app-template")
	if !d.s.store.removed(b) || d.s.store.removed(onMachine("app-v1", "", "b-v1", "")) {
		t.Fatal("its delete was recorded as the version's")
	}
}

// What a machine says it has as it connects can be older than a box just made on it.
func TestBoxBeingMadeIsNotInItsMachinesList(t *testing.T) {
	d := newDeleting(t)
	d.must(d.s.store.putCreate(intent{id: "create y", kind: intentCreate, target: "y", worker: "w1"}, true),
		d.s.store.putBox(api.Box{ID: "y", Worker: "w1", State: api.BoxRunning, Created: time.Now()}),
		d.s.store.syncWorkerBoxes("w1", nil, nil))
	if _, err := d.s.store.box("y"); err != nil {
		t.Fatal(err)
	}
}

// templateBoxParam is the template box of the "environment" in a call's params.
func (s *Server) templateBoxParam(params json.RawMessage) string {
	var p api.TemplateParams
	_ = json.Unmarshal(params, &p)
	if environment, err := s.lookupEnvironment(p.Environment); err == nil {
		return templateBoxID(environment)
	}
	return ""
}
