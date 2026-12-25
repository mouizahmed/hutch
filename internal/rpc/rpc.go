// Package rpc carries calls over multiplexed streams: each call opens a stream,
// sends one Request, and reads Frames until a result, error, or exit frame.
package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/wire"
)

type Request struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

const (
	FrameResult = "result"
	FrameError  = "error"
	FrameStdout = "stdout"
	FrameStderr = "stderr"
	FrameExit   = "exit"
	// FrameOperation names the operation a call follows; the call goes on
	// without its caller if it goes away.
	FrameOperation = "operation"
)

type Frame struct {
	Type     string          `json:"type"`
	Result   json.RawMessage `json:"result,omitempty"`
	Error    string          `json:"error,omitempty"`
	Code     Kind            `json:"code,omitempty"` // an error frame's Kind
	Data     []byte          `json:"data,omitempty"`
	ExitCode int             `json:"exit_code,omitempty"`
	// Operation is an operation frame's operation ID.
	Operation string `json:"operation,omitempty"`
}

// Out sends intermediate frames (output streams) from a handler.
type Out struct {
	mu     sync.Mutex
	conn   net.Conn
	stdout io.Writer
	stderr io.Writer
}

// NewOutWriters returns an Out that writes stdout and stderr frames directly to
// the given writers instead of a framed RPC connection.
func NewOutWriters(stdout, stderr io.Writer) *Out {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	return &Out{stdout: stdout, stderr: stderr}
}

func (o *Out) send(f Frame) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stdout != nil || o.stderr != nil {
		if f.Type == FrameOperation {
			return nil
		}
		w := o.stdout
		if f.Type == FrameStderr {
			w = o.stderr
		}
		if w == nil {
			return nil
		}
		_, err := w.Write(f.Data)
		return err
	}
	return wire.WriteMax(o.conn, f, wire.MaxRPCFrame)
}

func (o *Out) Stdout(b []byte) error { return o.send(Frame{Type: FrameStdout, Data: b}) }
func (o *Out) Stderr(b []byte) error { return o.send(Frame{Type: FrameStderr, Data: b}) }

// Operation tells the caller which operation its call follows.
func (o *Out) Operation(id string) error {
	if o == nil {
		return nil
	}
	return o.send(Frame{Type: FrameOperation, Operation: id})
}

// Writers adapts Out to io.Writers for stdout and stderr; a nil Out (a handler
// called directly) discards.
func (o *Out) Writers() (stdout, stderr io.Writer) {
	if o == nil {
		return io.Discard, io.Discard
	}
	return writerFunc(o.Stdout), writerFunc(o.Stderr)
}

type writerFunc func([]byte) error

func (f writerFunc) Write(b []byte) (int, error) {
	if err := f(b); err != nil {
		return 0, err
	}
	return len(b), nil
}

// ExitCode is returned by a handler to end the call with an exit frame.
type ExitCode int

type Handler func(ctx context.Context, params json.RawMessage, out *Out) (any, error)

type Mux map[string]Handler

// StreamHandler owns the stream after the request: both sides exchange their own
// frames, as interactive sessions do.
type StreamHandler func(ctx context.Context, params json.RawMessage, conn net.Conn) error

type Streams map[string]StreamHandler

// Serve accepts streams from a session and dispatches each to its handler until
// the session closes.
func Serve(ctx context.Context, sess *yamux.Session, mux Mux, streams Streams) error {
	for {
		conn, err := sess.Accept()
		if err != nil {
			if errors.Is(err, io.EOF) || sess.IsClosed() {
				return nil
			}
			return err
		}
		go handle(ctx, conn, mux, streams)
	}
}

func handle(ctx context.Context, conn net.Conn, mux Mux, streams Streams) {
	defer func() {
		conn.SetReadDeadline(time.Now())
		conn.Close()
	}()
	var req Request
	if err := wire.ReadMax(conn, &req, wire.MaxRPCFrame); err != nil {
		return
	}
	if sh, ok := streams[req.Method]; ok {
		if err := sh(ctx, req.Params, conn); err != nil {
			WriteError(conn, err)
		}
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		var b [1]byte
		conn.Read(b[:])
		cancel()
	}()

	out := &Out{conn: conn}
	h, ok := mux[req.Method]
	if !ok {
		out.send(Frame{Type: FrameError, Error: fmt.Sprintf("unknown method %q", req.Method)})
		return
	}
	result, err := h(ctx, req.Params, out)
	switch {
	case err != nil:
		out.send(errorFrame(err))
	default:
		if code, ok := result.(ExitCode); ok {
			out.send(Frame{Type: FrameExit, ExitCode: int(code)})
			return
		}
		b, err := json.Marshal(result)
		if err != nil {
			log.Printf("rpc %s: marshal result: %v", req.Method, err)
			out.send(Frame{Type: FrameError, Error: "internal error"})
			return
		}
		out.send(Frame{Type: FrameResult, Result: b})
	}
}

// Stream calls method and passes every frame to onFrame until the final one.
func Stream(ctx context.Context, sess *yamux.Session, method string, params any, onFrame func(Frame) error) error {
	conn, err := OpenStream(ctx, sess, method, params)
	if err != nil {
		return err
	}
	defer conn.Close()
	for {
		var f Frame
		if err := wire.ReadMax(conn, &f, wire.MaxRPCFrame); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%s: %w", method, err)
		}
		if f.Type == FrameError {
			return f.Err()
		}
		if err := onFrame(f); err != nil {
			return err
		}
		if f.Type == FrameResult || f.Type == FrameExit {
			return nil
		}
	}
}

