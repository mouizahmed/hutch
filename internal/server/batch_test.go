package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// batchServer is a lead whose one worker boots boxes, but for those boot refuses.
func batchServer(t *testing.T, boot func(name string) error) (*Server, *atomic.Int32) {
	t.Helper()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var boots atomic.Int32
	// A box of the default image is a copy of the machine's default template.
	start := func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
		var p api.BootParams
		_ = json.Unmarshal(raw, &p)
		if !strings.HasPrefix(p.ID, "hutch-default-") {
			boots.Add(1)
			if err := boot(p.ID); err != nil {
				return nil, err
			}
		}
		return api.Box{ID: p.ID, State: api.BoxRunning, Image: "base", Created: time.Now().UTC()}, nil
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", Online: true, CPUs: 64, MemMiB: 131072}, rpc.Mux{
		api.BoxBoot:         start,
		api.BoxFork:         start,
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxRm:           func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return struct{}{}, nil },
	}, rpc.Streams{})
	return s, &boots
}

func booted(string) error { return nil }

// batchCall posts body to /v1/boxes/batch and returns "name" or "name: error" per box.
func batchCall(t *testing.T, s *Server, tok *api.APIToken, key, body string) (idemReply, []string) {
	t.Helper()
	r := idemCall(t, s.httpCreateBoxes, tok, "/v1/boxes/batch", "", key, body)
	var res api.BoxBatch
	raw, _ := json.Marshal(r.body)
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	return r, outcomes(res)
}

func outcomes(res api.BoxBatch) []string {
	var out []string
	for _, b := range res.Boxes {
		switch {
		case b.Error != "":
			out = append(out, b.Name+": "+b.Error)
		case b.Box == nil || b.Box.ID != b.Name:
			out = append(out, b.Name+": no box")
		default:
			out = append(out, b.Name)
		}
	}
	return out
}

var writer = &api.APIToken{ID: "t1", Scopes: []string{"boxes:write"}}

