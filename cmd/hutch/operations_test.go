package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/client"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

func operationsPeer(t *testing.T, mux rpc.Mux) *yamux.Session { return testPeer(t, mux, nil) }

func testPeer(t *testing.T, mux rpc.Mux, streams rpc.Streams) *yamux.Session {
	t.Helper()
	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	client, err := yamux.Client(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close(); server.Close() })
	go rpc.Serve(t.Context(), server, mux, streams)
	return client
}

type interruptOnWrite context.CancelFunc

func (interrupt interruptOnWrite) Write(p []byte) (int, error) {
	interrupt()
	return len(p), nil
}

// answers is what a fake machine says to each "METHOD /v1/path" pattern: a value
// for JSON, or a handler.
type answers map[string]any

// v1Stream serves a over the CLI's connection.
func v1Stream(t *testing.T, a answers) rpc.Streams {
	t.Helper()
	mux := http.NewServeMux()
	for pattern, answer := range a {
		h, ok := answer.(func(http.ResponseWriter, *http.Request))
		if !ok {
			h = func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(answer) }
		}
		mux.HandleFunc(pattern, h)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return rpc.Streams{api.V1: func(_ context.Context, _ json.RawMessage, conn net.Conn) error {
		up, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			return err
		}
		if err := wire.WriteMax(conn, rpc.Frame{Type: rpc.FrameResult}, wire.MaxRPCFrame); err != nil {
			return err
		}
		rpc.Splice(conn, up)
		return nil
	}}
}

// Ctrl-C while following stops following: the error names the operation, and
// the operation isn't canceled.
func TestCtrlCStopsFollowingAnOperation(t *testing.T) {
	var canceled atomic.Bool
	hang := func(ctx context.Context, _ json.RawMessage, out *rpc.Out) (any, error) {
		if err := out.Operation("op-7"); err != nil {
			return nil, err
		}
		if err := out.Stdout([]byte("working\n")); err != nil {
			return nil, err
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	sess := testPeer(t, rpc.Mux{api.ServerGC: hang, api.BoxBoot: hang}, v1Stream(t, answers{
		"POST /v1/boxes/b/move": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"operation\",\"id\":\"op-7\"}\n\ndata: {\"type\":\"log\",\"stream\":\"stdout\",\"text\":\"moving\"}\n\n")
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		},
		"POST /v1/operations/op-7/cancel": func(http.ResponseWriter, *http.Request) { canceled.Store(true) },
	}))
	follows := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "hutch operations op-7") {
			t.Fatalf("%s: error = %v, want how to check op-7", what, err)
		}
	}
	// The follower handles the operation ID before it passes the next frame to stdout.
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	follows("a call", callOperation(ctx, sess, api.ServerGC, struct{}{}, nil, interruptOnWrite(interrupt), io.Discard))

	ctx, interrupt = context.WithCancel(t.Context())
	defer interrupt()
	shown, stdout, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer shown.Close()
	defer stdout.Close()
	go func() {
		_, _ = shown.Read(make([]byte, 1))
		interrupt()
	}()
	follows("a route", v1Operation(ctx, sess, "/v1/boxes/b/move", nil, nil, stdout))
	if canceled.Load() {
		t.Fatal("following canceled the operation")
	}

	// A throwaway box's creation isn't wanted once its caller is gone.
	ctx, interrupt = context.WithCancel(t.Context())
	defer interrupt()
	if err := callOperationOrCancel(ctx, sess, api.BoxBoot, api.BootParams{ID: "b"}, nil, interruptOnWrite(interrupt), io.Discard); err == nil {
		t.Fatal("no error after Ctrl-C")
	}
	if !canceled.Load() {
		t.Fatal("the operation wasn't canceled")
	}
}

