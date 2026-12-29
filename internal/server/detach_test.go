package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// slowServer is a lead whose worker finishes no create until release is closed.
func slowServer(t *testing.T) (s *Server, boots *atomic.Int32, release func()) {
	t.Helper()
	gate := make(chan struct{})
	var open atomic.Bool
	release = func() {
		if open.CompareAndSwap(false, true) {
			close(gate)
		}
	}
	s, boots = batchServer(t, func(string) error { <-gate; return nil })
	t.Cleanup(release)
	return s, boots, release
}

// send is one request to /v1 as tok, over the routes with their auth.
func send(t *testing.T, s *Server, tok, method, path, body string, header ...string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+tok)
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	s.apiRoutes().ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

func newToken(t *testing.T, s *Server, p api.TokenCreateParams) string {
	t.Helper()
	res, err := s.createToken(p)
	if err != nil {
		t.Fatal(err)
	}
	return res.Secret
}

// ended waits for operation id and returns its result as the token reads it.
func ended(t *testing.T, s *Server, tok, id string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		w, op := send(t, s, tok, http.MethodGet, "/v1/operations/"+id, "")
		if w.Code != http.StatusOK || time.Now().After(deadline) {
			t.Fatalf("operation %s = %d %s", id, w.Code, w.Body)
		}
		if op["state"] != string(api.OperationRunning) {
			result, _ := op["result"].(map[string]any)
			if op["state"] != string(api.OperationDone) || result == nil {
				t.Fatalf("operation %s = %s", id, w.Body)
			}
			return result
		}
	}
}

func startedOp(t *testing.T, w *httptest.ResponseRecorder, body map[string]any) string {
	t.Helper()
	id, _ := body["operation"].(string)
	if w.Code != http.StatusAccepted || w.Header().Get("Preference-Applied") != "respond-async" || id == "" {
		t.Fatalf("detached = %d %s", w.Code, w.Body)
	}
	return id
}