func TestBatchNamesFailuresAndRefusals(t *testing.T) {
	s, boots := batchServer(t, func(name string) error {
		if name == "x-2" {
			return errors.New("the disk is broken")
		}
		return nil
	})
	r, got := batchCall(t, s, writer, "", `{"image":"base","id":"x","count":3}`)
	if r.status != http.StatusOK || len(got) != 3 || got[0] != "x-1" || !strings.Contains(got[1], "x-2: the disk is broken") || got[2] != "x-3" {
		t.Fatalf("batch = %d %q", r.status, got)
	}
	if _, got := batchCall(t, s, writer, "", `{"image":"base","count":2}`); len(got) != 2 || got[0] == got[1] || strings.Count(got[0], "-") != 1 {
		t.Fatalf("unnamed batch = %q", got)
	}

	before := boots.Load()
	// y-2 is taken, so y-1 isn't made either.
	if err := s.store.putBox(api.Box{ID: "y-2", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]int{
		`{"image":"base","id":"y","count":3}`:           http.StatusConflict,
		`{"image":"base","count":0}`:                    http.StatusBadRequest,
		`{"image":"base","count":21}`:                   http.StatusBadRequest,
		`{"image":"base","count":2,"dry_run":true}`:     http.StatusBadRequest,
		`{"image":"base","count":2,"branch":"feature"}`: http.StatusBadRequest,
	} {
		if r, _ := batchCall(t, s, writer, "", body); r.status != want {
			t.Errorf("%s = %d %v, want %d", body, r.status, r.body, want)
		}
	}
	if boots.Load() != before {
		t.Fatal("a refused batch made a box")
	}
}

func TestBatchHoldsATokenToItsLimits(t *testing.T) {
	s, boots := batchServer(t, booted)
	if r, _ := batchCall(t, s, &api.APIToken{ID: "t2", Scopes: []string{"boxes:write"}, Boxes: []string{"x-1", "x-2"}}, "", `{"image":"base","id":"x","count":3}`); r.status != http.StatusForbidden {
		t.Fatalf("past the box allowlist = %d %v, want 403", r.status, r.body)
	}
	for name, c := range map[string]struct {
		tok  *api.APIToken
		body string
		want string
	}{
		"environment": {&api.APIToken{ID: "t3", Scopes: []string{"boxes:write"}, Environment: "other"}, `{"image":"base","count":2}`, "scoped to environment"},
		"logins":      {writer, `{"image":"base","count":2,"credentials":["gh"]}`, "logins scope"},
	} {
		_, got := batchCall(t, s, c.tok, "", c.body)
		if len(got) != 2 || !strings.Contains(got[0], c.want) || !strings.Contains(got[1], c.want) {
			t.Errorf("%s = %q", name, got)
		}
	}
	if n := boots.Load(); n != 0 {
		t.Fatalf("%d boots, want none", n)
	}
}

// A batch that runs out of room queues the rest; canceled, it keeps what it
// made and says so, and its key never makes it again.
func TestBatchQueuesAndCancels(t *testing.T) {
	fastRoomPoll(t)
	s, boots := batchServer(t, booted)
	if _, _, err := s.store.putConfig("machine", 0, "version = 1\nlimits.awake_boxes = 2\n"); err != nil {
		t.Fatal(err)
	}
	const body = `{"image":"base","id":"x","count":4}`
	done := make(chan []string)
	go func() {
		_, got := batchCall(t, s, writer, "k", body)
		done <- got
	}()
	var op api.Operation
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(op.Waiting, "room"); time.Sleep(10 * time.Millisecond) {
		ops, err := s.listOps(false, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(ops) == 1 {
			op = ops[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("never queued: %+v", ops)
		}
	}
	if op.Kind != api.OpCreateBoxes || op.Progress != "2 of 4 boxes made" {
		t.Fatalf("queued operation = %+v", op)
	}
	// What Ctrl-C does to a queued create.
	if _, err := s.cancelOp(t.Context(), op.ID, true); err != nil {
		t.Fatal(err)
	}
	want := []string{"x-1", "x-2", "x-3: " + batchCanceled, "x-4: " + batchCanceled}
	if got := <-done; !slices.Equal(got, want) {
		t.Fatalf("canceled batch = %q, want %q", got, want)
	}
	_, ended, err := s.findOp(op.ID)
	if err != nil || ended.State != api.OperationCanceled || !strings.Contains(string(ended.Result), `"x-2"`) {
		t.Fatalf("operation = %+v, %v; want canceled with what was made", ended, err)
	}
	before := boots.Load()
	if r, got := batchCall(t, s, writer, "k", body); !r.replayed || !slices.Equal(got, want) || boots.Load() != before {
		t.Fatalf("retry = %+v %q, %d boots", r.replayed, got, boots.Load()-before)
	}
}

func TestBatchRetries(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	s, boots := batchServer(t, func(name string) error {
		if name == "x-2" {
			close(arrived)
			<-release
		}
		return nil
	})
	const body = `{"image":"base","id":"x","count":3}`
	replies := make(chan idemReply)
	call := func() {
		r, _ := batchCall(t, s, writer, "k", body)
		replies <- r
	}
	go call()
	<-arrived
	// What a hutchd killed now would leave under the key.
	var half string
	if err := s.store.readDB.QueryRow(`SELECT result FROM idempotency_keys`).Scan(&half); err != nil {
		t.Fatal(err)
	}
	go call() // while the first still runs
	close(release)
	a, b := <-replies, <-replies
	if a.replayed == b.replayed || boots.Load() != 3 {
		t.Fatalf("retry while running: replayed %v and %v, %d boots", a.replayed, b.replayed, boots.Load())
	}

	// Stopped half way: x-1 was recorded, x-2 was made but not yet recorded, and
	// x-3 never was.
	if _, err := s.store.writeDB.Exec(`UPDATE idempotency_keys SET result = ?`, half); err != nil {
		t.Fatal(err)
	}
	if err := s.store.deleteBox("x-3", "test"); err != nil {
		t.Fatal(err)
	}
	r, got := batchCall(t, s, writer, "k", body)
	if want := []string{"x-1", "x-2", "x-3: " + batchInterrupted}; !r.replayed || !slices.Equal(got, want) || boots.Load() != 3 {
		t.Fatalf("after a stop = %v %q, %d boots; want %q", r.replayed, got, boots.Load(), want)
	}
}

// hutch new --count and hutch_create_boxes make their boxes too.
func TestBatchOverRPCAndMCP(t *testing.T) {
	s, _ := batchServer(t, booted)
	res, err := s.boxBatch(t.Context(), json.RawMessage(`{"count":2,"name":"c","boot":{"id":"","image":"base"}}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := outcomes(res.(api.BoxBatch)); !slices.Equal(got, []string{"c-1", "c-2"}) {
		t.Fatalf("rpc = %q", got)
	}
	out, err := mcpTool(t, s, writer, "hutch_create_boxes", map[string]any{"id": "m", "image": "base", "count": 2})
	if err != nil {
		t.Fatal(err)
	}
	var made mcpserver.CreateBoxesResult
	if err := json.Unmarshal([]byte(out), &made); err != nil {
		t.Fatal(err)
	}
	if got := made.Boxes; len(got) != 2 || got[1].Name != "m-2" || got[1].Box == nil || got[1].Box.ID != "m-2" {
		t.Fatalf("mcp = %s", out)
	}
}
