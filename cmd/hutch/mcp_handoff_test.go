package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// hutch mcp serves hutch cloud and hutch local itself: they're listed with
// hutchd's tools, run against this computer's checkout, and never reach hutchd's
// MCP server.
func TestMCPHandoffTools(t *testing.T) {
	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = nil
	cfg.Logger = log.New(io.Discard, "", 0)
	machine, err := yamux.Server(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer machine.Close()
	client, err := yamux.Client(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var mu sync.Mutex
	var forwarded []string
	mux := rpc.Mux{
		api.BoxList: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return []api.Box{{ID: "far", Environment: "env_000000000001", Base: "main"}}, nil
		},
		api.EnvironmentList: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return []api.Environment{{ID: "env_000000000001", Slug: "other", Repos: []api.EnvironmentRepo{{Repo: "github.com/acme/other", Path: api.RootPath}}}}, nil
		},
		api.MCPMessage: func(_ context.Context, msg json.RawMessage, _ *rpc.Out) (any, error) {
			mu.Lock()
			forwarded = append(forwarded, string(msg))
			mu.Unlock()
			return json.RawMessage(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"hutch_wait","inputSchema":{}}]}}`), nil
		},
	}
	go rpc.Serve(context.Background(), machine, mux, nil)

	conn := &mcpConn{sess: client}
	srv := mcpserver.NewProxy(conn.forward, handoffTools(conn)...)
	call := func(msg string) map[string]any {
		t.Helper()
		raw, ok := srv.HandleMessage(context.Background(), []byte(msg))
		if !ok {
			t.Fatalf("no reply to %s", msg)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	list := call(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var names []string
	for _, tool := range list["result"].(map[string]any)["tools"].([]any) {
		names = append(names, tool.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "hutch_wait,hutch_move_to_box,hutch_bring_back" {
		t.Fatalf("tools: %v", names)
	}

	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	dirJSON, _ := json.Marshal(repo) // Windows paths have backslashes
	toolErr := func(msg string) string {
		t.Helper()
		res := call(msg)["result"].(map[string]any)
		if res["isError"] != true {
			t.Fatalf("expected a tool error: %+v", res)
		}
		return res["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	if got := toolErr(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hutch_bring_back","arguments":{"box":"far","dir":` + string(dirJSON) + `}}}`); !strings.Contains(got, "run this in a checkout of github.com/acme/other") {
		t.Fatalf("bring_back into the wrong checkout: %s", got)
	}
	if got := toolErr(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"hutch_bring_back","arguments":{}}}`); got != "box is required" {
		t.Fatalf("bring_back without a box: %s", got)
	}
	if got := toolErr(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"hutch_move_to_box","arguments":{"agent":"claude","no_session":true}}}`); !strings.Contains(got, "can't both be set") {
		t.Fatalf("move_to_box with agent and no_session: %s", got)
	}
	if got := toolErr(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"hutch_move_to_box","arguments":{"path":"x"}}}`); !strings.Contains(got, "invalid tool arguments") {
		t.Fatalf("move_to_box with an unknown argument: %s", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(forwarded) != 1 || !strings.Contains(forwarded[0], "tools/list") {
		t.Fatalf("forwarded to hutchd: %v", forwarded)
	}
}
