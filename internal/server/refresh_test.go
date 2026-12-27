package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const refreshEnvironment = "github.com/me/app"

// refreshWorker is a worker on which every fork of app-v1 is stale. It records
// the boxes each call touched; hold, when set, is called with a call's method
// and box before it runs.
type refreshWorker struct {
	mu      sync.Mutex
	touched map[string][]string // box → methods
	forks   []api.ForkParams
	execs   []api.ExecParams // on the refresh box
	current bool             // v1's guest is current: no fork of it is stale
	files   []api.FilesParams
}

func (rw *refreshWorker) touch(box, method string) {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	rw.touched[box] = append(rw.touched[box], method)
}

func (rw *refreshWorker) refreshForks() int {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	n := 0
	for _, p := range rw.forks {
		if p.ID == "app-v1-refresh" {
			n++
		}
	}
	return n
}

func serveRefreshWorker(t *testing.T, s *Server, memMiB int, hold func(method, box string)) *refreshWorker {
	t.Helper()
	rw := &refreshWorker{touched: map[string][]string{}}
	if hold == nil {
		hold = func(string, string) {}
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "worker", Class: "c1", Online: true, CPUs: 8, MemMiB: memMiB}, rpc.Mux{
		api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
			rw.touch(p.ID, api.BoxFork)
			rw.mu.Lock()
			rw.forks = append(rw.forks, p)
			rw.mu.Unlock()
			hold(api.BoxFork, p.ID)
			src, _ := s.store.box(p.Source)
			return api.Box{ID: p.ID, State: api.BoxRunning, VCPUs: src.VCPUs, MemMiB: src.MemMiB, Created: time.Now().UTC(),
				StaleGuest: p.FreshGuest && p.Source == "app-v1" && !rw.current}, nil
		}),
		api.BoxExec: rpc.Typed(func(_ context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
			rw.touch(p.ID, api.BoxExec)
			if p.ID == "app-v1-refresh" {
				rw.mu.Lock()
				rw.execs = append(rw.execs, p)
				rw.mu.Unlock()
			}
			if len(p.Argv) == 2 && p.Argv[0] == "cat" && p.Argv[1] == guestproto.InitStatusPath {
				return rpc.ExitCode(0), out.Stdout([]byte("[]"))
			}
			return rpc.ExitCode(0), nil
		}),
		api.BoxSleep: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			rw.touch(p.ID, api.BoxSleep)
			hold(api.BoxSleep, p.ID)
			b, _ := s.store.box(p.ID)
			b.State, b.Generation = api.BoxAsleep, b.Generation+1
			return b, nil
		}),
		api.BoxFiles: rpc.Typed(func(_ context.Context, p api.FilesParams, _ *rpc.Out) (any, error) {
			rw.mu.Lock()
			defer rw.mu.Unlock()
			rw.files = append(rw.files, p)
			return nil, nil
		}),
		api.BoxRename: rpc.Typed(func(_ context.Context, p api.RenameParams, _ *rpc.Out) (any, error) {
			rw.touch(p.ID, api.BoxRename)
			hold(api.BoxRename, p.ID)
			b, _ := s.store.box(p.ID)
			b.ID, b.State = p.NewID, api.BoxAsleep
			return b, nil
		}),
		api.BoxRm: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			rw.touch(p.ID, api.BoxRm)
			return nil, nil
		}),
	}, nil)
	return rw
}

