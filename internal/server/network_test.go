package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/guesttest"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// netWorker records, in order, the calls that matter to a box's network policy,
// and keeps the policy each box would run with.
type netWorker struct {
	s  *Server
	mu sync.Mutex
	// calls is like "network a deny" and "wake a".
	calls []string
	// fail is the error box.network answers with.
	fail error
	// hold, when set, is called before the next box.network applies.
	hold func()
}

func (n *netWorker) log(call string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, call)
}

func (n *netWorker) took() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.calls
	n.calls = nil
	return c
}

func (n *netWorker) mux() rpc.Mux {
	answer := func(id string, state api.BoxState) (api.Box, error) {
		b, err := n.s.store.box(id)
		if state != "" {
			b.State = state
		}
		return b, err
	}
	return rpc.Mux{
		api.BoxNetwork: rpc.Typed(func(_ context.Context, p api.NetworkParams, _ *rpc.Out) (any, error) {
			n.mu.Lock()
			hold, fail := n.hold, n.fail
			n.hold = nil
			n.mu.Unlock()
			if hold != nil {
				hold()
			}
			if fail != nil {
				return nil, fail
			}
			call := strings.TrimSpace("network " + p.ID + " " + string(p.Egress) + " " + strings.Join(p.Domains, ","))
			if len(p.Allow) > 0 {
				call += " allow " + strings.Join(p.Allow, ",")
			}
			n.log(call)
			return answer(p.ID, "")
		}),
		api.BoxWake: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			n.log("wake " + p.ID)
			return answer(p.ID, api.BoxRunning)
		}),
		api.BoxSleep: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			n.log("sleep " + p.ID)
			return answer(p.ID, api.BoxAsleep)
		}),
	}
}

func newNetWorker(t *testing.T) *netWorker {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	n := &netWorker{s: s}
	n.connect(t)
	return n
}

func (n *netWorker) connect(t *testing.T) {
	serveWorker(t, n.s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 8, MemMiB: 16384}, n.mux())
}

func (n *netWorker) disconnect() {
	n.s.mu.Lock()
	defer n.s.mu.Unlock()
	delete(n.s.workers, "w1")
}

