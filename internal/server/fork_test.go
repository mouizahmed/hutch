package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestForkEnvironmentOnCreate(t *testing.T) {
	const environment = "github.com/me/app"
	for _, tc := range []struct {
		name string
		code rpc.ExitCode
		err  error
		warn string
	}{
		{name: "success"},
		{name: "nonzero", code: 7, warn: "exited 7"},
		{name: "disconnected", err: io.ErrUnexpectedEOF, warn: "unexpected EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			hook := make(chan api.ExecParams, 1)
			forked := make(chan api.ForkParams, 1)
			serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "worker", Class: "c1", Online: true, CPUs: 4, MemMiB: 8192}, rpc.Mux{
				api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
					forked <- p
					return api.Box{ID: p.ID, State: api.BoxRunning, Created: time.Now().UTC()}, nil
				}),
				api.BoxExec: rpc.Typed(func(_ context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
					if slices.Contains(p.Argv, recipeDir+"/on-create.sh") {
						hook <- p
						if tc.err != nil {
							return nil, tc.err
						}
						return tc.code, out.Stdout([]byte("hook output\n"))
					}
					if slices.ContainsFunc(p.Argv, func(arg string) bool { return strings.Contains(arg, "git switch") }) {
						return rpc.ExitCode(0), out.Stdout([]byte("main\n"))
					}
					return rpc.ExitCode(0), nil
				}),
			}, nil)
			if _, err := s.store.addTestEnvironment(environment, "app"); err != nil {
				t.Fatal(err)
			}
			if err := s.store.putBox(api.Box{ID: "app-v1", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if err := s.store.addTemplate(api.Template{Environment: environment, Version: 1, Box: "app-v1", VCPUs: 1, MemMiB: 1024, Created: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if err := s.store.addTemplateBuild(environment, 1, "c1", "app-v1"); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			b, err := s.forkEnvironment(ctx, api.ForkParams{ID: "work", Environment: environment, Credentials: []string{"*"}}, api.Box{}, &stdout, &stderr)
			if err != nil || b.ID != "work" || b.State != api.BoxRunning {
				t.Fatalf("fork = %+v, %v", b, err)
			}
			// A template version's fork may cold boot with the machine's guest (HUTCH-201).
			if p := <-forked; !p.FreshGuest || p.Source != "app-v1" {
				t.Errorf("worker got fork %+v, want app-v1 with fresh_guest", p)
			}
			select {
			case p := <-hook:
				if p.Dir != workspace {
					t.Errorf("hook request = %+v", p)
				}
			default:
				t.Fatal("hook did not run")
			}
			if tc.err == nil && !strings.Contains(stdout.String(), "hook output\n") {
				t.Errorf("stdout = %q", stdout.String())
			}
			if tc.warn == "" {
				if stderr.Len() > 0 {
					t.Errorf("unexpected stderr = %q", stderr.String())
				}
			} else if !strings.Contains(stderr.String(), "warning: on-create.sh failed") || !strings.Contains(stderr.String(), tc.warn) {
				t.Errorf("stderr = %q, want on-create warning with %q", stderr.String(), tc.warn)
			}
		})
	}
}

