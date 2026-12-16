package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// hutch_create_box takes /v1 create's thread and egress, and goes through the
// same server code: the terminal starts in the new box and the policy reaches
// the worker.
func TestMCPCreateBoxThreadAndEgress(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu    sync.Mutex
		boots []api.BootParams
		ops   []api.ThreadOpParams
	)
	mux := rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			boots = append(boots, p)
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: p.Image, Egress: p.Egress, Created: time.Now().UTC()}, nil
		},
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxThreadOp: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ThreadOpParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			mu.Lock()
			ops = append(ops, p)
			mu.Unlock()
			return &guestproto.ThreadStatus{N: 1}, nil
		},
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true, CPUs: 8, MemMiB: 16384}, mux, rpc.Streams{})
	tok := &api.APIToken{Scopes: []string{"boxes:write", "logins"}}
	srv := mcpserver.New(&tokenMCPBackend{s: s, tok: tok}, "test")

	call := func(args string) (struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}, bool) {
		t.Helper()
		msg := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hutch_create_box","arguments":` + args + `}}`
		out, _ := srv.HandleMessage(t.Context(), []byte(msg))
		var resp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
			Error *struct{ Message string } `json:"error"`
		}
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
		return resp.Result, resp.Error == nil
	}

	res, ok := call(`{"id":"mb","image":"ubuntu","egress":"deny","thread":{"agent":"codex","prompt":"fix the tests"}}`)
	if !ok || res.IsError {
		t.Fatalf("create = %+v", res)
	}
	var created mcpserver.CreateBoxResult
	if err := json.Unmarshal([]byte(res.Content[0].Text), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID != "mb" || created.Thread == nil || created.ThreadError != "" {
		t.Fatalf("created = %+v", created)
	}
	if _, err := s.createProfile(t.Context(), api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	// Even with logins scope, omitting credentials grants none.
	for _, tt := range []struct {
		args, id string
		want     []string
	}{
		{`{"id":"mb-none","image":"ubuntu","credentials":[]}`, "mb-none", []string{}},
		{`{"id":"mb-gh","image":"ubuntu","credentials":["gh"]}`, "mb-gh", []string{"default:gh"}},
		{`{"id":"mb-default","image":"ubuntu"}`, "mb-default", []string{}},
		{`{"id":"mb-work","image":"ubuntu","credentials":["gh"],"profile":"work"}`, "mb-work", []string{"work:gh"}},
	} {
		if res, ok := call(tt.args); !ok || res.IsError {
			t.Fatalf("%s: %+v", tt.args, res)
		}
		if got, _ := s.store.boxCredentials(tt.id); got == nil || !slices.Equal(got, tt.want) {
			t.Fatalf("%s: grants = %#v, want %#v", tt.id, got, tt.want)
		}
	}
	tok.Scopes = []string{"boxes:write"}
	if res, _ := call(`{"id":"mb-denied","image":"ubuntu","credentials":["gh"]}`); !res.IsError || !strings.Contains(res.Content[0].Text, "token lacks logins scope") {
		t.Fatalf("missing logins scope: %+v", res)
	}
	if res, ok := call(`{"id":"mb-narrow","image":"ubuntu"}`); !ok || res.IsError {
		t.Fatalf("narrow default: %+v", res)
	}
	if got, _ := s.store.boxCredentials("mb-narrow"); got == nil || len(got) != 0 {
		t.Fatalf("narrow default grants = %#v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(boots) < 1 || boots[0].Egress != "deny" {
		t.Fatalf("boots = %+v", boots)
	}
	if len(ops) != 1 || ops[0].Op.Op != "new" || ops[0].Op.Agent != "codex" || ops[0].Op.Prompt != "fix the tests" {
		t.Fatalf("thread ops = %+v", ops)
	}
	if egress, _, _ := s.store.boxNetwork("mb"); egress != "deny" {
		t.Fatalf("stored egress = %q", egress)
	}

	// The same checks as /v1: cmd can't be combined with an agent, a bad
	// egress mode is refused.
	if res, _ := call(`{"id":"bad1","thread":{"cmd":"htop","agent":"claude"}}`); !res.IsError {
		t.Fatal("cmd with agent was accepted")
	}
	if res, _ := call(`{"id":"bad2","egress":"sometimes"}`); !res.IsError {
		t.Fatal("a bad egress mode was accepted")
	}
}
