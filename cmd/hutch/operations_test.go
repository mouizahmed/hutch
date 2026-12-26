package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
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

// Ctrl-C while following stops following: the error names the operation, and
// the operation isn't canceled.
func TestCtrlCStopsFollowingAnOperation(t *testing.T) {
	var canceled atomic.Bool
	sess := operationsPeer(t, rpc.Mux{
		api.BoxMove: func(ctx context.Context, _ json.RawMessage, out *rpc.Out) (any, error) {
			if err := out.Operation("op-7"); err != nil {
				return nil, err
			}
			if err := out.Stdout([]byte("moving\n")); err != nil {
				return nil, err
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
		api.OperationCancel: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			canceled.Store(true)
			return api.Operation{}, nil
		},
	})
	// The follower handles the operation ID before it passes the next frame to stdout.
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	err := callOperation(ctx, sess, api.BoxMove, api.MoveParams{ID: "b"}, nil, interruptOnWrite(interrupt), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "hutch operations op-7") {
		t.Fatalf("error = %v, want how to check op-7", err)
	}
	if canceled.Load() {
		t.Fatal("following canceled the operation")
	}

	// A throwaway box's creation isn't wanted once its caller is gone.
	ctx, interrupt = context.WithCancel(t.Context())
	defer interrupt()
	if err := callOperationOrCancel(ctx, sess, api.BoxMove, api.MoveParams{ID: "b"}, nil, interruptOnWrite(interrupt), io.Discard); err == nil {
		t.Fatal("no error after Ctrl-C")
	}
	if !canceled.Load() {
		t.Fatal("the operation wasn't canceled")
	}
}

// An upgrade waits until the lead runs no operation, and an older lead that
// doesn't know the call has none.
func TestWaitForOperations(t *testing.T) {
	var polls atomic.Int32
	sess := operationsPeer(t, rpc.Mux{
		api.OperationList: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			if polls.Add(1) < 2 {
				return []api.Operation{{ID: "op-1", Kind: api.OpMove, Box: "b1", State: api.OperationRunning, Started: time.Now()}}, nil
			}
			return []api.Operation{}, nil
		},
	})
	if err := waitForOperations(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	if polls.Load() < 2 {
		t.Fatalf("polled %d times, want it to wait for the move", polls.Load())
	}

	old := operationsPeer(t, rpc.Mux{})
	if err := waitForOperations(t.Context(), old); err != nil {
		t.Fatalf("a lead without operations: %v", err)
	}

	// Ctrl-C stops waiting.
	busy := operationsPeer(t, rpc.Mux{
		api.OperationList: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return []api.Operation{{ID: "op-2", Kind: api.OpResize, State: api.OperationRunning, Started: time.Now()}}, nil
		},
	})
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	if err := waitForOperations(ctx, busy); err == nil {
		t.Fatal("waited past Ctrl-C")
	}
}
