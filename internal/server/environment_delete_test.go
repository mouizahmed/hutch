package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (d *deleting) rmEnvironment(ctx context.Context, id string) (string, error) {
	r, err := d.s.environmentRm(ctx, mustJSON(api.EnvironmentParams{Environment: id}), nil)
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
	"a snapshot": {"app-template", func(d *deleting, _ api.Environment) error {
		return d.operation(api.OpTemplateSnapshot, d.s.templateSnapshot)
	}, "rm before,rm after,boot after,sleep before,sleep after,fork before,fork after,exec before,rename before,rename after"},
	"a refresh": {"", func(d *deleting, e api.Environment) error {
		d.s.refreshTemplate(context.Background(), e.ID, 1)
		for d.s.live.has("refresh " + e.ID) {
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
			go func() { _, err := d.rmEnvironment(context.Background(), e.ID); deleted <- err }()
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
			go d.rmEnvironment(context.Background(), e.ID)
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
			_, err := d.rmEnvironment(t.Context(), e.ID)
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
				d.snapshot(d.s.versionStore(e.ID, "b-v1"))
				busy, killed, goOn := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var once, kill sync.Once
				m.at = func(call, _, w string) {
					if call == "fork" && w == "after" {
						once.Do(func() { close(busy); time.Sleep(50 * time.Millisecond) })
					}
				}
				rms := 0
				m.onRm = func(_, _, w string) {
					if w == when {
						if rms++; rms == n {
							kill.Do(func() { close(killed); <-goOn })
						}
					}
				}
				made := background(func() error { return d.box(e, "y") })
				<-busy
				deleted := background(func() error { _, err := d.rmEnvironment(context.Background(), e.ID); return err })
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
					_, err := d.rmEnvironment(t.Context(), e.ID)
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
			pending, err := d.rmEnvironment(t.Context(), e.ID)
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
			deleted := background(func() error { _, err := d.rmEnvironment(ctx, e.ID); return err })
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
			if _, err := d.rmEnvironment(t.Context(), e.ID); !errors.Is(err, errEnvironmentGoing) {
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
				deleted = background(func() error { _, err := d.rmEnvironment(t.Context(), e.ID); return err })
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
		_, err := d.rmEnvironment(t.Context(), e.ID)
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
			if b.Kind == api.BoxWork {
				d.rm(b.ID)
			}
		}
		_, err = d.rmEnvironment(t.Context(), e.ID)
		d.must(err)
		d.allGone(d.m)
	}
}

func TestEnvironmentDeleteSaysWhatDidNotStop(t *testing.T) {
	defer func(d time.Duration) { stopLimit = d }(stopLimit)
	stopLimit = 50 * time.Millisecond
	d := newDeleting(t)
	d.rm("x")
	env := d.environment(map[string]api.BoxKind{"app-template": api.BoxTemplate})
	goOn := make(chan struct{})
	op, err := d.s.startOp(api.OpTemplateBuild, "app-template", func(context.Context, *rpc.Out) (any, error) { <-goOn; return nil, nil })
	d.must(err)
	_, err = d.rmEnvironment(t.Context(), env)
	if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), op.info.ID) || strings.Contains(err.Error(), "deadline") {
		t.Fatal(err)
	}
	t.Log(err)
	close(goOn)
	<-op.done
	_, release, err := d.s.hold(t.Context(), "app-template", holdOpen, "being resized", nil)
	d.must(err)
	if _, err = d.rmEnvironment(t.Context(), env); rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "what uses app-template") {
		t.Fatal(err)
	}
	t.Log(err)
	release()
	_, err = d.rmEnvironment(t.Context(), env)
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
			if _, err := d.rmEnvironment(t.Context(), e.ID); rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "remove its boxes first: y") {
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
		d.must(os.Rename(older, d.s.store.path))
		d.restart()
		if b, err := d.s.store.box("y"); err != nil || b.Creating != api.CreatingSetup {
			t.Fatalf("%+v, %v", b, err)
		}
		_, err := d.rmEnvironment(t.Context(), e.ID)
		if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "start w1, or if it's gone for good, run hutch machine rm w1 --lost") {
			t.Fatalf("the delete, with w1 away: %v", err)
		}
		return d, m, e
	}
	t.Run("its machine is back", func(t *testing.T) {
		d, m, e := restored(t)
		m.join(t, d.s)
		_, err := d.rmEnvironment(t.Context(), e.ID)
		if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "remove its boxes first: y") {
			t.Fatalf("the delete: %v", err)
		}
		if b, ok := m.named("y"); !ok || b.Generation != 7 {
			t.Fatalf("%+v, %v", b, ok)
		}
		d.rm("y")
		_, err = d.rmEnvironment(t.Context(), e.ID)
		d.must(err)
		d.allGone(d.m)
	})
	t.Run("its machine is lost", func(t *testing.T) {
		d, _, e := restored(t)
		d.must(d.s.lose(t.Context(), api.Worker{ID: "w1", Name: "w1"}, rpc.NewOutWriters(io.Discard, io.Discard)))
		d.s.settleLost(t.Context())
		_, err := d.rmEnvironment(t.Context(), e.ID)
		d.must(err)
	})
}