// A fork of an environment box is an environment box: stored under its own uid, on its
// own branch, with the source's base (MOU-91).
func TestForkEnvironmentBox(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu    sync.Mutex
		forks []api.ForkParams
		execs [][]string
		snaps []string
	)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Online: true, CPUs: 4, MemMiB: 8192}, rpc.Mux{
		api.BoxSnapshot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			snaps = append(snaps, p.ID)
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Generation: 2, Created: time.Now().UTC()}, nil
		},
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			forks = append(forks, p)
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: "base", VCPUs: 2, MemMiB: 2048, Created: time.Now().UTC()}, nil
		},
		api.BoxExec: func(_ context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			execs = append(execs, p.Argv)
			mu.Unlock()
			if len(p.Argv) > 3 && strings.Contains(p.Argv[2], "git switch") {
				stdout, _ := out.Writers()
				_, _ = io.WriteString(stdout, p.Argv[5]+"\n") // the base it was given
			}
			return rpc.ExitCode(0), nil
		},
	}, nil)
	if _, err := s.store.addEnvironment(api.Environment{ID: "p1", Slug: "p1", Repos: []api.EnvironmentRepo{{Repo: "github.com/me/p1", Path: api.RootPath}}}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "src", Worker: "w1", State: "asleep", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	recordOpen(t, s, "src")
	if err := s.store.putMeta("src", boxMeta{environment: "p1", commits: map[string]string{api.RootPath: "abc"}, version: 3, uid: "b-src"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxGit("src", "hutch/src", "develop"); err != nil {
		t.Fatal(err)
	}

	fork := func(p api.ForkParams) api.Box {
		t.Helper()
		raw, _ := json.Marshal(p)
		res, err := s.boxFork(t.Context(), raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.(api.Box)
	}
	all := []string{"*"}
	// fresh_guest is the server's to set: a fork of a user box keeps its memory.
	named := fork(api.ForkParams{Source: "src", ID: "f1", Branch: "feature-x", Credentials: all, FreshGuest: true})
	plain := fork(api.ForkParams{Source: "src", ID: "f2", Credentials: all})

	for _, c := range []struct {
		b      api.Box
		branch string
	}{{named, "feature-x"}, {plain, "hutch/f2"}} {
		if c.b.Environment != "p1" || c.b.Branch != c.branch || c.b.Base != "develop" {
			t.Errorf("%s: environment %q branch %q base %q, want p1 %s develop", c.b.ID, c.b.Environment, c.b.Branch, c.b.Base, c.branch)
		}
		if c.b.UID == "" || c.b.UID == "b-src" {
			t.Errorf("%s: uid %q, want its own", c.b.ID, c.b.UID)
		}
		st, err := s.storeOf(c.b)
		if err != nil || st.Environment != "p1" || !strings.HasSuffix(st.Prefix, "/boxes/"+c.b.UID) {
			t.Errorf("%s: storeOf = %+v, %v", c.b.ID, st, err)
		}
		m, _ := s.store.meta(c.b.ID)
		if m.commits[api.RootPath] != "abc" || m.version != 3 {
			t.Errorf("%s: meta %+v, want the source's commit and version", c.b.ID, m)
		}
	}
	mu.Lock()
	for _, p := range forks {
		if p.Store == nil || p.Store.Environment != "p1" || p.Branch != "" || p.FreshGuest {
			t.Errorf("worker got fork %s with store %+v, branch %q, fresh guest %v", p.ID, p.Store, p.Branch, p.FreshGuest)
		}
	}
	if !slices.ContainsFunc(execs, func(a []string) bool { return len(a) > 4 && a[4] == "feature-x" }) {
		t.Errorf("no exec switched to feature-x: %q", execs)
	}
	mu.Unlock()

	raw, _ := json.Marshal(api.ForkParams{Source: "src", ID: "f3", Branch: "-x", Credentials: all})
	if _, err := s.boxFork(t.Context(), raw, nil); err == nil {
		t.Error("fork with branch -x succeeded")
	}

	// A running environment box is checkpointed, then forked from that checkpoint,
	// and runs on (HUTCH-150).
	if err := s.store.putBox(api.Box{ID: "live", Worker: "w1", State: "running", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	recordOpen(t, s, "live")
	if err := s.store.putMeta("live", boxMeta{environment: "p1", commits: map[string]string{api.RootPath: "abc"}, version: 3, uid: "b-live"}); err != nil {
		t.Fatal(err)
	}
	f4, _, err := s.forkBoxFromReq(t.Context(), &api.APIToken{Scopes: []string{"admin"}}, "live", forkHTTPRequest{Name: "f4"})
	if err != nil || f4.ID != "f4" || f4.Environment != "p1" {
		t.Fatalf("fork of a running environment box = %+v, %v", f4, err)
	}
	if live, err := s.store.box("live"); err != nil || live.State != api.BoxRunning || live.Generation != 2 {
		t.Fatalf("source after fork = %+v, %v; want running at its checkpoint", live, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(snaps, []string{"live"}) || forks[len(forks)-1].Source != "live" {
		t.Errorf("snapshots %v, last fork %+v: want live checkpointed, then forked", snaps, forks[len(forks)-1])
	}
}

// hutch fork: a running box is checkpointed, then forked into a running copy
// that keeps the source running; a sleeping box is forked from its snapshot
// without a new checkpoint; a token that can't reach the source is refused
// before anything runs.
func TestForkNow(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu    sync.Mutex
		forks []api.ForkParams
		snaps []string
	)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Online: true, CPUs: 4, MemMiB: 8192}, rpc.Mux{
		api.BoxSnapshot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			snaps = append(snaps, p.ID)
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Generation: 2, Created: time.Now().UTC()}, nil
		},
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			forks = append(forks, p)
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: "base", VCPUs: 2, MemMiB: 2048, Created: time.Now().UTC()}, nil
		},
	}, nil)
	for id, state := range map[string]api.BoxState{"live": api.BoxRunning, "napping": api.BoxAsleep} {
		if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: state, Generation: 1, Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		recordOpen(t, s, id)
	}
	fork := func(src, name string) (api.Box, error) {
		raw, _ := json.Marshal(api.ForkParams{Source: src, ID: name})
		res, err := s.boxForkNow(t.Context(), raw, nil)
		if err != nil {
			return api.Box{}, err
		}
		return res.(api.Box), nil
	}

	b, err := fork("live", "live-copy")
	if err != nil || b.ID != "live-copy" || b.State != api.BoxRunning {
		t.Fatalf("fork of a running box = %+v, %v; want a running copy", b, err)
	}
	if src, _ := s.store.box("live"); src.State != api.BoxRunning {
		t.Fatalf("source after fork = %q, want running", src.State)
	}
	mu.Lock()
	if !slices.Equal(snaps, []string{"live"}) || forks[len(forks)-1].Source != "live" {
		t.Errorf("snapshots %v, last fork %+v: want live checkpointed, then forked", snaps, forks[len(forks)-1])
	}
	mu.Unlock()

	b, err = fork("napping", "")
	if err != nil || !strings.HasPrefix(b.ID, "napping-fork-") {
		t.Fatalf("fork of a sleeping box = %+v, %v; want a copy named napping-fork-*", b, err)
	}
	mu.Lock()
	if !slices.Equal(snaps, []string{"live"}) || forks[len(forks)-1].Source != "napping" {
		t.Errorf("snapshots %v, last fork %+v: a sleeping box is forked from its snapshot, not checkpointed", snaps, forks[len(forks)-1])
	}
	nForks := len(forks)
	mu.Unlock()

	scoped := &api.APIToken{Scopes: []string{"boxes:write"}, Boxes: []string{"mine"}}
	if _, status, err := s.forkBoxFromReq(t.Context(), scoped, "live", forkHTTPRequest{Name: "mine"}); status != http.StatusForbidden || err == nil {
		t.Fatalf("fork of a box the token can't reach: status %d, %v; want 403", status, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(forks) != nForks || len(snaps) != 1 {
		t.Errorf("a refused fork reached the worker: %d forks, snapshots %v", len(forks)-nForks, snaps)
	}
}

// A fork has selected v1 and reached the worker, but the lead has not recorded
// its base yet. Publishing newer versions must not make v1 removable in this gap.
func TestTemplateForkProtectsVersion(t *testing.T) {
	const environment = "github.com/me/app"
	for _, template := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("template=%t/fail=%t", template, fail), func(t *testing.T) {
				s := newTestServer(t)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				selected := make(chan api.ForkParams, 2)
				resume := make(chan struct{})
				firstResume := make(chan struct{})
				serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "worker", Class: "c1", Online: true, CPUs: 4, MemMiB: 8192}, rpc.Mux{
					api.BoxFork: rpc.Typed(func(ctx context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
						selected <- p
						wait := resume
						if p.ID == "first" {
							wait = firstResume
						}
						select {
						case <-wait:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
						if fail || p.ID == "first" {
							return nil, errors.New("fork failed")
						}
						return api.Box{ID: p.ID, State: api.BoxRunning, Created: time.Now()}, nil
					}),
					api.BoxRm: rpc.Typed(func(context.Context, api.IDParams, *rpc.Out) (any, error) { return nil, nil }),
				}, nil)
				if _, err := s.store.addTestEnvironment(environment, "app"); err != nil {
					t.Fatal(err)
				}
				publish := func(n int) {
					t.Helper()
					id := fmt.Sprintf("app-v%d", n)
					if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: api.BoxAsleep, Created: time.Now()}); err != nil {
						t.Fatal(err)
					}
					if err := s.store.putMeta(id, boxMeta{environment: environment, kind: api.BoxVersion}); err != nil {
						t.Fatal(err)
					}
					if err := s.store.addTemplate(api.Template{Environment: environment, Version: n, Commits: map[string]string{api.RootPath: fmt.Sprintf("c%d", n)}, Box: id, VCPUs: 1, MemMiB: 1024, Created: time.Now()}); err != nil {
						t.Fatal(err)
					}
					if err := s.store.addTemplateBuild(environment, n, "c1", id); err != nil {
						t.Fatal(err)
					}
				}
				publish(1)
				fork := func(id string, done chan<- error) {
					var err error
					if template {
						raw, _ := json.Marshal(api.TemplateParams{Environment: environment, Credentials: []string{"*"}})
						_, err = s.templateBox(ctx, raw, nil)
					} else {
						_, err = s.forkEnvironment(ctx, api.ForkParams{ID: id, Environment: environment, Credentials: []string{"*"}}, api.Box{}, io.Discard, io.Discard)
					}
					done <- err
				}
				waitSelected := func() {
					t.Helper()
					select {
					case p := <-selected:
						if p.Source != "app-v1" {
							t.Fatalf("fork source = %s", p.Source)
						}
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				waitDone := func(done <-chan error, wantFailure bool) {
					t.Helper()
					select {
					case err := <-done:
						if (err != nil) != wantFailure {
							t.Fatalf("fork error = %v, want failure %t", err, wantFailure)
						}
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				first := make(chan error, 1)
				if !template {
					go fork("first", first)
					waitSelected()
				}
				done := make(chan error, 1)
				go fork("work", done)
				waitSelected()
				publish(2)
				publish(3) // v1 is now beyond the default retention of two.
				protected := func() {
					t.Helper()
					_, err := s.removeTemplateVersion(ctx, api.TemplateRmParams{Environment: environment, Version: 1})
					if rpc.KindOf(err) != rpc.Conflict {
						t.Fatalf("remove v1 = %v, want conflict", err)
					}
					s.pruneVersions(ctx, environment)
					versions, err := s.store.templates(environment)
					if err != nil || len(versions) != 3 {
						t.Fatalf("versions after prune = %+v, %v", versions, err)
					}
					if _, err := s.store.box("app-v1"); err != nil {
						t.Fatalf("v1 box disappeared: %v", err)
					}
				}
				protected()
				if !template {
					close(firstResume)
					waitDone(first, true)
					protected() // One failed fork must not release the other's pin.
				}
				close(resume)
				waitDone(done, fail)
				if pins := s.forksInFlight(); len(pins) != 0 {
					t.Fatalf("fork pins leaked: %v", pins)
				}
				if fail {
					s.pruneVersions(ctx, environment)
					versions, err := s.store.templates(environment)
					if err != nil || len(versions) != 2 {
						t.Fatalf("versions after failed fork = %+v, %v", versions, err)
					}
				} else {
					id := "work"
					if template {
						id = "app-template"
					}
					meta, err := s.store.meta(id)
					if err != nil || meta.version != 1 {
						t.Fatalf("fork base = %+v, %v", meta, err)
					}
					protected() // Persisted metadata takes over after the pin is gone.
					if _, err := s.removeTemplateVersion(ctx, api.TemplateRmParams{Environment: environment, Version: 1, Force: true}); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}
