package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// holdsNothing waits until nothing holds or waits for a box.
func holdsNothing(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.holdsMu.Lock()
		n := len(s.holds)
		s.holdsMu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d boxes are still held or waited for", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ends waits for an operation started in the background to return.
func ends(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("it never ended")
		return nil
	}
}

func background(f func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	return done
}

// waits fails if done ends while the box is still held.
func waits(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("didn't wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

// A caller that goes away while it waits for a box leaves the queue.
func TestCallersLeaveTheQueue(t *testing.T) {
	f := newMovingFixture(t)
	s := f.s
	id := api.IDParams{ID: "x"}
	call := func(ctx context.Context, h rpc.Handler, params any) error {
		_, err := h(ctx, mustJSON(params), rpc.NewOutWriters(io.Discard, io.Discard))
		return err
	}
	for name, test := range map[string]struct {
		kind holdKind
		op   func(context.Context) error
	}{
		"sleep":   {holdOpen, func(ctx context.Context) error { return call(ctx, s.boxSleep, id) }},
		"wake":    {holdSleep, func(ctx context.Context) error { return call(ctx, s.boxWake, id) }},
		"command": {holdRestart, func(ctx context.Context) error { _, err := s.awake(ctx, "x"); return err }},
		// The wake it shares with others is given up with its last waiter.
		"wake of an asleep box": {holdOpen, func(ctx context.Context) error { _, err := s.awake(ctx, "x"); return err }},
		"delete": {holdOpen, func(ctx context.Context) error {
			_, err := s.boxRm(ctx, api.RmParams{ID: "x", Force: true})
			return err
		}},
		"resize": {holdOpen, func(ctx context.Context) error {
			_, err := s.resize(ctx, api.ResizeParams{ID: "x", MemMiB: 2048}, io.Discard, io.Discard)
			return err
		}},
		"move": {holdOpen, func(ctx context.Context) error {
			_, err := s.move(ctx, "x", moveOpts{to: "dst", mode: moveQueued}, io.Discard, io.Discard)
			return err
		}},
		"copy": {holdOpen, func(ctx context.Context) error { return call(ctx, s.boxFork, api.ForkParams{ID: "y", Source: "x"}) }},
		"network": {holdOpen, func(ctx context.Context) error {
			b, _ := s.store.box("x")
			_, err := s.applyBoxNetwork(ctx, b, keys.EgressDeny, nil, api.InboundProxy)
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			_, release, busy := s.tryHold(t.Context(), "x", test.kind, "busy")
			if busy != "" {
				t.Fatal(busy)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := background(func() error { return test.op(ctx) })
			waits(t, done)
			cancel()
			if err := ends(t, done); err == nil {
				t.Fatal("succeeded without the box")
			}
			release()
			holdsNothing(t, s)
			if len(f.calls) != 0 {
				t.Fatalf("its machine was asked: %v", f.calls)
			}
		})
	}
}

// A command for a box being put to sleep, and a wake, take place after it; who
// won't wake the box is told it sleeps.
func TestUseDuringASleep(t *testing.T) {
	f := newMovingFixture(t)
	_, release, _ := f.s.tryHold(t.Context(), "x", holdSleep, "being put to sleep")
	if kind, _ := f.s.kindOf("x"); kind != holdSleep {
		t.Fatal(kind)
	}
	var said strings.Builder
	done := background(func() error {
		if err := f.s.settled(t.Context(), "x", &said); err != nil {
			return err
		}
		_, err := f.s.awake(t.Context(), "x")
		return err
	})
	waits(t, done)
	release()
	if err := ends(t, done); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said.String(), "x is being put to sleep") || !f.asked("src:"+api.BoxWake) {
		t.Fatalf("said %q, asked %v", said.String(), f.calls)
	}
	holdsNothing(t, f.s)
}

// A delete and a copy queued behind another operation both end, and a box that
// went while something waited for it is not found.
func TestDeleteDuringAQueuedCopy(t *testing.T) {
	f := newMovingFixture(t)
	_, release, _ := f.s.tryHold(t.Context(), "x", holdSleep, "being put to sleep")
	copied := background(func() error {
		_, release, err := f.s.share(t.Context(), "x", nil)
		if err == nil {
			release()
		}
		return err
	})
	waits(t, copied)
	removed := background(func() error { return f.rm(api.RmParams{ID: "x", Force: true}) })
	waits(t, removed)
	slept := background(func() error { return f.call(f.s.boxSleep, api.IDParams{ID: "x"}) })
	release()
	for _, done := range []<-chan error{copied, removed} {
		if err := ends(t, done); err != nil {
			t.Fatal(err)
		}
	}
	if err := ends(t, slept); err != nil && rpc.KindOf(err) != rpc.NotFound {
		t.Fatal(err)
	}
	if err := f.call(f.s.boxSleep, api.IDParams{ID: "x"}); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("a sleep of a removed box: %v", err)
	}
	holdsNothing(t, f.s)
}

// While a box is created, only a delete changes it, and it calls the create off;
// nothing uses it until its setup has ended. A copy from it is refused rather
// than waited for, so boxes copied from each other can't wait for each other.
func TestBoxBeingCreated(t *testing.T) {
	const environment = "github.com/me/app"
	for _, stage := range []string{api.CreatingSetup, api.CreatingOnCreate} {
		t.Run(stage, func(t *testing.T) {
			s := newTestServer(t)
			reached, release := make(chan struct{}), make(chan struct{})
			var blocked atomic.Bool
			t.Cleanup(func() { close(release) })
			serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "worker", Class: "c1", Online: true, CPUs: 4, MemMiB: 8192}, rpc.Mux{
				api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
					if !p.Creating {
						t.Errorf("the machine wasn't told %s is being created", p.ID)
					}
					return api.Box{ID: p.ID, State: api.BoxRunning, Creating: api.CreatingSetup, Created: time.Now().UTC()}, nil
				}),
				api.BoxStatus: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
					return guestproto.Status{}, nil
				},
				api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
				api.BoxExec: rpc.Typed(func(ctx context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
					hook := slices.Contains(p.Argv, recipeDir+"/on-create.sh")
					checkout := slices.ContainsFunc(p.Argv, func(arg string) bool { return strings.Contains(arg, "git switch") })
					if stage == api.CreatingOnCreate && hook || stage == api.CreatingSetup && !hook && blocked.CompareAndSwap(false, true) {
						reached <- struct{}{}
						select {
						case <-release:
						case <-ctx.Done():
						}
					}
					if checkout {
						return rpc.ExitCode(0), out.Stdout([]byte("main\n"))
					}
					return rpc.ExitCode(0), nil
				}),
			}, nil)
			if _, err := s.store.addTestEnvironment(environment, "app"); err != nil {
				t.Fatal(err)
			}
			for _, err := range []error{
				s.store.putBox(api.Box{ID: "app-v1", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}),
				s.store.addTemplate(api.Template{Environment: environment, Version: 1, Box: "app-v1", VCPUs: 1, MemMiB: 1024, Created: time.Now()}),
				s.store.addTemplateBuild(environment, 1, "c1", "app-v1"),
			} {
				if err != nil {
					t.Fatal(err)
				}
			}
			create := background(func() error {
				_, err := s.forkEnvironment(context.Background(), api.ForkParams{ID: "work", Environment: environment, Credentials: []string{"*"}}, api.Box{}, io.Discard, io.Discard)
				return err
			})
			select {
			case <-reached:
			case err := <-create:
				t.Fatalf("create: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("the create never got there")
			}

			if b, err := s.store.box("work"); err != nil || b.Creating != stage {
				t.Fatalf("listed as %+v, %v", b, err)
			}
			refused := func(what string, err error) {
				t.Helper()
				if rpc.KindOf(err) != rpc.Conflict || err.Error() != "work is still being created" {
					t.Errorf("%s: %v", what, err)
				}
			}
			call := func(h rpc.Handler, params any) error {
				_, err := h(t.Context(), mustJSON(params), rpc.NewOutWriters(io.Discard, io.Discard))
				return err
			}
			b, _ := s.store.box("work")
			refused("sleep", call(s.boxSleep, api.IDParams{ID: "work"}))
			refused("copy", call(s.boxFork, api.ForkParams{ID: "other", Source: "work"}))
			_, err := s.resize(t.Context(), api.ResizeParams{ID: "work", MemMiB: 2048}, io.Discard, io.Discard)
			refused("resize", err)
			_, err = s.move(t.Context(), "work", moveOpts{mode: moveQueued}, io.Discard, io.Discard)
			refused("move", err)
			_, err = s.applyBoxNetwork(t.Context(), b, keys.EgressDeny, nil, api.InboundProxy)
			refused("network", err)
			_, err = s.publishVersion(t.Context(), nil, api.Environment{}, "work", api.TemplateParams{}, publishing{}, 0, io.Discard)
			refused("publish", err)
			_, err = s.awake(t.Context(), "work")
			if stage == api.CreatingSetup {
				refused("command", err)
				_, err = s.dialBoxPort(t.Context(), "work", 80)
				refused("port", err)
			} else if err != nil {
				t.Errorf("command during on-create.sh: %v", err)
			}
			if err := call(s.boxFork, api.ForkParams{ID: "work", Source: "app-v1"}); rpc.KindOf(err) != rpc.Conflict {
				t.Errorf("a second create of the name: %v", err)
			}

			if _, err := s.boxRm(t.Context(), api.RmParams{ID: "work"}); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if err := ends(t, create); rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "was deleted while it was being created") {
				t.Fatalf("the create: %v", err)
			}
			if _, err := s.store.box("work"); rpc.KindOf(err) != rpc.NotFound {
				t.Fatalf("after: %v", err)
			}
			if left, err := s.store.intents(); err != nil || len(left) != 0 {
				t.Fatalf("intents left: %+v, %v", left, err)
			}
			holdsNothing(t, s)
		})
	}
}

