package rpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/mouizahmed/hutch/internal/wire"
)

func TestOpenStreamCancelUnblocksRead(t *testing.T) {
	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	client, err := yamux.Client(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(b, cfg)
	if err != nil {
		client.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := OpenStream(ctx, client, "wait", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	peer, err := server.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	var req Request
	if err := wire.ReadMax(peer, &req, wire.MaxRPCFrame); err != nil {
		t.Fatal(err)
	}

	readDone := make(chan error, 1)
	go func() {
		var frame Frame
		readDone <- wire.ReadMax(conn, &frame, wire.MaxRPCFrame)
	}()
	cancel()
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("read succeeded after its context was canceled")
		}
	case <-time.After(time.Second):
		t.Fatal("cancel did not unblock the stream read")
	}
}

func TestSpliceUnblocksYamuxReads(t *testing.T) {
	makePair := func() (net.Conn, net.Conn) {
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
			client.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			client.Close()
			server.Close()
		})
		s1, err := client.Open()
		if err != nil {
			t.Fatal(err)
		}
		s2, err := server.Accept()
		if err != nil {
			s1.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			s1.Close()
			s2.Close()
		})
		return s1, s2
	}

	a, peerA := makePair()
	b, peerB := makePair()
	_ = peerB // stays open and silent so b.Read blocks inside Splice

	done := make(chan struct{})
	go func() {
		Splice(a, b)
		close(done)
	}()

	// Closing peerA causes a.Read to return EOF, triggering Splice teardown
	// while the other goroutine is still blocked in b.Read.
	peerA.Close()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Splice hung waiting on blocked yamux Read")
	}
}

func TestTerminalFrameValidationAndTyped(t *testing.T) {
	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	client, err := yamux.Client(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(b, cfg)
	if err != nil {
		client.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})

	type echoParams struct {
		Value string `json:"value"`
	}
	mux := Mux{
		"exit": Typed(func(context.Context, struct{}, *Out) (any, error) {
			return ExitCode(7), nil
		}),
		"echo": Typed(func(_ context.Context, p echoParams, _ *Out) (any, error) {
			return p.Value, nil
		}),
	}
	go Serve(t.Context(), server, mux, nil)

	var out string
	if err := Call(t.Context(), client, "echo", echoParams{Value: "ok"}, &out); err != nil {
		t.Fatalf("Typed Call failed: %v", err)
	}
	if out != "ok" {
		t.Fatalf("got %q, want %q", out, "ok")
	}
	if err := Call(t.Context(), client, "exit", struct{}{}, &out); err == nil || err.Error() != "unexpected exit frame" {
		t.Fatalf("Call on exit handler: got %v, want unexpected exit frame", err)
	}
	code, err := Exec(t.Context(), client, "echo", echoParams{Value: "ok"}, io.Discard, io.Discard)
	if code != -1 || err == nil || err.Error() != "unexpected result frame" {
		t.Fatalf("Exec on result handler: got (%d, %v), want (-1, unexpected result frame)", code, err)
	}
}

// An error's Kind crosses the call; an error without one arrives without one.
func TestErrorKindCrossesCall(t *testing.T) {
	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	client, err := yamux.Client(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(b, cfg)
	if err != nil {
		client.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	mux := Mux{
		"missing": Typed(func(context.Context, struct{}, *Out) (any, error) {
			return nil, fmt.Errorf("looking: %w", Errorf(NotFound, "no box %q", "b1"))
		}),
		"broken": Typed(func(context.Context, struct{}, *Out) (any, error) {
			return nil, errors.New("disk on fire")
		}),
	}
	go Serve(t.Context(), server, mux, nil)

	err = Call(t.Context(), client, "missing", struct{}{}, nil)
	if KindOf(err) != NotFound || err.Error() != `looking: no box "b1"` {
		t.Fatalf("got %v (%q)", err, KindOf(err))
	}
	if err := Call(t.Context(), client, "broken", struct{}{}, nil); err == nil || KindOf(err) != "" {
		t.Fatalf("got %v (%q)", err, KindOf(err))
	}
}

// A call that follows an operation learns its ID before any output, and a
// plain CallOutput ignores the frame.
func TestOperationFrameReachesTheCaller(t *testing.T) {
	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	client, err := yamux.Client(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(b, cfg)
	if err != nil {
		client.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	mux := Mux{"op": Typed(func(_ context.Context, _ struct{}, out *Out) (any, error) {
		_ = out.Operation("op-1")
		_ = out.Stdout([]byte("hello"))
		return "done", nil
	})}
	go Serve(t.Context(), server, mux, nil)

	var id, got string
	var out bytes.Buffer
	if err := CallFollow(t.Context(), client, "op", struct{}{}, &got, &out, &out, func(op string) { id = op }); err != nil {
		t.Fatal(err)
	}
	if id != "op-1" || got != "done" || out.String() != "hello" {
		t.Fatalf("id %q, result %q, output %q", id, got, out.String())
	}
	out.Reset()
	if err := CallOutput(t.Context(), client, "op", struct{}{}, &got, &out, &out); err != nil || out.String() != "hello" {
		t.Fatalf("CallOutput: %v, output %q", err, out.String())
	}
	// A handler called directly, without a connection, ignores it.
	var direct bytes.Buffer
	if err := NewOutWriters(&direct, &direct).Operation("op-2"); err != nil || direct.Len() != 0 {
		t.Fatalf("direct: %v, wrote %q", err, direct.String())
	}
}