func (n *netWorker) box(t *testing.T, id string, state api.BoxState) {
	t.Helper()
	if err := n.s.store.putBox(api.Box{ID: id, Worker: "w1", State: state, VCPUs: 1, MemMiB: 1024, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// http calls one of the box network handlers.
func (n *netWorker) http(t *testing.T, method, id, body string) (int, networkHTTPResponse) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, "/v1/boxes/"+id+"/network", strings.NewReader(body))
	req.SetPathValue("id", id)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	if method == http.MethodGet {
		n.s.httpBoxNetworkGet(rec, req, nil)
	} else {
		n.s.httpBoxNetworkPatch(rec, req, nil)
	}
	var res networkHTTPResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, res
}

// A sleeping box's machine is told of a change at once, and again before the
// box next runs: its own record may be older than the lead's.
func TestSleepingBoxNetworkPolicy(t *testing.T) {
	n := newNetWorker(t)
	n.box(t, "a", api.BoxAsleep)

	for _, c := range []struct{ body, want string }{
		{`{"egress":"deny"}`, "network a deny"},
		{`{"egress":"allowlist","domains":["github.com"]}`, "network a allowlist github.com"},
		{`{"egress":"open","domains":[]}`, "network a open"},
	} {
		if code, res := n.http(t, http.MethodPatch, "a", c.body); code != http.StatusOK || res.Applied != "on_wake" {
			t.Fatalf("PATCH %s = %d %+v", c.body, code, res)
		}
		if got := n.took(); !slices.Equal(got, []string{c.want}) {
			t.Fatalf("PATCH %s sent the worker %q", c.body, got)
		}
		if _, err := n.s.awake(t.Context(), "a"); err != nil {
			t.Fatal(err)
		}
		if got := n.took(); !slices.Equal(got, []string{c.want, "wake a"}) {
			t.Fatalf("waking after %s: %q", c.body, got)
		}
		n.box(t, "a", api.BoxAsleep)
	}
}

// A box the lead has no policy for isn't run on a guess, nor given one by a
// change to who may reach it.
func TestNoNetworkPolicy(t *testing.T) {
	n := newNetWorker(t)
	n.box(t, "a", api.BoxAsleep)
	if _, err := n.s.awake(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "no recorded network policy") {
		t.Fatalf("wake: %v", err)
	}
	if code, _ := n.http(t, http.MethodPatch, "a", `{"inbound":"locked"}`); code != http.StatusConflict {
		t.Fatalf("PATCH inbound = %d", code)
	}
	if got := n.took(); len(got) != 0 {
		t.Fatalf("the machine was sent %q", got)
	}
}

// A box doesn't run when its machine won't take its policy.
func TestNetworkPolicyRefused(t *testing.T) {
	n := newNetWorker(t)
	n.box(t, "a", api.BoxAsleep)
	if err := n.s.store.setBoxNetwork("a", keys.EgressDeny, nil, api.InboundProxy); err != nil {
		t.Fatal(err)
	}
	n.fail = errors.New("disk full")
	if _, err := n.s.awake(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("wake: %v", err)
	}
	if got := n.took(); len(got) != 0 {
		t.Fatalf("the box was woken without its policy: %q", got)
	}
	if code, _ := n.http(t, http.MethodPatch, "a", `{"egress":"open"}`); code == http.StatusOK {
		t.Fatal("a change the machine refused was accepted")
	}
	if egress, _, _ := n.s.store.boxNetwork("a"); egress != keys.EgressDeny {
		t.Fatalf("a refused change was recorded: %s", egress)
	}
}

// A change that can't reach a box's machine isn't reported as applied, and is
// sent before the box next runs there.
func TestNetworkPolicyUnreachableMachine(t *testing.T) {
	for _, state := range []api.BoxState{api.BoxAsleep, api.BoxRunning} {
		n := newNetWorker(t)
		n.box(t, "a", state)
		n.disconnect()
		if code, res := n.http(t, http.MethodPatch, "a", `{"egress":"deny"}`); code != http.StatusOK || res.Applied != "on_wake" {
			t.Fatalf("%s: PATCH = %d %+v", state, code, res)
		}
		if _, res := n.http(t, http.MethodGet, "a", ""); res.Applied != "on_wake" {
			t.Fatalf("%s: GET = %+v", state, res)
		}
		if state != api.BoxAsleep {
			continue
		}
		n.connect(t)
		if _, err := n.s.awake(t.Context(), "a"); err != nil {
			t.Fatal(err)
		}
		if got := n.took(); !slices.Equal(got, []string{"network a deny", "wake a"}) {
			t.Fatalf("waking once the machine is back: %q", got)
		}
	}
}

// A wake racing a change can't put the older policy back.
func TestNetworkPolicyWakeRace(t *testing.T) {
	n := newNetWorker(t)
	n.box(t, "a", api.BoxAsleep)
	if err := n.s.store.setBoxNetwork("a", keys.EgressOpen, nil, api.InboundProxy); err != nil {
		t.Fatal(err)
	}
	holding, release := make(chan struct{}), make(chan struct{})
	n.hold = func() { close(holding); <-release }
	woke := make(chan error, 1)
	go func() {
		_, err := n.s.awake(t.Context(), "a")
		woke <- err
	}()
	select {
	case <-holding:
	case err := <-woke:
		t.Fatalf("the box woke without being sent its policy: %v", err)
	}
	patched := make(chan struct{})
	go func() {
		defer close(patched)
		n.http(t, http.MethodPatch, "a", `{"egress":"deny"}`)
	}()
	select {
	case <-patched:
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-patched
	if err := <-woke; err != nil {
		t.Fatal(err)
	}
	var last string
	for _, c := range n.took() {
		if strings.HasPrefix(c, "network ") {
			last = c
		}
	}
	if last != "network a deny" {
		t.Fatalf("the machine was last told %q", last)
	}
}

// A machine that connects again is sent its boxes' policies, and a box that
// is running and can't be given its own is put to sleep.
func TestNetworkPolicyOnReconnect(t *testing.T) {
	for _, fail := range []error{nil, errors.New("no netns")} {
		n := newNetWorker(t)
		n.disconnect()
		n.box(t, "a", api.BoxRunning)
		n.box(t, "plain", api.BoxRunning)
		if err := n.s.store.setBoxNetwork("a", keys.EgressDeny, nil, api.InboundProxy); err != nil {
			t.Fatal(err)
		}
		n.fail = fail

		ctx, cancel := context.WithCancel(t.Context())
		left, right := net.Pipe()
		cfg := yamux.DefaultConfig()
		cfg.LogOutput = io.Discard
		worker, err := yamux.Server(right, cfg)
		if err != nil {
			t.Fatal(err)
		}
		mux := n.mux()
		mux[api.WorkerHello] = func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			var boxes []api.Box
			for _, id := range []string{"a", "plain"} {
				b, err := n.s.store.box(id)
				if err != nil {
					return nil, err
				}
				boxes = append(boxes, b)
			}
			return api.Worker{Name: "m1", Link: api.LinkProtocol, Boxes: boxes}, nil
		}
		ok := func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil }
		mux[api.WorkerSettings], mux[api.WorkerKeys] = ok, ok
		go rpc.Serve(ctx, worker, mux, guesttest.Streams(mux, nil))
		done := make(chan struct{})
		go func() {
			defer close(done)
			n.s.attach(ctx, "w1", "m1", left, false)
		}()

		// "plain" has no policy, so it can't stay running.
		want := []string{"network a deny", "sleep plain"}
		if fail != nil {
			want = []string{"sleep a", "sleep plain"}
		}
		var got []string
		for deadline := time.Now().Add(10 * time.Second); len(got) < len(want) && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			got = append(got, n.took()...)
		}
		time.Sleep(100 * time.Millisecond)
		if got = append(got, n.took()...); !slices.Equal(got, want) {
			t.Errorf("on reconnect (box.network: %v): %q, want %q", fail, got, want)
		}
		cancel()
		worker.Close()
		<-done
	}
}