// A machine short of memory puts a box to sleep whoever has it. Only its holder
// could wake it, so its holder's command does; a copy of it is refused.
func TestBoxPutToSleepUnderItsHolder(t *testing.T) {
	f := newMovingFixture(t)
	w, err := f.s.worker("w-src")
	if err != nil {
		t.Fatal(err)
	}
	command := func(ctx context.Context) error {
		dial := f.s.commandConn(w, "x", false)
		for {
			if conn, err := dial(ctx); err == nil {
				conn.Close()
			} else if rpc.KindOf(err) == rpc.Conflict || ctx.Err() != nil {
				return err
			}
		}
	}
	shared, release, err := f.s.share(t.Context(), "x", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ends(t, background(func() error { return command(shared) })); !strings.Contains(err.Error(), "x was put to sleep meanwhile") {
		t.Fatal(err)
	}
	release()

	held, release, _ := f.s.tryHold(t.Context(), "x", holdOpen, "being created")
	ctx, cancel := context.WithCancel(held)
	done := background(func() error { return command(ctx) })
	eventually(t, "its holder didn't wake it", func() bool { return f.asked("src:" + api.BoxWake) })
	cancel()
	ends(t, done)
	release()
	holdsNothing(t, f.s)
}

// A move that waited for the box and gave up isn't listed again when the
// holder's own move ends.
func TestQueuedMoveThatLeft(t *testing.T) {
	f := newMovingFixture(t)
	held, release, _ := f.s.tryHold(t.Context(), "x", holdOpen, "being resized")
	ctx, cancel := context.WithCancel(t.Context())
	queued := background(func() error {
		_, err := f.s.move(ctx, "x", moveOpts{to: "dst"}, io.Discard, io.Discard)
		return err
	})
	waits(t, queued)
	_, _, _, done, err := f.s.startMove(held, "x", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := ends(t, queued); err == nil {
		t.Fatal("moved without the box")
	}
	done()
	release()
	if n := len(f.s.moves); n != 0 {
		t.Fatalf("%d moves still listed", n)
	}
	holdsNothing(t, f.s)
}

// A wake writes the box's logins. Put to sleep again meanwhile, those commands
// end rather than wait for the wake they are part of.
func TestBoxPutToSleepAsItWakes(t *testing.T) {
	f := newMovingFixture(t)
	// Its guest is gone each time, as for a box put to sleep.
	serveWorkerWithStreams(t, f.s, "w-src", api.Worker{Name: "src", Class: "intel"}, rpc.Mux{
		api.BoxWake: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			t.Error("woken by its own wake")
			return nil, errors.New("asleep")
		},
	}, rpc.Streams{api.BoxGuest: func(context.Context, json.RawMessage, net.Conn) error { return nil }})
	w, err := f.s.worker("w-src")
	if err != nil {
		t.Fatal(err)
	}
	held, release, _ := f.s.tryHold(t.Context(), "x", holdOpen, "being woken")
	defer release()
	for name, write := range map[string]func() error{
		"logins": func() error { return f.s.writeLogins(held, w, "x") },
		"keys":   func() error { return f.s.boxKeys(held, w, "x") },
		"GitHub": func() error { return f.s.writeGitHub(held, w, "x", false, false) },
	} {
		if err := ends(t, background(write)); rpc.KindOf(err) != rpc.Conflict {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRunHeadlessTellsWhyItWaits(t *testing.T) {
	f := newMovingFixture(t)
	_, release, _ := f.s.tryHold(t.Context(), "x", holdSleep, "being put to sleep")
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	got := make(chan string, 1)
	done := background(func() error {
		return f.s.runHeadless(ctx, api.RunParams{ID: "x", Agent: "claude", Prompt: "hi"}, func(ev headless.Event) error {
			if ev.Type == headless.EventStderr && strings.Contains(ev.Text, "x is being put to sleep") {
				select {
				case got <- ev.Text:
				default:
				}
			}
			return nil
		})
	})
	select {
	case <-got:
		cancel()
		_ = ends(t, done)
	case <-time.After(2 * time.Second):
		cancel()
		_ = ends(t, done)
		t.Fatal("runHeadless waited without saying why")
	}
}