// An upgrade waits until the lead runs no operation.
func TestWaitForOperations(t *testing.T) {
	var polls atomic.Int32
	running := []api.Operation{{ID: "op-1", Kind: api.OpMove, Box: "b1", State: api.OperationRunning, Started: time.Now()}}
	sess := testPeer(t, nil, v1Stream(t, answers{"GET /v1/operations": func(w http.ResponseWriter, _ *http.Request) {
		ops := running
		if polls.Add(1) > 1 {
			ops = nil
		}
		_ = json.NewEncoder(w).Encode(ops)
	}}))
	if err := waitForOperations(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	if polls.Load() < 2 {
		t.Fatalf("polled %d times, want it to wait for the move", polls.Load())
	}

	// A lead from before /v1 says what to do about it.
	if err := waitForOperations(t.Context(), operationsPeer(t, rpc.Mux{})); err == nil || err.Error() != client.ErrOldMachine.Error() {
		t.Fatalf("an old lead: %v", err)
	}

	// Ctrl-C stops waiting.
	busy := testPeer(t, nil, v1Stream(t, answers{"GET /v1/operations": running}))
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	if err := waitForOperations(ctx, busy); err == nil {
		t.Fatal("waited past Ctrl-C")
	}
}

// A device sign-in is hutchd's to finish: the CLI asks until it has, and Ctrl-C
// cancels it.
func TestDeviceSignIn(t *testing.T) {
	var asked atomic.Int32
	canceled := make(chan struct{})
	approve := true
	sess := testPeer(t, nil, v1Stream(t, answers{
		"POST /v1/providers/openai/oauth": api.AuthOAuthStartResult{SessionID: "s1", Flow: "device", UserCode: "ABCD", VerificationURI: "https://example.com"},
		"GET /v1/auth/oauth/s1": func(w http.ResponseWriter, _ *http.Request) {
			if asked.Add(1) < 2 || !approve {
				_, _ = io.WriteString(w, `{"state":"pending"}`)
				return
			}
			_, _ = io.WriteString(w, `{"state":"done","entry":{"name":"codex","profile":"work","health":"valid"}}`)
		},
		"DELETE /v1/auth/oauth/s1": func(http.ResponseWriter, *http.Request) { close(canceled) },
	}))
	if err := runOAuth(t.Context(), sess, "/v1/providers/openai/oauth", api.ProviderOAuthParams{Agent: "codex"}, "openai"); err != nil || asked.Load() != 2 {
		t.Fatalf("signed in after asking %d times: %v", asked.Load(), err)
	}
	approve = false
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	if err := runOAuth(ctx, sess, "/v1/providers/openai/oauth", nil, "openai"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stopped: %v", err)
	}
	select {
	case <-canceled:
	default:
		t.Fatal("the sign-in wasn't canceled")
	}
}

func TestCtrlCGivesUpAQueuedCreate(t *testing.T) {
	for _, waiting := range []bool{true, false} {
		want := "stopped following; the operation keeps running"
		if waiting {
			want = "canceled the queued create"
		}
		t.Run(want, func(t *testing.T) {
			var called atomic.Bool
			sess := testPeer(t, rpc.Mux{
				api.BoxBoot: func(ctx context.Context, _ json.RawMessage, out *rpc.Out) (any, error) {
					if err := out.Operation("op-7"); err != nil {
						return nil, err
					}
					if err := out.Stderr([]byte("boot output\n")); err != nil {
						return nil, err
					}
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}, v1Stream(t, answers{"POST /v1/operations/op-7/give-up": func(w http.ResponseWriter, _ *http.Request) {
				called.Store(true)
				if !waiting {
					http.Error(w, "already started", http.StatusConflict)
				}
			}}))
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			err := callOperation(ctx, sess, api.BoxBoot, api.BootParams{ID: "b"}, nil, io.Discard, interruptOnWrite(interrupt))
			if err == nil || !strings.Contains(err.Error(), want) || !called.Load() {
				t.Fatalf("Ctrl-C = %v, conditional cancel called = %v, want %q", err, called.Load(), want)
			}
		})
	}
}

// --detach prints the operation's ID alone on stdout, for a script.
func TestDetachPrintsTheOperationID(t *testing.T) {
	sess := testPeer(t, rpc.Mux{api.BoxNewBatch: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
		var p api.BoxBatchParams
		if err := rpc.Decode(raw, &p); err != nil || !p.Detach {
			return nil, errors.New("asked to wait")
		}
		return api.OperationStarted{Operation: "op-1"}, nil
	}}, v1Stream(t, answers{"POST /v1/boxes/b/move": func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Prefer") != "respond-async" {
			http.Error(w, "asked to wait", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"operation":"op-2"}`)
	}}))
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = write
	defer func() { os.Stdout = stdout }()
	created := startBoxes(t.Context(), sess, api.BoxBatchParams{Count: 1})
	moved := v1Start(t.Context(), sess, "/v1/boxes/b/move", nil)
	write.Close()
	printed, _ := io.ReadAll(read)
	if created != nil || moved != nil || string(printed) != "op-1\nop-2\n" {
		t.Fatalf("printed %q, errors %v and %v", printed, created, moved)
	}
}
