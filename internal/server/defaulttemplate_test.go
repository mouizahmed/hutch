package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// buildServer is a lead with one machine whose boots and commands the test
// decides, and that machine.
func buildServer(t *testing.T, boot, command func(ctx context.Context) error) (*Server, *workerConn) {
	t.Helper()
	s := newTestServer(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
		api.BoxBoot: rpc.Typed(func(ctx context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
			if err := boot(ctx); err != nil {
				return nil, err
			}
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, Created: time.Now().UTC()}, nil
		}),
		api.BoxExec: func(ctx context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
			return rpc.ExitCode(0), command(ctx)
		},
	}, nil)
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	return s, w
}

func works(context.Context) error { return nil }

type built struct {
	out string
	err error
}

func ensure(ctx context.Context, s *Server, w *workerConn) <-chan built {
	done := make(chan built, 1)
	go func() {
		out := &lockedBuffer{}
		_, err := s.ensureDefaultTemplate(ctx, w, out)
		done <- built{out.String(), err}
	}()
	return done
}

func result(t *testing.T, done <-chan built) built {
	t.Helper()
	select {
	case b := <-done:
		return b
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting for the default template")
		return built{}
	}
}

// Everyone who needs the template follows one build, and a caller that leaves
// doesn't end it for the others.
func TestDefaultTemplateBuildIsShared(t *testing.T) {
	var boots atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	s, w := buildServer(t, func(ctx context.Context) error {
		if boots.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}, works)
	ctx, cancel := context.WithCancel(t.Context())
	leaver := ensure(ctx, s, w)
	<-entered
	stayer := ensure(t.Context(), s, w)
	cancel()
	if b := result(t, leaver); !errors.Is(b.err, context.Canceled) {
		t.Fatalf("the caller that left got %v, want its cancel", b.err)
	}
	close(release)
	b := result(t, stayer)
	if b.err != nil {
		t.Fatal(b.err)
	}
	for _, want := range []string{"Waiting for this machine's default template", "build the default template", "save the default template"} {
		if !strings.Contains(b.out, want) {
			t.Errorf("the caller wasn't told %q:\n%s", want, b.out)
		}
	}
	if n := boots.Load(); n != 1 {
		t.Errorf("%d builds, want 1", n)
	}
}

// A step that makes no progress, or fails, ends the build with an error that
// names it; hutch doctor shows it, and the next caller builds again.
func TestDefaultTemplateBuildFailsAndIsBuiltAgain(t *testing.T) {
	defer func(boot, step time.Duration) { bootLimit, stepStall = boot, step }(bootLimit, stepStall)
	bootLimit, stepStall = 500*time.Millisecond, 500*time.Millisecond
	hang := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	for _, c := range []struct {
		name          string
		boot, command func(context.Context) error
		want          string
	}{
		{"boot stalls", hang, works, "start hutch-default-w1: no progress for 500ms"},
		{"install stalls", works, hang, "install agent-browser and tuistory: no progress for 500ms"},
		{"boot fails", func(context.Context) error { return errors.New("no kernel") }, works, "no kernel"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var broken atomic.Bool
			broken.Store(true)
			through := func(f func(context.Context) error) func(context.Context) error {
				return func(ctx context.Context) error {
					if broken.Load() {
						return f(ctx)
					}
					return nil
				}
			}
			s, w := buildServer(t, through(c.boot), through(c.command))
			// No agents: the tools are the one install step.
			if _, _, err := s.store.putConfig("user", 0, "version = 1\nagents = [\"none\"]\n"); err != nil {
				t.Fatal(err)
			}
			first, second := ensure(t.Context(), s, w), ensure(t.Context(), s, w)
			for _, done := range []<-chan built{first, second} {
				if b := result(t, done); b.err == nil || !strings.Contains(b.err.Error(), c.want) {
					t.Fatalf("got %v, want %q", b.err, c.want)
				}
			}
			if detail := defaultTemplateWarning(t, s); !strings.Contains(detail, c.want) {
				t.Errorf("doctor says %q, want the failure", detail)
			}
			broken.Store(false)
			if b := result(t, ensure(t.Context(), s, w)); b.err != nil {
				t.Fatalf("after the failure: %v", b.err)
			}
			if detail := defaultTemplateWarning(t, s); detail != "" {
				t.Errorf("doctor still says %q", detail)
			}
		})
	}
}

func defaultTemplateWarning(t *testing.T, s *Server) string {
	t.Helper()
	res, err := s.doctor(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range res.(api.DoctorResult).Checks {
		if c.Name == "default template" {
			return c.Detail
		}
	}
	return ""
}

// Output starts a step's limit again.
func TestBoundedStep(t *testing.T) {
	err := bounded(t.Context(), 200*time.Millisecond, io.Discard, io.Discard, func(ctx context.Context, stdout, _ io.Writer) error {
		for range 6 {
			time.Sleep(60 * time.Millisecond)
			_, _ = stdout.Write([]byte("."))
		}
		return ctx.Err()
	})
	if err != nil {
		t.Errorf("a step still writing was stopped: %v", err)
	}
}

// hutchd's stop doesn't wait for a build that nobody waits for.
func TestStopDoesNotWaitForADefaultTemplateBuild(t *testing.T) {
	entered := make(chan struct{})
	s, w := buildServer(t, func(ctx context.Context) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}, works)
	op, err := s.startDefaultTemplate(w)
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	drained := make(chan struct{})
	go func() {
		s.Drain(time.Hour)
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		t.Fatal("the stop waits for the build")
	}
	op.cancel()
	<-op.done
}

// The template is ready only once its build has finished: a hutchd that stops
// mid-build leaves a box that the next caller replaces.
func TestHalfBuiltDefaultTemplateIsNotReady(t *testing.T) {
	var boots atomic.Int32
	var s *Server
	s, w := buildServer(t, func(context.Context) error { boots.Add(1); return nil }, func(context.Context) error {
		if m, err := s.store.meta("hutch-default-w1"); err != nil || len(m.commits) != 0 {
			return errors.New("marked ready while building")
		}
		return nil
	})
	for range 2 {
		if b := result(t, ensure(t.Context(), s, w)); b.err != nil {
			t.Fatal(b.err)
		}
	}
	if n := boots.Load(); n != 1 {
		t.Errorf("%d builds, want 1", n)
	}
}

// A box whose policy can't be set is put to sleep, unless it was replaced
// meanwhile by another under its name (HUTCH-349).
func TestSleepUnsyncedLeavesAReplacedBox(t *testing.T) {
	var slept atomic.Int32
	var replace atomic.Bool
	s := newTestServer(t)
	b := api.Box{ID: "b", Worker: "w1", State: api.BoxRunning, Created: time.Now().UTC()}
	put := func() {
		if err := s.store.putBox(b); err != nil {
			t.Error(err)
		}
		recordOpen(t, s, b.ID)
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxNetwork: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			if replace.Load() {
				if err := s.store.deleteBox(b.ID, "replaced"); err != nil {
					t.Error(err)
				}
				b.Created = b.Created.Add(time.Second)
				put()
			}
			return nil, errors.New("no box")
		},
		api.BoxSleep: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			slept.Add(1)
			return s.store.box(p.ID)
		}),
	}, nil)
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	put()
	for _, c := range []struct {
		replaced bool
		want     int32
	}{{true, 0}, {false, 1}} {
		replace.Store(c.replaced)
		s.syncNetworks(t.Context(), w, []api.Box{b})
		if n := slept.Load(); n != c.want {
			t.Errorf("replaced=%v: slept %d times, want %d", c.replaced, n, c.want)
		}
	}
}
