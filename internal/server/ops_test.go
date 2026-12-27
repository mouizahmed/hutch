package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// lockedBuffer is a buffer a test reads while an operation writes it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newOpsServer(t *testing.T) *Server {
	t.Helper()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// holdOp starts an operation that prints first, then waits for release, or for
// its own cancel.
func holdOp(t *testing.T, s *Server, kind, box string, release <-chan struct{}) *operation {
	t.Helper()
	started := make(chan struct{})
	op, err := s.startOp(kind, box, func(ctx context.Context, out *rpc.Out) (any, error) {
		stdout, _ := out.Writers()
		_, _ = stdout.Write([]byte("first\n"))
		close(started)
		select {
		case <-release:
			_, _ = stdout.Write([]byte("second\n"))
			return map[string]string{"ok": "yes"}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	return op
}

func waitState(t *testing.T, op *operation, want api.OperationState) api.Operation {
	t.Helper()
	select {
	case <-op.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("operation %s still %s, want %s", op.info.ID, op.snapshot().State, want)
	}
	if got := op.snapshot(); got.State != want {
		t.Fatalf("operation %s is %s (%s), want %s", got.ID, got.State, got.Error, want)
	}
	return op.snapshot()
}

// A resize's request ending, as a closed tab or a dropped network does, doesn't
// stop it: the worker's resize runs to the end, the operation records it, and
// GET /v1/operations answers for it.
func TestOperationOutlivesItsRequest(t *testing.T) {
	s := newOpsServer(t)
	var workerCtx context.Context
	entered, release := make(chan struct{}), make(chan struct{})
	mux := rpc.Mux{
		api.BoxResize: func(ctx context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ResizeParams
			_ = rpc.Decode(raw, &p)
			workerCtx = ctx
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			b, _ := s.store.box(p.ID)
			b.VCPUs = p.VCPUs
			return b, nil
		},
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true, CPUs: 8, MemMiB: 16384}, mux, nil)
	if err := s.store.putBox(api.Box{ID: "zz", Worker: "w1", State: "asleep", VCPUs: 2, MemMiB: 2048, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	tok, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	ctx, hangUp := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/boxes/zz/resize", strings.NewReader(`{"vcpus":4}`))
	req.Header.Set("Authorization", "Bearer "+tok.Secret)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(resp.Body)
	if !lines.Scan() || !strings.Contains(lines.Text(), `"type":"operation"`) {
		t.Fatalf("first event = %q, want the operation event", lines.Text())
	}
	var first struct{ ID string }
	_ = json.Unmarshal([]byte(strings.TrimPrefix(lines.Text(), "data: ")), &first)
	<-entered
	hangUp()
	resp.Body.Close()

	// The request is gone, and the resize goes on.
	time.Sleep(100 * time.Millisecond)
	if workerCtx.Err() != nil {
		t.Fatalf("the worker's resize was canceled with its request: %v", workerCtx.Err())
	}
	op, info, err := s.findOp(first.ID)
	if err != nil || info.State != api.OperationRunning || info.Kind != api.OpResize || info.Box != "zz" {
		t.Fatalf("operation = %+v, %v; want a running resize of zz", info, err)
	}
	close(release)
	done := waitState(t, op, api.OperationDone)
	var res opDoneHTTPResponse
	if err := json.Unmarshal(done.Result, &res); err != nil || res.Box == nil || res.Box.VCPUs != 4 {
		t.Fatalf("result = %s (%v), want the resized box", done.Result, err)
	}

	get := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/operations/"+first.ID, tok.Secret, nil)
	if got := readBody[api.Operation](t, get); got.State != api.OperationDone || got.Ended == nil {
		t.Fatalf("GET operation = %+v", got)
	}
	if running := readBody[[]api.Operation](t, doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/operations", tok.Secret, nil)); len(running) != 0 {
		t.Fatalf("running = %+v, want none", running)
	}
	if all := readBody[[]api.Operation](t, doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/operations?all=1", tok.Secret, nil)); len(all) != 1 || all[0].ID != first.ID {
		t.Fatalf("all = %+v, want the resize", all)
	}
}

// An RPC caller that goes away stops following; the operation goes on.
func TestRPCCallerLeavingLeavesTheOperation(t *testing.T) {
	s := newOpsServer(t)
	release := make(chan struct{})
	h := s.asOp(api.OpMove, boxIDParam, func(ctx context.Context, _ json.RawMessage, out *rpc.Out) (any, error) {
		stdout, _ := out.Writers()
		_, _ = stdout.Write([]byte("working\n"))
		select {
		case <-release:
			return api.MoveResult{From: "a", To: "b", Kind: "warm"}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	ctx, hangUp := context.WithCancel(t.Context())
	var seen lockedBuffer
	got := make(chan error, 1)
	go func() {
		_, err := h(ctx, json.RawMessage(`{"id":"box-1"}`), rpc.NewOutWriters(&seen, nil))
		got <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(seen.String(), "working") {
		if time.Now().After(deadline) {
			t.Fatal("no output followed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	hangUp()
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Fatalf("call ended with %v, want its context's cancel", err)
	}
	ops, err := s.listOps(false, "")
	if err != nil || len(ops) != 1 || ops[0].Kind != api.OpMove || ops[0].Box != "box-1" {
		t.Fatalf("running = %+v, %v; want the move", ops, err)
	}
	close(release)
	op, _, _ := s.findOp(ops[0].ID)
	waitState(t, op, api.OperationDone)
}

// A stop refuses new operations, waits for the running one, and returns after it.
func TestDrainWaitsForRunningOperations(t *testing.T) {
	s := newOpsServer(t)
	release := make(chan struct{})
	op := holdOp(t, s, api.OpMove, "b1", release)

	drained := make(chan struct{})
	go func() {
		s.Drain(time.Minute)
		close(drained)
	}()
	var refused error
	deadline := time.Now().Add(5 * time.Second)
	for refused == nil && time.Now().Before(deadline) {
		_, refused = s.startOp(api.OpResize, "b2", func(context.Context, *rpc.Out) (any, error) { return nil, nil })
		time.Sleep(5 * time.Millisecond)
	}
	if refused == nil || rpc.KindOf(refused) != rpc.Unavailable || !strings.Contains(refused.Error(), "hutchd is restarting; try again in a moment") {
		t.Fatalf("new operation while draining: %v", refused)
	}
	select {
	case <-drained:
		t.Fatal("Drain returned while an operation was running")
	case <-time.After(100 * time.Millisecond):
	}
	if op.snapshot().State != api.OperationRunning {
		t.Fatalf("the operation was %s, not left running", op.snapshot().State)
	}
	close(release)
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("Drain didn't return after the operation finished")
	}
	waitState(t, op, api.OperationDone)

	// Over HTTP the refusal is a 503 the caller can retry.
	tok, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w1", "host"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "b3", Worker: "w1", State: "asleep", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	body := wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes/b3/move", tok.Secret, map[string]string{"to": "x"}), http.StatusServiceUnavailable, "move while draining")
	if !strings.Contains(string(body), "hutchd is restarting") || !strings.Contains(string(body), `"unavailable"`) {
		t.Fatalf("body = %s", body)
	}
}

// Past its grace a stop cancels what is left, and waits for it to unwind.
func TestDrainLeavesACleanup(t *testing.T) {
	s := newOpsServer(t)
	holdOp(t, s, api.OpGC, "", make(chan struct{}))
	start := time.Now()
	s.Drain(time.Minute)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("a stop waited %s for a cleanup", took)
	}
}

func TestDrainCancelsAfterGrace(t *testing.T) {
	s := newOpsServer(t)
	op := holdOp(t, s, api.OpMove, "b1", make(chan struct{}))
	start := time.Now()
	s.Drain(50 * time.Millisecond)
	if time.Since(start) > 5*time.Second {
		t.Fatalf("Drain took %s", time.Since(start))
	}
	got := waitState(t, op, api.OperationCanceled)
	if got.Ended == nil || got.Error == "" {
		t.Fatalf("canceled operation = %+v", got)
	}
}

// What a hutchd that stopped left running reads interrupted.
func TestStartInterruptsLeftoverOperations(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC().Add(-time.Minute)
	for id, state := range map[string]api.OperationState{"op-left": api.OperationRunning, "op-done": api.OperationDone} {
		if err := s.store.putOp(api.Operation{ID: id, Kind: api.OpMove, Box: "b1", State: state, Started: started}); err != nil {
			t.Fatal(err)
		}
	}
	s.store.close()

	s2, err := New(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	_, left, err := s2.findOp("op-left")
	if err != nil || left.State != api.OperationInterrupted || left.Error != "hutchd stopped before it finished" || left.Ended == nil {
		t.Fatalf("leftover = %+v, %v; want interrupted", left, err)
	}
	if _, done, _ := s2.findOp("op-done"); done.State != api.OperationDone {
		t.Fatalf("a finished operation became %s", done.State)
	}
	if running, _ := s2.listOps(false, ""); len(running) != 0 {
		t.Fatalf("running = %+v after a restart", running)
	}
	// An interrupted operation answers an event stream with its error.
	tok, err := s2.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s2.HTTPHandler())
	defer ts.Close()
	events := sseEvents(t, ts.URL+"/v1/operations/op-left", tok.Secret)
	if len(events) != 2 || events[0]["type"] != "operation" || events[1]["type"] != "error" || events[1]["error"] != "hutchd stopped before it finished" {
		t.Fatalf("events = %v", events)
	}
}

// sseEvents reads a server-sent event stream to its end.
func sseEvents(t *testing.T, url, secret string) []map[string]any {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d", url, resp.StatusCode)
	}
	var events []map[string]any
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			var e map[string]any
			if err := json.Unmarshal([]byte(data), &e); err != nil {
				t.Fatal(err)
			}
			events = append(events, e)
		}
	}
	return events
}

// GET /v1/operations/{id} as an event stream replays what was printed, follows
// what is printed next, and ends with the result.
func TestOperationStreamReplaysThenFollows(t *testing.T) {
	s := newOpsServer(t)
	tok, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	release := make(chan struct{})
	op := holdOp(t, s, api.OpMove, "b1", release)

	var (
		wg     sync.WaitGroup
		events []map[string]any
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		events = sseEvents(t, ts.URL+"/v1/operations/"+op.info.ID, tok.Secret)
	}()
	time.Sleep(100 * time.Millisecond) // the stream replays "first", then waits
	close(release)
	wg.Wait()
	waitState(t, op, api.OperationDone)

	var texts []string
	for _, e := range events {
		if e["type"] == "log" {
			texts = append(texts, e["text"].(string))
		}
	}
	if len(events) != 4 || events[0]["type"] != "operation" || events[0]["id"] != op.info.ID ||
		strings.Join(texts, "") != "first\nsecond\n" || events[3]["type"] != "done" || events[3]["ok"] != "yes" {
		t.Fatalf("events = %v", events)
	}
	// A finished operation replays the same.
	again := sseEvents(t, ts.URL+"/v1/operations/"+op.info.ID, tok.Secret)
	if len(again) != 4 || again[3]["type"] != "done" {
		t.Fatalf("replay = %v", again)
	}
}

func TestCancelOperation(t *testing.T) {
	s := newOpsServer(t)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.createToken(api.TokenCreateParams{Name: "other", Boxes: []string{"elsewhere"}})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := s.createToken(api.TokenCreateParams{Name: "reader", Scopes: []string{"boxes:read"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	op := holdOp(t, s, api.OpMove, "b1", make(chan struct{}))
	path := "/v1/operations/" + op.info.ID + "/cancel"

	wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+path, reader.Secret, nil), http.StatusForbidden, "cancel without boxes:write")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+path, other.Secret, nil), http.StatusNotFound, "cancel on a box the token can't see")
	if ops := readBody[[]api.Operation](t, doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/operations", other.Secret, nil)); len(ops) != 0 {
		t.Fatalf("a token limited to other boxes lists %+v", ops)
	}
	got := readBody[api.Operation](t, doHTTPJSON(t, http.MethodPost, ts.URL+path, admin.Secret, nil))
	if got.State != api.OperationCanceled {
		t.Fatalf("cancel answered %+v, want canceled", got)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+path, admin.Secret, nil), http.StatusConflict, "cancel again")
	wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/operations/op-nope/cancel", admin.Secret, nil), http.StatusNotFound, "cancel an unknown operation")

	// Output past the limit keeps the newest.
	big := newOpsServer(t)
	chunk := strings.Repeat("x", 100<<10)
	o, err := big.startOp(api.OpMove, "", func(_ context.Context, out *rpc.Out) (any, error) {
		stdout, _ := out.Writers()
		for range 4 {
			_, _ = stdout.Write([]byte(chunk))
		}
		_, _ = stdout.Write([]byte("tail"))
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, o, api.OperationDone)
	var kept strings.Builder
	_ = o.follow(t.Context(), func(c opChunk) error { kept.Write(c.Data); return nil })
	if kept.Len() > opOutputMax || !strings.HasSuffix(kept.String(), "xtail") {
		t.Fatalf("kept %d bytes, ending %q", kept.Len(), kept.String()[max(0, kept.Len()-6):])
	}
}

func TestOperationsAreInEvents(t *testing.T) {
	s := newOpsServer(t)
	ch, _ := s.events.subscribe()
	release := make(chan struct{})
	op := holdOp(t, s, api.OpResize, "b1", release)
	close(release)
	waitState(t, op, api.OperationDone)
	var states []api.OperationState
	for len(states) < 2 {
		select {
		case e := <-ch:
			if e.Type == api.EventOperation {
				states = append(states, e.Operation.State)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("operation events = %v", states)
		}
	}
	if states[0] != api.OperationRunning || states[1] != api.OperationDone {
		t.Fatalf("operation events = %v", states)
	}
}

func TestFinishedOperationsArePruned(t *testing.T) {
	s := newOpsServer(t)
	old := time.Now().UTC().Add(-25 * time.Hour)
	end := old.Add(time.Minute)
	if err := s.store.putOp(api.Operation{ID: "op-old", Kind: api.OpMove, State: api.OperationDone, Started: old, Ended: &end}); err != nil {
		t.Fatal(err)
	}
	recent := time.Now().UTC().Add(-time.Hour)
	if err := s.store.putOp(api.Operation{ID: "op-new", Kind: api.OpMove, State: api.OperationDone, Started: recent, Ended: &recent}); err != nil {
		t.Fatal(err)
	}
	all, err := s.listOps(true, "")
	if err != nil || len(all) != 1 || all[0].ID != "op-new" {
		t.Fatalf("operations = %+v, %v; want only the recent one", all, err)
	}
	if _, _, err := s.findOp("op-old"); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("pruned operation: %v", err)
	}
}

// A create through POST /v1/boxes or MCP runs as an operation: a caller that
// goes away gets its context's error and the create goes on, and an error keeps
// the HTTP status it came with.
func TestIdempotentOpOutlivesItsCaller(t *testing.T) {
	s := newOpsServer(t)
	entered, release := make(chan struct{}), make(chan struct{})
	ctx, hangUp := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() {
		_, _, _, err := idempotentOp(ctx, s, api.OpBoot, "nb", func(ctx context.Context) (string, int, bool, error) {
			close(entered)
			select {
			case <-release:
				return "made", http.StatusCreated, false, nil
			case <-ctx.Done():
				return "", 0, false, ctx.Err()
			}
		})
		errc <- err
	}()
	<-entered
	hangUp()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller got %v, want its context's error", err)
	}
	running, err := s.listOps(false, "")
	if err != nil || len(running) != 1 || running[0].Kind != api.OpBoot || running[0].Box != "nb" {
		t.Fatalf("running = %+v, %v; want the create still running", running, err)
	}
	close(release)
	op, _, _ := s.findOp(running[0].ID)
	waitState(t, op, api.OperationDone)

	denied := errors.New("forbidden")
	_, status, _, err := idempotentOp(t.Context(), s, api.OpFork, "x", func(context.Context) (string, int, bool, error) {
		return "", http.StatusForbidden, false, denied
	})
	if status != http.StatusForbidden || !errors.Is(err, denied) {
		t.Fatalf("got %d, %v; want 403 and the error", status, err)
	}
}

// Only one operation at a time sets up a template box: a second is refused by
// name, until the first ends.
func TestOneTemplateOperationAtATime(t *testing.T) {
	s := newOpsServer(t)
	release := make(chan struct{})
	wait := func(context.Context, *rpc.Out) (any, error) { <-release; return nil, nil }
	start := func(kind, box string) (*operation, error) { return s.startOp(kind, box, wait) }
	first, err := start(api.OpTemplateSnapshot, "app-template")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{api.OpTemplateSnapshot, api.OpTemplateBuild, api.OpTemplateBox} {
		_, err := start(kind, "app-template")
		if rpc.KindOf(err) != rpc.Conflict || !strings.Contains(err.Error(), "a snapshot of app is already running") || !strings.Contains(err.Error(), first.info.ID) {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	if err := s.store.ensureWorker("w1", "host"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "app-template", Worker: "w1", State: api.BoxRunning, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ops := []*operation{first}
	for _, o := range [][2]string{{api.OpTemplateBuild, "lib-template"}, {api.OpTemplateDoctor, "app-template"}, {api.OpTemplateBox, "app-template"}} {
		op, err := start(o[0], o[1])
		if err != nil {
			t.Fatalf("%v: %v", o, err)
		}
		ops = append(ops, op)
	}
	close(release)
	for _, op := range ops {
		waitState(t, op, api.OperationDone)
	}
	again, err := start(api.OpTemplateSnapshot, "app-template")
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, again, api.OperationDone)
}

func TestQueuedCreateOperation(t *testing.T) {
	for _, mode := range []string{"waiting", "log", "cancel", "admit", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			s := newTestServer(t)
			tok := &api.APIToken{ID: "admin", Scopes: []string{"admin"}}
			entered, finish := make(chan struct{}), make(chan struct{})
			var release sync.Once
			defer release.Do(func() { close(finish) })
			serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true, CPUs: 4, MemMiB: 4096}, rpc.Mux{
				api.BoxBoot: rpc.Typed(func(ctx context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
					close(entered)
					select {
					case <-finish:
						return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now()}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}),
			}, nil)
			if err := s.store.putBox(api.Box{ID: "full", Worker: "w1", State: api.BoxRunning, VCPUs: 1, MemMiB: 4096, Created: time.Now()}); err != nil {
				t.Fatal(err)
			}

			recordOpen(t, s, "full")
			if _, err := s.store.addTestEnvironment("env_app", "app"); err != nil {
				t.Fatal(err)
			}
			if err := s.store.putMeta("full", boxMeta{environment: "env_app", kind: api.BoxWork}); err != nil {
				t.Fatal(err)
			}

			const body = `{"id":"queued","image":"ubuntu","vcpus":1,"mem_mib":2048}`
			ctx, stop := context.WithTimeout(t.Context(), 25*time.Second)
			defer stop()
			start := func(key string) <-chan *httptest.ResponseRecorder {
				out := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/boxes", strings.NewReader(body))
					req.Header.Set("Idempotency-Key", key)
					w := httptest.NewRecorder()
					s.httpCreateBox(w, req, tok)
					out <- w
				}()
				return out
			}
			done := start("first")
			t.Cleanup(func() { s.Drain(0) })
			waitEvent(t, s, "queued", "queued", "no room")
			w := httptest.NewRecorder()
			s.httpOperations(w, httptest.NewRequest(http.MethodGet, "/v1/operations", nil), tok)
			var ops []api.Operation
			if err := json.Unmarshal(w.Body.Bytes(), &ops); err != nil || len(ops) != 1 {
				t.Fatalf("operations = %v, %s", err, w.Body)
			}
			info := ops[0]
			op, _, err := s.findOp(info.ID)
			if err != nil {
				t.Fatal(err)
			}
			giveUp := func() *httptest.ResponseRecorder {
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/operations/"+info.ID+"/give-up", nil)
				r.SetPathValue("id", info.ID)
				w := httptest.NewRecorder()
				s.httpOperationCancel(true)(w, r, tok)
				return w
			}
			makeRoom := func() {
				t.Helper()
				if err := s.store.deleteBox("full", "test"); err != nil {
					t.Fatal(err)
				}
			}
			awaitWorker := func() {
				t.Helper()
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("worker did not start after room freed")
				}
			}
			switch mode {
			case "waiting":
				if !strings.Contains(info.Waiting, "room") {
					t.Errorf("GET /v1/operations waiting = %q, want a room wait", info.Waiting)
				}
				mcp, err := (&tokenMCPBackend{s: s, tok: tok}).GetOperation(ctx, info.ID)
				data := mustJSON(mcp)
				if err != nil || !strings.Contains(string(data), `"waiting":`) {
					t.Errorf("MCP operation lacks waiting: %s (%v)", data, err)
				}
			case "log":
				w := httptest.NewRecorder()
				logCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
				req := httptest.NewRequestWithContext(logCtx, http.MethodGet, "/v1/operations/"+info.ID, nil)
				req.SetPathValue("id", info.ID)
				req.Header.Set("Accept", "text/event-stream")
				s.httpOperation(w, req, tok)
				if log := w.Body.String(); !strings.Contains(log, "Queued: no room") || strings.Contains(log, "Ctrl-C") {
					t.Fatalf("operation log = %q, want the queue message without terminal instructions", log)
				}
			case "cancel":
				if got := giveUp(); got.Code != http.StatusOK {
					t.Fatalf("giving up while queued = %d %s", got.Code, got.Body)
				}
				got := waitState(t, op, api.OperationCanceled)
				makeRoom()
				if got.Waiting != "" || s.queued.Load() != 0 {
					t.Fatalf("canceled create still queued: %+v", got)
				}
				if _, err := s.store.box("queued"); rpc.KindOf(err) != rpc.NotFound {
					t.Fatalf("canceled create left a box: %v", err)
				}
				select {
				case <-entered:
					t.Fatal("canceled create reached the worker")
				default:
				}
			case "admit":
				makeRoom()
				awaitWorker()
				if got := op.snapshot().Waiting; got != "" {
					t.Errorf("worker started while waiting = %q", got)
				}
				if got := giveUp(); got.Code != http.StatusConflict {
					t.Fatalf("giving up after worker started = %d %s, want conflict", got.Code, got.Body)
				}
				release.Do(func() { close(finish) })
				waitState(t, op, api.OperationDone)
			case "duplicate":
				for _, req := range []string{
					body,
					`{"id":"queued","from":"full"}`,
					`{"id":"queued","environment":"app"}`,
					`{"id":"queued","from_box":"full"}`,
				} {
					dupCtx, cancel := context.WithTimeout(ctx, time.Second)
					w := httptest.NewRecorder()
					s.httpCreateBox(w, httptest.NewRequestWithContext(dupCtx, http.MethodPost, "/v1/boxes", strings.NewReader(req)), tok)
					cancel()
					if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "already being created") {
						t.Errorf("second create %s = %d %s, want a create conflict", req, w.Code, w.Body)
					}
				}
				got := idemCall(t, s.httpForkBox, tok, "/v1/boxes/full/fork", "full", "", `{"name":"queued"}`)
				if got.status != http.StatusConflict || !strings.Contains(fmt.Sprint(got.body["error"]), "already being created") {
					t.Errorf("second create via fork = %+v, want a create conflict", got)
				}
				if t.Failed() {
					return
				}
				retry := start("first")
				makeRoom()
				awaitWorker()
				release.Do(func() { close(finish) })
				for i, resp := range []<-chan *httptest.ResponseRecorder{done, retry} {
					select {
					case got := <-resp:
						if got.Code != http.StatusCreated || (got.Header().Get(idempotentReplayHeader) == "true") != (i == 1) {
							t.Errorf("reply %d = %d %s, replayed %s", i, got.Code, got.Body, got.Header().Get(idempotentReplayHeader))
						}
					case <-ctx.Done():
						t.Fatal("create or retry did not return")
					}
				}
			}
		})
	}
}