// setupStaleTemplate gives the environment v1, built at c1 with secrets d1 and the
// claude login, and a template box holding hand changes.
func setupStaleTemplate(t *testing.T, s *Server) api.TemplateParams {
	t.Helper()
	if _, err := s.store.addTestEnvironment(refreshEnvironment, "app"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "app-v1", Worker: "w1", State: api.BoxAsleep, VCPUs: 1, MemMiB: 1024, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("app-v1", boxMeta{environment: refreshEnvironment, kind: api.BoxVersion, commits: map[string]string{api.RootPath: "c1"}, secrets: secretRecord{".env": {"d1"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("app-v1", []string{"default:claude"}); err != nil {
		t.Fatal(err)
	}
	agents, err := s.agentSetKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.addTemplate(api.Template{Environment: refreshEnvironment, Version: 1, Commits: map[string]string{api.RootPath: "c1"}, Box: "app-v1", VCPUs: 1, MemMiB: 1024, Created: time.Now(), Image: "ubuntu@sha256:1", Agents: agents}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.addTemplateBuild(refreshEnvironment, 1, "c1", "app-v1"); err != nil {
		t.Fatal(err)
	}
	p := api.TemplateParams{Environment: refreshEnvironment, Commits: map[string]string{api.RootPath: "c1"}, QuietTimeout: time.Second, Credentials: []string{"claude"}}
	raw, _ := json.Marshal(p)
	if err := s.store.setTemplateParams(refreshEnvironment, 1, string(raw)); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "app-template", Worker: "w1", State: api.BoxRunning, VCPUs: 1, MemMiB: 1024, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("app-template", boxMeta{environment: refreshEnvironment, kind: api.BoxTemplate, commits: map[string]string{api.RootPath: "c2"}, verified: true}); err != nil {
		t.Fatal(err)
	}
	agents, err = s.agentSetKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.setAgents("app-template", agents); err != nil {
		t.Fatal(err)
	}
	return p
}

func forkStale(ctx context.Context, s *Server, id string) error {
	b, err := s.forkEnvironment(ctx, api.ForkParams{ID: id, Environment: refreshEnvironment, Credentials: []string{"*"}}, api.Box{}, io.Discard, io.Discard)
	if err == nil && b.StaleGuest {
		return fmt.Errorf("%s: the fork result still says stale_guest", id)
	}
	return err
}

func waitRefreshed(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if !s.live.has("refresh " + refreshEnvironment) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the refresh did not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Concurrent stale forks start exactly one refresh, which publishes v2 with v1's
// commit, secrets, image, logins and settings, without touching the template box,
// and the forks don't wait for it.
func TestStaleForkRefreshesTemplateOnce(t *testing.T) {
	s := newTestServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release := make(chan struct{})
	rw := serveRefreshWorker(t, s, 64<<10, func(method, box string) {
		if method == api.BoxFork && box == "app-v1-refresh" {
			<-release
		}
	})
	p := setupStaleTemplate(t, s)

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := range 3 {
		wg.Go(func() { errs <- forkStale(ctx, s, fmt.Sprintf("work%d", i)) })
	}
	wg.Wait() // with the refresh still held in its fork
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	waitRefreshed(t, s)

	if n := rw.refreshForks(); n != 1 {
		t.Fatalf("refresh forks = %d, want 1", n)
	}
	versions, err := s.store.templates(refreshEnvironment)
	if err != nil || len(versions) != 2 {
		t.Fatalf("versions = %+v, %v", versions, err)
	}
	v2 := versions[0]
	if v2.Version != 2 || v2.Box != "app-v2" || v2.RootCommit() != "c1" || v2.Image != "ubuntu@sha256:1" {
		t.Fatalf("v2 = %+v", v2)
	}
	p.Agents = s.agentNames(p.Recipe["hutch.toml"])
	if raw, _ := s.store.templateParams(refreshEnvironment, 2); raw != func() string { b, _ := json.Marshal(p); return string(b) }() {
		t.Errorf("v2 params = %s", raw)
	}
	if logins, _ := s.store.boxCredentials("app-v2"); !slices.Equal(logins, []string{"default:claude"}) {
		t.Errorf("v2 logins = %v", logins)
	}
	if m, err := s.store.meta("app-v2"); err != nil || m.kind != api.BoxVersion || m.commits[api.RootPath] != "c1" || !m.secrets.equal(secretRecord{".env": {"d1"}}) {
		t.Errorf("v2 meta = %+v, %v", m, err)
	}
	if _, err := s.store.box("app-v1-refresh"); err == nil {
		t.Error("the refresh box is still there")
	}
	rw.mu.Lock()
	templateCalls := rw.touched["app-template"]
	rw.mu.Unlock()
	if calls := templateCalls; len(calls) > 0 {
		t.Errorf("the template box was touched: %v", calls)
	}
	if b, err := s.store.box("app-template"); err != nil || b.State != api.BoxRunning {
		t.Errorf("template box = %+v, %v", b, err)
	}
	for _, f := range rw.forks {
		if f.ID == "app-v1-refresh" && (!f.FreshGuest || f.Source != "app-v1") {
			t.Errorf("refresh fork = %+v", f)
		}
	}
	if pins := s.forksInFlight(); len(pins) != 0 {
		t.Errorf("fork pins leaked: %v", pins)
	}
}

// A refresh and a template publish finishing in either order get distinct
// version numbers; a refresh that finds a newer version published gives way.
func TestRefreshRacesPublish(t *testing.T) {
	for _, publishFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("publishFirst=%t", publishFirst), func(t *testing.T) {
			s := newTestServer(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			second := "app-v1-refresh" // held at its backup until the other has published
			if !publishFirst {
				second = "app-template"
			}
			published, refreshForked := make(chan struct{}), make(chan struct{})
			rw := serveRefreshWorker(t, s, 64<<10, func(method, box string) {
				switch {
				case method == api.BoxFork && box == "app-v1-refresh":
					close(refreshForked)
				case method == api.BoxSleep && box == "app-template":
					<-refreshForked // both race to publish
				}
				if method == api.BoxSleep && box == second {
					<-published
				}
			})
			setupStaleTemplate(t, s)

			snap := make(chan error, 1)
			go func() {
				raw, _ := json.Marshal(api.TemplateParams{Environment: refreshEnvironment, Commits: map[string]string{api.RootPath: "c2"}, QuietTimeout: time.Second})
				_, err := s.templatePublish(ctx, raw, rpc.NewOutWriters(io.Discard, io.Discard))
				snap <- err
			}()
			if err := forkStale(ctx, s, "work"); err != nil {
				t.Fatal(err)
			}
			// Let the second through once the first has published v2.
			for {
				if vs, _ := s.store.templates(refreshEnvironment); len(vs) == 2 {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("nothing published v2")
				case <-time.After(10 * time.Millisecond):
				}
			}
			close(published)
			if err := <-snap; err != nil {
				t.Fatal(err)
			}
			waitRefreshed(t, s)

			versions, err := s.store.templates(refreshEnvironment)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, v := range versions {
				got = append(got, fmt.Sprintf("v%d@%s", v.Version, v.RootCommit()))
			}
			want := []string{"v3@c2", "v2@c1", "v1@c1"} // the refresh first, then the backup
			if publishFirst {
				want = []string{"v2@c2", "v1@c1"} // the refresh of v1 gave way
				rw.mu.Lock()
				calls := rw.touched["app-v1-refresh"]
				rw.mu.Unlock()
				if !slices.Contains(calls, api.BoxRm) {
					t.Errorf("the superseded refresh box wasn't removed: %v", calls)
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("versions = %v, want %v", got, want)
			}
			if _, err := s.store.box("app-v1-refresh"); err == nil {
				t.Error("the refresh box is still there")
			}
		})
	}
}

// waitForVersions waits until the environment has n template versions.
func waitForVersions(t *testing.T, s *Server, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if vs, _ := s.store.templates(refreshEnvironment); len(vs) == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the environment never had %d versions", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func fastRoomPoll(t *testing.T) {
	old := defaultWaits
	defaultWaits.room = 20 * time.Millisecond
	t.Cleanup(func() { defaultWaits = old })
}

// On a machine that fits one template-sized box, the fork that triggered the
// refresh holds the room. The refresh waits, without holding up the fork, and
// runs once that box is gone.
func TestRefreshWaitsForRoom(t *testing.T) {
	fastRoomPoll(t)
	s := newTestServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Room for two 1 GB boxes: the template box and one fork, not a refresh too.
	rw := serveRefreshWorker(t, s, 2560, nil)
	setupStaleTemplate(t, s)

	if err := forkStale(ctx, s, "work1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := rw.refreshForks(); n != 0 {
		t.Fatalf("refresh forks without room = %d", n)
	}
	if !s.live.has("refresh " + refreshEnvironment) {
		t.Fatal("the refresh gave up instead of waiting")
	}
	var queued int
	_ = s.store.readDB.QueryRow(`SELECT COUNT(*) FROM events WHERE box_id = ? AND kind = 'queued'`, "app-v1-refresh").Scan(&queued)
	if queued != 0 {
		t.Errorf("the refresh sent %d queued events", queued)
	}

	if err := s.store.deleteBox("work1", "removed"); err != nil {
		t.Fatal(err)
	}
	waitForVersions(t, s, 2)
	waitRefreshed(t, s)
	if n := rw.refreshForks(); n != 1 {
		t.Fatalf("refresh forks with room = %d", n)
	}
}

// A user box queued for the room goes before a waiting refresh, which takes only
// what that box leaves.
func TestRefreshYieldsToQueuedBox(t *testing.T) {
	fastRoomPoll(t)
	s := newTestServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rw := serveRefreshWorker(t, s, 2560, nil)
	setupStaleTemplate(t, s)
	if err := forkStale(ctx, s, "work1"); err != nil {
		t.Fatal(err)
	}

	got := make(chan error, 1)
	refreshedWhileHeld := make(chan int, 1)
	go func() {
		_, release, err := s.placeWait(ctx, need{memMiB: 1024, vcpus: 1}, "", "user", io.Discard)
		if err == nil {
			// The box holds the room; the refresh has had its chance.
			time.Sleep(300 * time.Millisecond)
			refreshedWhileHeld <- rw.refreshForks()
			release()
		}
		got <- err
	}()
	for s.queued.Load() == 0 {
		select {
		case err := <-got:
			t.Fatalf("placeWait exited before queueing: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := s.store.deleteBox("work1", "removed"); err != nil {
		t.Fatal(err)
	}
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if <-refreshedWhileHeld != 0 {
		t.Fatal("the refresh took the room a queued box was waiting for")
	}
	waitForVersions(t, s, 2)
	waitRefreshed(t, s)
	var queued int
	_ = s.store.readDB.QueryRow(`SELECT COUNT(*) FROM events WHERE box_id = ? AND kind = 'queued'`, "app-v1-refresh").Scan(&queued)
	if queued != 0 {
		t.Errorf("the refresh sent %d queued events", queued)
	}
}

// A yielding placement refuses room while a box is queued even when capacity is
// free, avoiding the TOCTOU race between checking s.queued and reserving room.
func TestYieldingPlaceRefusesQueuedBox(t *testing.T) {
	s := newTestServer(t)
	serveRefreshWorker(t, s, 8192, nil)
	s.queued.Add(1)
	defer s.queued.Add(-1)

	if _, _, err := s.place(need{memMiB: 1024, vcpus: 1, yield: true}, ""); err == nil {
		t.Fatal("place with yield=true succeeded while a box was queued")
	}
	w, release, err := s.place(need{memMiB: 1024, vcpus: 1}, "")
	if err != nil {
		t.Fatalf("place without yield failed: %v", err)
	}
	release()
	if w == nil {
		t.Fatal("expected worker")
	}
}

// A waiting refresh gives up when a newer version is published meanwhile.
func TestWaitingRefreshGivesWayToNewerVersion(t *testing.T) {
	fastRoomPoll(t)
	s := newTestServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rw := serveRefreshWorker(t, s, 2560, nil)
	setupStaleTemplate(t, s)
	if err := forkStale(ctx, s, "work1"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.addTemplate(api.Template{Environment: refreshEnvironment, Version: 2, Commits: map[string]string{api.RootPath: "c2"}, Box: "app-v2", VCPUs: 1, MemMiB: 1024, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	waitRefreshed(t, s)
	if err := s.store.deleteBox("work1", "removed"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := rw.refreshForks(); n != 0 {
		t.Fatalf("refresh forks after a newer version = %d", n)
	}
}

// A version installed with other agents than there are now (or before that was
// recorded) is refreshed by the next fork, which installs the current agents in
// the refresh box; a version with the current agents isn't refreshed.
func TestOutdatedAgentsRefreshTemplate(t *testing.T) {
	s := newTestServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rw := serveRefreshWorker(t, s, 64<<10, nil)
	rw.current = true
	setupStaleTemplate(t, s)
	key, err := s.agentSetKey()
	if err != nil {
		t.Fatal(err)
	}

	if err := forkStale(ctx, s, "work1"); err != nil {
		t.Fatal(err)
	}
	waitRefreshed(t, s)
	if n := rw.refreshForks(); n != 0 {
		t.Fatalf("a version with the current agents was refreshed (%d forks)", n)
	}

	for _, old := range []string{"", "other"} { // built before this was recorded, or with other agents
		if _, err := s.store.writeDB.Exec(`UPDATE templates SET agents = ? WHERE environment_id = ? AND version = 1`, old, refreshEnvironment); err != nil {
			t.Fatal(err)
		}
		rw.mu.Lock()
		rw.execs, rw.forks = nil, nil
		rw.mu.Unlock()
		if err := forkStale(ctx, s, "work-"+old); err != nil {
			t.Fatal(err)
		}
		waitRefreshed(t, s)
		versions, _ := s.store.templates(refreshEnvironment)
		if n := rw.refreshForks(); n != 1 || versions[0].Agents != key {
			t.Fatalf("agents %q: refresh forks = %d, newest = %+v", old, n, versions[0])
		}
		installed := false
		for _, e := range rw.execs {
			installed = installed || len(e.Argv) == 3 && e.Argv[0] == "sh" && e.Argv[1] == "-ec" // the agent tools, installed last
		}
		if !installed {
			t.Errorf("agents %q: the refresh box didn't install agents: %+v", old, rw.execs)
		}
		// The new newest version is current: its fork doesn't refresh again.
		rw.mu.Lock()
		rw.forks = nil
		rw.mu.Unlock()
		if err := forkStale(ctx, s, "after-"+old); err != nil {
			t.Fatal(err)
		}
		waitRefreshed(t, s)
		if n := rw.refreshForks(); n != 0 {
			t.Fatalf("agents %q: the refreshed version refreshed again", old)
		}
		// Reset to v1 as newest for the next round.
		for _, v := range versions[:len(versions)-1] {
			s.store.writeDB.Exec(`DELETE FROM templates WHERE environment_id = ? AND version = ?`, refreshEnvironment, v.Version)
		}
		s.store.writeDB.Exec(`UPDATE environments SET version_in_use = 1 WHERE id = ?`, refreshEnvironment)
	}
}