// Plain is err as a person is to read it: a time limit that passed says so,
// not "context deadline exceeded".
func Plain(err error) string {
	return strings.ReplaceAll(err.Error(), context.DeadlineExceeded.Error(),
		"it took too long to answer: the machine may be busy or its disk slow; try again, or run hutch doctor")
}

// Call calls method and decodes its result into result (which may be nil),
// dropping any output it streams first.
func Call(ctx context.Context, sess *yamux.Session, method string, params, result any) error {
	return CallOutput(ctx, sess, method, params, result, io.Discard, io.Discard)
}

// CallOutput calls a method that streams output before its result.
func CallOutput(ctx context.Context, sess *yamux.Session, method string, params, result any, stdout, stderr io.Writer) error {
	return CallFollow(ctx, sess, method, params, result, stdout, stderr, nil)
}

// CallFollow is CallOutput for a method that runs as an operation: onOperation,
// if not nil, gets the operation's ID before any output. When ctx ends the call
// stops following; the operation goes on.
func CallFollow(ctx context.Context, sess *yamux.Session, method string, params, result any, stdout, stderr io.Writer, onOperation func(id string)) error {
	return Stream(ctx, sess, method, params, func(f Frame) error {
		switch f.Type {
		case FrameOperation:
			if onOperation != nil {
				onOperation(f.Operation)
			}
		case FrameStdout:
			_, err := stdout.Write(f.Data)
			return err
		case FrameStderr:
			_, err := stderr.Write(f.Data)
			return err
		case FrameExit:
			return errors.New("unexpected exit frame")
		case FrameResult:
			if result != nil {
				return json.Unmarshal(f.Result, result)
			}
		}
		return nil
	})
}

// Exec calls a method that streams output and ends with an exit code.
func Exec(ctx context.Context, sess *yamux.Session, method string, params any, stdout, stderr io.Writer) (int, error) {
	code := -1
	err := Stream(ctx, sess, method, params, func(f Frame) error {
		switch f.Type {
		case FrameStdout:
			_, err := stdout.Write(f.Data)
			return err
		case FrameStderr:
			_, err := stderr.Write(f.Data)
			return err
		case FrameResult:
			return errors.New("unexpected result frame")
		case FrameExit:
			code = f.ExitCode
		}
		return nil
	})
	return code, err
}

// Decode unmarshals handler params; unknown fields are ignored for compatibility.
func Decode(params json.RawMessage, v any) error {
	if len(params) == 0 {
		return errors.New("missing params")
	}
	return json.Unmarshal(params, v)
}

// Typed adapts a handler with decoded params into a Handler.
func Typed[P any](fn func(context.Context, P, *Out) (any, error)) Handler {
	return func(ctx context.Context, params json.RawMessage, out *Out) (any, error) {
		var p P
		if err := Decode(params, &p); err != nil {
			return nil, err
		}
		return fn(ctx, p, out)
	}
}

// Relay forwards a call from one session to another, frame by frame, so the
// server can pass CLI calls through to a worker without understanding them.
func Relay(ctx context.Context, to *yamux.Session, method string, params json.RawMessage, out *Out) (any, error) {
	var result json.RawMessage
	var code *int
	err := Stream(ctx, to, method, params, func(f Frame) error {
		switch f.Type {
		case FrameStdout, FrameStderr:
			return out.send(f)
		case FrameResult:
			result = f.Result
		case FrameExit:
			c := f.ExitCode
			code = &c
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if code != nil {
		return ExitCode(*code), nil
	}
	return result, nil
}

// WriteError ends a stream with an error frame.
func WriteError(conn net.Conn, err error) error {
	return wire.WriteMax(conn, errorFrame(err), wire.MaxRPCFrame)
}

// OpenStream sends a request for a StreamHandler and returns the stream.
func OpenStream(ctx context.Context, sess *yamux.Session, method string, params any) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := sess.Open()
	if err != nil {
		return nil, err
	}
	stream := &contextConn{Conn: conn}
	stream.stop = context.AfterFunc(ctx, func() {
		// yamux Close sends FIN but doesn't interrupt an already blocked Read.
		conn.SetDeadline(time.Now())
		conn.Close()
	})
	p, err := json.Marshal(params)
	if err != nil {
		stream.Close()
		return nil, err
	}
	if err := wire.WriteMax(stream, Request{Method: method, Params: p}, wire.MaxRPCFrame); err != nil {
		stream.Close()
		return nil, err
	}
	return stream, nil
}

// contextConn closes its stream when the call context ends, and releases the
// cancellation callback when its owner closes the stream first.
type contextConn struct {
	net.Conn
	stop func() bool
}

func (c *contextConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

// Splice copies bytes both ways until either side closes, then closes both.
func Splice(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(a, b); done <- struct{}{} }()
	go func() { io.Copy(b, a); done <- struct{}{} }()
	<-done
	a.SetDeadline(time.Now())
	b.SetDeadline(time.Now())
	a.Close()
	b.Close()
	<-done
}
