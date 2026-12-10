package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestHTTPWorkerLogs(t *testing.T) {
	s := newTestServer(t)
	var asked api.MachineLogsParams
	next := make(chan string)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "vps2", Online: true}, rpc.Mux{
		api.MachineLogs: func(ctx context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			_ = json.Unmarshal(raw, &asked)
			_ = out.Stdout([]byte("first\n"))
			for asked.Follow {
				select {
				case line := <-next:
					_ = out.Stdout([]byte(line + "\n"))
				case <-ctx.Done():
					return rpc.ExitCode(0), nil
				}
			}
			_ = out.Stdout([]byte("second\n"))
			return rpc.ExitCode(0), nil
		},
	}, nil)
	token := func(scope string) string {
		raw, _ := json.Marshal(api.TokenCreateParams{Name: scope, Scopes: []string{scope}})
		res, err := s.tokenCreate(t.Context(), raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.(api.TokenCreateResult).Secret
	}
	admin := token("admin")
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	// Only an admin token reads a log, and only of a connected machine.
	for _, scope := range []string{"boxes:read", "boxes:write", "exec"} {
		resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/workers/w1/logs", token(scope), nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s token: status %d, want 403", scope, resp.StatusCode)
		}
	}
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/workers/nope/logs", admin, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown machine: status %d, want 404", resp.StatusCode)
	}

	// Recent lines come back as JSON, with the bounds passed to the machine.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/workers/w1/logs?lines=5&since=10m", admin, nil)
	var got struct{ ID, Logs string }
	err := json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || got.Logs != "first\nsecond\n" {
		t.Fatalf("logs = %d %+v %v", resp.StatusCode, got, err)
	}
	if asked.Lines != 5 || asked.Since != "10m" || asked.Follow || asked.ID != "w1" {
		t.Fatalf("machine was asked %+v", asked)
	}

	// Following sends a new line within a second of the machine logging it.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/workers/w1/logs?follow=true", admin, nil)
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || ct != "text/event-stream" {
		t.Fatalf("follow = %d %s", resp.StatusCode, ct)
	}
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if l, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				lines <- l
			}
		}
	}()
	read := func() string {
		select {
		case l := <-lines:
			return l
		case <-time.After(time.Second):
			t.Fatal("no line within a second")
			return ""
		}
	}
	if l := read(); l != "first" {
		t.Fatalf("first line = %q", l)
	}
	next <- "later"
	if l := read(); l != "later" {
		t.Fatalf("followed line = %q", l)
	}
}

// The CLI reaches a machine's log through the lead's RPC.
func TestMachineLogsRPC(t *testing.T) {
	s := newTestServer(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "vps2", Online: true}, rpc.Mux{
		api.MachineLogs: func(_ context.Context, _ json.RawMessage, out *rpc.Out) (any, error) {
			_ = out.Stdout([]byte("hutchd line\n"))
			return rpc.ExitCode(0), nil
		},
	}, nil)
	var stdout strings.Builder
	res, err := s.machineLogs(t.Context(), json.RawMessage(`{"id":"w1"}`), rpc.NewOutWriters(&stdout, &stdout))
	if err != nil || res != rpc.ExitCode(0) || stdout.String() != "hutchd line\n" {
		t.Fatalf("logs = %q, %v, %v", stdout.String(), res, err)
	}
	if _, err := s.machineLogs(t.Context(), json.RawMessage(`{"id":"gone"}`), nil); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("an offline machine: %v", err)
	}
}