// A box the lead first hears of from its machine is recorded with the policy
// the machine says it has, and a record is never replaced by a report.
func TestAdoptedBoxNetworkPolicy(t *testing.T) {
	n := newNetWorker(t)
	w, err := n.s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	keep, _ := n.s.reconcile(t.Context(), w, []api.Box{{ID: "a", State: api.BoxAsleep, Egress: keys.EgressDeny, Created: time.Now()}})
	if egress, _, _ := n.s.store.boxNetwork("a"); len(keep) != 1 || egress != keys.EgressDeny {
		t.Fatalf("adopted %+v, recorded %q", keep, egress)
	}
	if err := n.s.store.adoptBoxNetwork(api.Box{ID: "a", Egress: keys.EgressOpen}); err != nil {
		t.Fatal(err)
	}
	if egress, _, _ := n.s.store.boxNetwork("a"); egress != keys.EgressDeny {
		t.Fatalf("a report replaced the record with %q", egress)
	}
}

// A box restored on another machine carries the policy saved in its backup:
// that machine is sent the lead's.
func TestRestoredBoxNetworkPolicy(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mem := bucket.NewMem()
	s.vault.Store(&vault{bucket: mem})
	info := func(name string) api.Worker {
		return api.Worker{Name: name, Class: "intel", CPUs: 8, MemMiB: 16384}
	}
	dst := &netWorker{s: s}
	mux := dst.mux()
	mux[api.BoxRestore] = rpc.Typed(func(_ context.Context, p api.RestoreParams, _ *rpc.Out) (any, error) {
		dst.log("restore " + p.ID)
		return reported(api.Box{ID: p.ID, State: api.BoxAsleep, Generation: p.Generation}, &p.Store), nil
	})
	serveWorker(t, s, "w-src", info("src"), rpc.Mux{})
	serveWorker(t, s, "w-dst", info("dst"), mux)
	for _, id := range []string{"moved", "lost"} {
		storedAnywhere(t, s, mem, id, "w-src", 3)
		if err := s.store.setBoxNetwork(id, keys.EgressDeny, nil, api.InboundProxy); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := s.move(t.Context(), "moved", moveOpts{to: "dst"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := dst.took(); !slices.Equal(got, []string{"restore moved", "network moved deny"}) {
		t.Fatalf("move: %q", got)
	}

	if _, err := s.workerRm(t.Context(), mustJSON(api.MachineRmParams{ID: "w-src", Lost: true}), nil); err == nil {
		t.Fatal("rm --lost of a connected machine")
	}
	s.mu.Lock()
	delete(s.workers, "w-src")
	s.mu.Unlock()
	if _, err := s.workerRm(t.Context(), mustJSON(api.MachineRmParams{ID: "w-src", Lost: true}), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.awake(t.Context(), "lost"); err != nil {
		t.Fatal(err)
	}
	if got := dst.took(); !slices.Equal(got, []string{"restore lost", "network lost deny", "network lost deny", "wake lost"}) {
		t.Fatalf("waking a lost machine's box: %q", got)
	}
}

// Every box the server boots or forks has its policy recorded, whoever asked,
// and one that can't be recorded isn't made.
func TestNewBoxNetworkIsRecorded(t *testing.T) {
	n := newNetWorker(t)
	var removed []string
	serveWorker(t, n.s, "w2", api.Worker{ID: "w2", Name: "m2"}, rpc.Mux{
		api.BoxBoot: rpc.Typed(func(_ context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
			return api.Box{ID: p.ID, State: api.BoxRunning, Created: time.Now()}, nil
		}),
		// As a worker does, it says what policy the box got.
		api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
			return api.Box{ID: p.ID, State: api.BoxRunning, Egress: keys.EgressAllowlist, Domains: []string{"go.dev"}, Created: time.Now()}, nil
		}),
		api.BoxRm: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			removed = append(removed, p.ID)
			return nil, nil
		}),
	})
	w, err := n.s.worker("w2")
	if err != nil {
		t.Fatal(err)
	}
	create := func(method, id string, params any, want keys.EgressMode, domains ...string) {
		t.Helper()
		if _, err := n.s.callForBox(t.Context(), w, method, params); err != nil {
			t.Fatal(err)
		}
		if egress, got, _ := n.s.store.boxNetwork(id); egress != want || !slices.Equal(got, domains) {
			t.Errorf("%s %s recorded %q %v, want %q %v", method, id, egress, got, want, domains)
		}
	}
	create(api.BoxBoot, "denied", api.BootParams{ID: "denied", Egress: keys.EgressDeny}, keys.EgressDeny)
	create(api.BoxBoot, "plain", api.BootParams{ID: "plain"}, keys.EgressOpen)
	create(api.BoxFork, "copy", api.ForkParams{ID: "copy"}, keys.EgressAllowlist, "go.dev")

	if _, err := n.s.store.writeDB.Exec(`CREATE TRIGGER no_network BEFORE INSERT ON box_network BEGIN SELECT RAISE(ABORT, 'database full'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := n.s.callForBox(t.Context(), w, api.BoxBoot, api.BootParams{ID: "lost", Egress: keys.EgressDeny}); err == nil || !strings.Contains(err.Error(), "database full") {
		t.Fatalf("create without a record: %v", err)
	}
	if _, err := n.s.store.box("lost"); err == nil || !slices.Equal(removed, []string{"lost"}) {
		t.Fatalf("the box was left behind: %v, removed %v", err, removed)
	}
}

// network.allow is part of what a box is recorded with and sent.
func TestNetworkAllowIsKept(t *testing.T) {
	n := newNetWorker(t)
	n.box(t, "a", api.BoxAsleep)
	w, err := n.s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	if err := n.s.recordNewNetwork(t.Context(), api.Box{ID: "a"}, api.BootParams{Egress: keys.EgressDeny, Allow: []string{"10.0.0.5:5432"}}); err != nil {
		t.Fatal(err)
	}
	if err := n.s.syncNetwork(t.Context(), w, "a"); err != nil {
		t.Fatal(err)
	}
	n.http(t, http.MethodPatch, "a", `{"egress":"open"}`)
	want := []string{"network a deny allow 10.0.0.5:5432", "network a open allow 10.0.0.5:5432"}
	if got := n.took(); !slices.Equal(got, want) {
		t.Fatalf("the machine was sent %q, want %q", got, want)
	}
}

// The copy kept of a machine's stale box has the box's recorded policy, not
// whatever that machine held.
func TestReturnedBoxKeepsNetworkPolicy(t *testing.T) {
	n := newNetWorker(t)
	mux := n.mux()
	mux[api.BoxRename] = rpc.Typed(func(_ context.Context, p api.RenameParams, _ *rpc.Out) (any, error) {
		return api.Box{ID: p.NewID, State: api.BoxAsleep, Egress: keys.EgressOpen, Created: time.Now()}, nil
	})
	serveWorker(t, n.s, "w1", api.Worker{ID: "w1", Name: "m1"}, mux)
	n.box(t, "a", api.BoxAsleep)
	if err := errors.Join(n.s.store.setBoxNetwork("a", keys.EgressDeny, nil, api.InboundLocked), n.s.store.putMeta("a", boxMeta{desktop: true})); err != nil {
		t.Fatal(err)
	}
	w, err := n.s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	r, err := n.s.returned(t.Context(), w, api.Box{ID: "a", State: api.BoxAsleep})
	if err != nil {
		t.Fatal(err)
	}
	if egress, _, inbound := n.s.store.boxNetwork(r.ID); egress != keys.EgressDeny || inbound != api.InboundLocked {
		t.Fatalf("%s recorded %q %q", r.ID, egress, inbound)
	}
	if b, err := n.s.store.box(r.ID); err != nil || !b.Desktop {
		t.Fatalf("its desktop is gone: %+v, %v", b, err)
	}
}

// A box that moved is recorded as moved even when its new machine won't take
// its policy, and it isn't woken there without it.
func TestMoveNetworkPolicyRefused(t *testing.T) {
	for _, state := range []api.BoxState{api.BoxAsleep, api.BoxRunning} {
		s, err := New(Config{Dir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		mem := bucket.NewMem()
		s.vault.Store(&vault{bucket: mem})
		info := func(name string) api.Worker {
			return api.Worker{Name: name, Class: "intel", CPUs: 8, MemMiB: 16384}
		}
		dst := &netWorker{s: s, fail: errors.New("disk full")}
		mux := dst.mux()
		mux[api.BoxRestore] = rpc.Typed(func(_ context.Context, p api.RestoreParams, _ *rpc.Out) (any, error) {
			return reported(api.Box{ID: p.ID, State: api.BoxAsleep, Generation: p.Generation}, &p.Store), nil
		})
		src := &netWorker{s: s}
		serveWorker(t, s, "w-src", info("src"), src.mux())
		serveWorker(t, s, "w-dst", info("dst"), mux)
		storedAnywhere(t, s, mem, "x", "w-src", 3)
		if state == api.BoxRunning {
			b, err := s.store.box("x")
			if err != nil {
				t.Fatal(err)
			}
			b.State = state
			if err := s.store.putBox(b); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.store.setBoxNetwork("x", keys.EgressDeny, nil, api.InboundProxy); err != nil {
			t.Fatal(err)
		}
		r, err := s.move(t.Context(), "x", moveOpts{to: "dst"}, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "disk full") || r.To != "dst" || r.From != "src" {
			t.Fatalf("%s: move = %+v, %v", state, r, err)
		}
		if got := dst.took(); slices.Contains(got, "wake x") {
			t.Fatalf("%s: woken without its policy: %q", state, got)
		}
		var events int
		if err := s.store.readDB.QueryRow(`SELECT COUNT(*) FROM events WHERE box_id = 'x' AND kind = 'moved'`).Scan(&events); err != nil || events != 1 {
			t.Fatalf("%s: %d moved events, %v", state, events, err)
		}
	}
}

// What a box may reach is the same whichever call answers with the box.
func TestEnrichBoxAllow(t *testing.T) {
	n := newNetWorker(t)
	n.box(t, "a", api.BoxAsleep)
	allow := []string{"10.0.0.5:5432"}
	if err := n.s.store.recordBoxNetwork("a", keys.EgressDeny, nil, allow, api.InboundProxy); err != nil {
		t.Fatal(err)
	}
	listed, err := n.s.store.box("a")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []api.Box{listed, {ID: "a", Allow: []string{"10.0.0.9:1"}}} {
		if got := n.s.enrichBox(b).Allow; !slices.Equal(got, allow) {
			t.Errorf("allow = %q, want %q", got, allow)
		}
	}
}
