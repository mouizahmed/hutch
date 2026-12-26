package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// idemServer is a lead with one worker that counts the boxes it boots and forks.
func idemServer(t *testing.T) (*Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var boots, forks atomic.Int32
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", Online: true, CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			boots.Add(1)
			// The worker is slow, so a concurrent retry arrives mid-create.
			time.Sleep(20 * time.Millisecond)
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, Created: time.Now().UTC()}, nil
		},
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			forks.Add(1)
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: "base", Created: time.Now().UTC()}, nil
		},
	}, rpc.Streams{})
	return s, &boots, &forks
}

type idemReply struct {
	status   int
	replayed bool
	body     map[string]any
}

func idemCall(t *testing.T, h authedHandler, tok *api.APIToken, path, src, key, body string) idemReply {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	if src != "" {
		r.SetPathValue("id", src)
	}
	w := httptest.NewRecorder()
	h(w, r, tok)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: %s: %v", path, w.Body, err)
	}
	return idemReply{w.Code, w.Header().Get("Idempotent-Replayed") == "true", out}
}

// Two creates with one key make one box and get the same response; the same key
// with a different body gets 422; the key outlives a lead restart; another
// token's key of the same name is its own.
func TestIdempotentCreate(t *testing.T) {
	s, boots, _ := idemServer(t)
	tok := &api.APIToken{ID: "t1", Scopes: []string{"boxes:write"}}
	create := func(tok *api.APIToken, key, body string) idemReply {
		return idemCall(t, s.httpCreateBox, tok, "/v1/boxes", "", key, body)
	}
	body := `{"image":"base","vcpus":1}`

	// A retry that arrives while the first create is still running waits for it.
	var wg sync.WaitGroup
	replies := make([]idemReply, 2)
	for i := range replies {
		wg.Go(func() { replies[i] = create(tok, "k1", body) })
	}
	wg.Wait()
	first, second := replies[0], replies[1]
	if first.replayed {
		first, second = second, first
	}
	if first.status != http.StatusCreated || second.status != http.StatusCreated || first.replayed || !second.replayed {
		t.Fatalf("replies = %+v, %+v; want 201 and a 201 replay", first, second)
	}
	if first.body["id"] == nil || first.body["id"] != second.body["id"] {
		t.Fatalf("ids %v, %v; want the same box", first.body["id"], second.body["id"])
	}
	if n := boots.Load(); n != 1 {
		t.Fatalf("%d boots, want 1", n)
	}

	if r := create(tok, "k1", `{"image":"base","vcpus":2}`); r.status != http.StatusUnprocessableEntity || r.body["code"] != "idempotency_mismatch" {
		t.Fatalf("reused key with another body = %+v, want 422 idempotency_mismatch", r)
	}
	if r := create(tok, strings.Repeat("k", 256), body); r.status != http.StatusBadRequest {
		t.Fatalf("over-long key = %+v, want 400", r)
	}
	if r := create(&api.APIToken{ID: "t2", Scopes: []string{"boxes:write"}}, "k1", body); r.status != http.StatusCreated || r.replayed || r.body["id"] == first.body["id"] {
		t.Fatalf("another token's k1 = %+v, want a new box", r)
	}
	if r := create(tok, "", body); r.replayed {
		t.Fatal("a create with no key was replayed")
	}

	// A restarted lead opens the same store.
	s.store.close()
	st, err := openStore(filepath.Join(s.cfg.Dir, "hutch.db"), s.master.Derive("user-layer"))
	if err != nil {
		t.Fatal(err)
	}
	s.store = st
	before := boots.Load()
	if r := create(tok, "k1", body); !r.replayed || r.body["id"] != first.body["id"] {
		t.Fatalf("after restart = %+v, want a replay of %v", r, first.body["id"])
	}
	if boots.Load() != before {
		t.Fatal("a replay after restart booted a box")
	}

	// A key is forgotten after 24 hours.
	if _, err := s.store.writeDB.Exec(`UPDATE idempotency_keys SET created = ?`, time.Now().UTC().Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r := create(tok, "k1", `{"image":"base","vcpus":2}`); r.status != http.StatusCreated || r.replayed {
		t.Fatalf("expired key = %+v, want a new box", r)
	}
}

// A fork's key covers its source: the same key and body on another source is 422.
func TestIdempotentFork(t *testing.T) {
	s, _, forks := idemServer(t)
	for _, id := range []string{"a", "b"} {
		if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: api.BoxAsleep, Generation: 1, Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		recordOpen(t, s, id)
		if err := s.store.setBoxCredentials(id, []string{}); err != nil {
			t.Fatal(err)
		}
	}
	tok := &api.APIToken{ID: "t1", Scopes: []string{"boxes:write"}}
	fork := func(src, key string) idemReply {
		return idemCall(t, s.httpForkBox, tok, "/v1/boxes/"+src+"/fork", src, key, `{}`)
	}
	first, again := fork("a", "f1"), fork("a", "f1")
	if first.status != http.StatusCreated || !again.replayed || again.body["id"] != first.body["id"] {
		t.Fatalf("fork, retry = %+v, %+v; want one fork returned twice", first, again)
	}
	if n := forks.Load(); n != 1 {
		t.Fatalf("%d forks, want 1", n)
	}
	if r := fork("b", "f1"); r.status != http.StatusUnprocessableEntity {
		t.Fatalf("f1 on another source = %+v, want 422", r)
	}
}

// Repeating hutch_create_box with one idempotency_key gets the same box back.
func TestMCPCreateBoxIdempotencyKey(t *testing.T) {
	s, boots, _ := idemServer(t)
	srv := mcpserver.New(&tokenMCPBackend{s: s, tok: &api.APIToken{ID: "t1", Scopes: []string{"boxes:write"}}}, "test")
	call := func(args string) (string, bool) {
		t.Helper()
		msg := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hutch_create_box","arguments":` + args + `}}`
		out, _ := srv.HandleMessage(t.Context(), []byte(msg))
		var resp struct {
			Result struct {
				IsError           bool `json:"isError"`
				StructuredContent struct {
					ID string `json:"id"`
				} `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
		return resp.Result.StructuredContent.ID, resp.Result.IsError
	}
	id1, isErr := call(`{"image":"base","idempotency_key":"agent-1"}`)
	if isErr || id1 == "" {
		t.Fatalf("create = %q, error %v", id1, isErr)
	}
	if id2, isErr := call(`{"image":"base","idempotency_key":"agent-1"}`); isErr || id2 != id1 {
		t.Fatalf("retry = %q, error %v; want %q", id2, isErr, id1)
	}
	if n := boots.Load(); n != 1 {
		t.Fatalf("%d boots, want 1", n)
	}
	if _, isErr := call(`{"image":"other","idempotency_key":"agent-1"}`); !isErr {
		t.Fatal("same key with other arguments succeeded")
	}
}