func TestRespondAsyncCreateForkBatchSnapshot(t *testing.T) {
	s, _, release := slowServer(t)
	admin := newToken(t, s, api.TokenCreateParams{Name: "a", Scopes: []string{"admin"}})
	if err := s.store.putBox(api.Box{ID: "src", Worker: "w1", State: api.BoxAsleep, Image: "base", VCPUs: 1, MemMiB: 512, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.recordBoxNetwork("src", "open", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	started := map[string]string{}
	for what, call := range map[string][2]string{
		"create":   {"/v1/boxes", `{"image":"base","id":"made","thread":{"cmd":"true"}}`},
		"fork":     {"/v1/boxes/src/fork", `{"name":"copy"}`},
		"batch":    {"/v1/boxes/batch", `{"image":"base","id":"many","count":2}`},
		"snapshot": {"/v1/snapshots", `{"box":"src","name":"kept"}`},
	} {
		w, body := send(t, s, admin, http.MethodPost, call[0], call[1], "Prefer", "wait=5, respond-async")
		started[what] = startedOp(t, w, body)
	}
	// The routes that stream their operation take the header too.
	w, body := send(t, s, admin, http.MethodPost, "/v1/boxes/src/move", `{}`, "Prefer", "respond-async")
	startedOp(t, w, body)
	release()
	create := ended(t, s, admin, started["create"])
	if create["id"] != "made" || create["thread_error"] == nil {
		t.Errorf("create's result = %v: want the box and why its terminal failed", create)
	}
	if fork := ended(t, s, admin, started["fork"]); fork["id"] != "copy" || fork["egress"] != "open" {
		t.Errorf("fork's result = %v", fork)
	}
	if boxes, _ := ended(t, s, admin, started["batch"])["boxes"].([]any); len(boxes) != 2 {
		t.Errorf("batch's result has %d boxes", len(boxes))
	}
	if snapshot := ended(t, s, admin, started["snapshot"]); snapshot["name"] != "kept" || snapshot["box"] != "src" {
		t.Errorf("snapshot's result = %v", snapshot)
	}
}

func TestRespondAsyncRefusesAtOnce(t *testing.T) {
	s, boots, _ := slowServer(t)
	admin := newToken(t, s, api.TokenCreateParams{Name: "a", Scopes: []string{"admin"}})
	reader := newToken(t, s, api.TokenCreateParams{Name: "r", Scopes: []string{"boxes:read"}})
	if err := s.store.putBox(api.Box{ID: "taken", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		tok, path, body string
		want            int
	}{
		{reader, "/v1/boxes", `{"image":"base"}`, http.StatusForbidden},
		{admin, "/v1/boxes", `{"image":"base","id":"Bad Name"}`, http.StatusBadRequest},
		{admin, "/v1/boxes", `{"image":"base","id":"taken"}`, http.StatusConflict},
		{admin, "/v1/boxes", `{"environment":"nowhere"}`, http.StatusInternalServerError},
		{admin, "/v1/boxes", `{"image":"base","mem_mib":99999999,"vcpus":999}`, http.StatusBadRequest},
		{admin, "/v1/boxes/nothing/fork", `{}`, http.StatusNotFound},
		{admin, "/v1/boxes/batch", `{"image":"base","id":"taken","count":0}`, http.StatusBadRequest},
		{admin, "/v1/snapshots", `{"box":"taken","name":"taken"}`, http.StatusConflict},
	} {
		w, _ := send(t, s, c.tok, http.MethodPost, c.path, c.body, "Prefer", "respond-async")
		waited, _ := send(t, s, c.tok, http.MethodPost, c.path, c.body)
		if w.Code < 400 || w.Code != waited.Code || w.Body.String() != waited.Body.String() {
			t.Errorf("%s %s: detached = %d %s, waiting = %d %s", c.path, c.body, w.Code, w.Body, waited.Code, waited.Body)
		}
		if w.Code != c.want {
			t.Errorf("%s %s = %d %s", c.path, c.body, w.Code, w.Body)
		}
	}
	if boots.Load() != 0 {
		t.Errorf("boots = %d", boots.Load())
	}
}

func TestRespondAsyncIdempotencyKey(t *testing.T) {
	s, boots, release := slowServer(t)
	admin := newToken(t, s, api.TokenCreateParams{Name: "a", Scopes: []string{"admin"}})
	post := func(path, key, body string) (*httptest.ResponseRecorder, map[string]any) {
		return send(t, s, admin, http.MethodPost, path, body, "Prefer", "respond-async", "Idempotency-Key", key)
	}
	for _, c := range [][3]string{
		{"/v1/boxes", `{"image":"base","id":"once"}`, `{"image":"base","id":"other"}`},
		{"/v1/boxes/batch", `{"image":"base","id":"set","count":1}`, `{"image":"base","id":"set","count":2}`},
	} {
		w, body := post(c[0], "k", c[1])
		first := startedOp(t, w, body)
		w, body = post(c[0], "k", c[1])
		if again := startedOp(t, w, body); again != first {
			t.Errorf("%s: a repeat while it runs = %s, want %s", c[0], again, first)
		}
		if w, _ := post(c[0], "k", c[2]); w.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: another body = %d %s", c[0], w.Code, w.Body)
		}
	}
	release()
	w, body := post("/v1/boxes", "k", `{"image":"base","id":"once"}`)
	op := startedOp(t, w, body)
	ended(t, s, admin, op)
	w, body = post("/v1/boxes", "k", `{"image":"base","id":"once"}`)
	after := startedOp(t, w, body)
	if result := ended(t, s, admin, after); result["id"] != "once" || w.Header().Get(idempotentReplayHeader) != "true" {
		t.Errorf("a repeat after it ended = %v, replayed %q", result, w.Header().Get(idempotentReplayHeader))
	}
	w, body = post("/v1/boxes/batch", "k", `{"image":"base","id":"set","count":1}`)
	ended(t, s, admin, startedOp(t, w, body))
	if boots.Load() != 2 {
		t.Errorf("boots = %d, want one for each key", boots.Load())
	}
}

// A token reads the operation it started, also before the box is there to judge
// it by, and no other token limited to boxes or an environment does.
func TestLimitedTokenReadsItsOwnOperation(t *testing.T) {
	s, _, release := slowServer(t)
	e, err := s.store.addEnvironment(api.Environment{Slug: "e"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "src", Worker: "w1", State: api.BoxAsleep, Image: "base", VCPUs: 1, MemMiB: 512, Environment: e.ID, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.recordBoxNetwork("src", "open", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("src", boxMeta{environment: e.ID, kind: api.BoxWork}); err != nil {
		t.Fatal(err)
	}
	// Known to hold no logins, so the snapshot needs no grant.
	if err := grantBox(s.store.writeDB.Exec, "src", []string{}); err != nil {
		t.Fatal(err)
	}
	boxes := newToken(t, s, api.TokenCreateParams{Name: "b", Scopes: []string{"boxes:read", "boxes:write"}, Boxes: []string{"m-1", "m-2"}})
	env := newToken(t, s, api.TokenCreateParams{Name: "e", Scopes: []string{"boxes:read", "boxes:write"}, Environment: "e"})
	other := newToken(t, s, api.TokenCreateParams{Name: "o", Scopes: []string{"boxes:read", "boxes:write"}, Boxes: []string{"m-1"}})

	w, body := send(t, s, boxes, http.MethodPost, "/v1/boxes/batch", `{"image":"base","id":"m","count":2}`, "Prefer", "respond-async")
	batch := startedOp(t, w, body)
	w, body = send(t, s, env, http.MethodPost, "/v1/snapshots", `{"box":"src","name":"kept"}`, "Prefer", "respond-async")
	snapshot := startedOp(t, w, body)
	for _, c := range []struct {
		tok, op string
		want    int
	}{
		{boxes, batch, http.StatusOK}, {boxes, snapshot, http.StatusNotFound},
		{env, snapshot, http.StatusOK}, {env, batch, http.StatusNotFound},
		{other, batch, http.StatusNotFound},
	} {
		if w, _ := send(t, s, c.tok, http.MethodGet, "/v1/operations/"+c.op, ""); w.Code != c.want {
			t.Errorf("read %s = %d %s, want %d", c.op, w.Code, w.Body, c.want)
		}
	}
	release()
	ended(t, s, boxes, batch)
	ended(t, s, env, snapshot)
	// The owner is in the record too, for after a restart.
	if stored, err := s.store.op(batch); err != nil || stored.Owner == "" {
		t.Errorf("stored operation = %+v, %v", stored, err)
	}
}

func TestMCPWaitFalse(t *testing.T) {
	s, _, release := slowServer(t)
	if err := s.store.putBox(api.Box{ID: "src", Worker: "w1", State: api.BoxAsleep, Image: "base", VCPUs: 1, MemMiB: 512, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.recordBoxNetwork("src", "open", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	tok := &api.APIToken{ID: "t1", Scopes: []string{"admin"}}
	srv := mcpserver.New(&tokenMCPBackend{s: s, tok: tok}, "test")
	call := func(tool, args string) map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		raw, _ := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`}}`))
		var resp struct {
			Result struct {
				IsError           bool           `json:"isError"`
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil || resp.Result.IsError || resp.Result.StructuredContent == nil {
			t.Fatalf("%s: %s", tool, raw)
		}
		return resp.Result.StructuredContent
	}
	var ops []string
	for tool, args := range map[string]string{
		"hutch_create_box":    `{"image":"base","id":"made","wait":false}`,
		"hutch_create_boxes":  `{"image":"base","id":"many","count":2,"wait":false}`,
		"hutch_fork_box":      `{"box":"src","name":"copy","wait":false}`,
		"hutch_save_snapshot": `{"box":"src","name":"kept","wait":false}`,
	} {
		got := call(tool, args)
		id, _ := got["operation"].(string)
		if id == "" || len(got) != 1 {
			t.Fatalf("%s = %v, want the operation alone", tool, got)
		}
		ops = append(ops, id)
	}
	release()
	for _, id := range ops {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			op := call("hutch_get_operation", `{"id":"`+id+`"}`)
			if op["state"] == string(api.OperationDone) && op["result"] != nil {
				break
			}
			if op["state"] != string(api.OperationRunning) || time.Now().After(deadline) {
				t.Fatalf("operation = %v", op)
			}
		}
	}
}

// The CLI's --detach, over its socket: one box named as typed, with its terminal.
func TestDetachedBoxBatch(t *testing.T) {
	s, _, release := slowServer(t)
	params := func(p api.BoxBatchParams) json.RawMessage {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	start := func(p api.BoxBatchParams) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := s.boxBatch(ctx, params(p), rpc.NewOutWriters(nil, nil))
		if err != nil {
			t.Fatal(err)
		}
		return res.(api.OperationStarted).Operation
	}
	result := func(id string) string {
		t.Helper()
		release()
		op, _, err := s.findOp(id)
		if err != nil {
			t.Fatal(err)
		}
		<-op.done
		return string(op.snapshot().Result)
	}
	one := start(api.BoxBatchParams{Count: 1, Name: "solo", Boot: &api.BootParams{Image: "base"}, Thread: &api.ThreadParams{Cmd: "true"}, Detach: true})
	two := start(api.BoxBatchParams{Count: 2, Name: "pair", Boot: &api.BootParams{Image: "base"}, Detach: true})
	if got := result(one); !strings.Contains(got, `"id":"solo"`) || !strings.Contains(got, `"thread_error"`) {
		t.Errorf("one box's result = %s", got)
	}
	if got := result(two); !strings.Contains(got, `"name":"pair-2"`) {
		t.Errorf("batch's result = %s", got)
	}
	_, err := s.boxBatch(t.Context(), params(api.BoxBatchParams{Count: 1, Name: "solo", Boot: &api.BootParams{Image: "base"}, Detach: true}), rpc.NewOutWriters(nil, nil))
	if rpc.KindOf(err) != rpc.Conflict {
		t.Errorf("a taken name = %v, want a conflict at once", err)
	}
}
