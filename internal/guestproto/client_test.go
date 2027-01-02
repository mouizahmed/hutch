package guestproto

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/wire"
)

func TestDialClearsDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := ReadLine(conn); err != nil {
			return
		}
		io.WriteString(conn, "OK 1\n")
		buf := make([]byte, 4)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return
		}
		conn.Write(buf)
	}()

	c := &Client{Addr: ln.Addr().String(), Token: "tok"}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	conn, err := c.Dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	time.Sleep(80 * time.Millisecond)

	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatalf("write after dial deadline failed: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read after dial deadline failed: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("got %q, want ping", buf)
	}
}

func TestDialCancelsHandshake(t *testing.T) {
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	deadline := time.Now().Add(5 * time.Second)
	if err := ln.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		c := &Client{Addr: ln.Addr().String(), Token: "tok"}
		conn, err := c.Dial(ctx)
		if conn != nil {
			conn.Close()
		}
		result <- err
	}()
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLine(peer); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Dial error = %v, want context canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled Dial still waiting for the handshake reply")
	}
}

func TestDialPortClearsDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := ReadLine(conn); err != nil {
			return
		}
		io.WriteString(conn, "OK 1\n")
		var req Request
		if err := wire.Read(conn, &req); err != nil {
			return
		}
		wire.Write(conn, Response{Type: RespOK})
		buf := make([]byte, 4)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return
		}
		conn.Write(buf)
	}()

	c := &Client{Addr: ln.Addr().String(), Token: "tok"}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	conn, err := c.DialPort(ctx, 8080)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	time.Sleep(80 * time.Millisecond)

	if _, err := io.WriteString(conn, "pong"); err != nil {
		t.Fatalf("write after dial deadline failed: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read after dial deadline failed: %v", err)
	}
	if string(buf) != "pong" {
		t.Fatalf("got %q, want pong", buf)
	}
}

func TestCallHonorsContextCancellation(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		ReadLine(conn)
		io.WriteString(conn, "OK 1\n")
		<-done
	}()

	c := &Client{Addr: ln.Addr().String(), Token: "tok"}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err = c.Hello(ctx)
	if err == nil {
		t.Fatal("expected timeout error from Hello")
	}
}

// closingGuest closes each connection it gets in its first closing, and answers
// commands after that. It stops listening when gone.
func closingGuest(t *testing.T, closing time.Duration, gone bool) (c *Client, commands *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "v.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	commands = new(atomic.Int32)
	start := time.Now()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			ReadLine(conn)
			if time.Since(start) >= closing {
				io.WriteString(conn, "OK 1\n")
				var req Request
				if wire.Read(conn, &req) == nil {
					commands.Add(1)
					wire.Write(conn, Response{Type: RespOK})
					wire.Write(conn, Response{Type: RespExit, ExitCode: 7})
				}
			}
			conn.Close()
			if gone {
				ln.Close()
			}
		}
	}()
	return &Client{UDSPath: ln.Addr().String()}, commands
}

// Firecracker closes a connection its guest doesn't take in time, as one that
// has just woken on a machine short of memory may not (HUTCH-478).
func TestCommandWaitsForAWakingGuest(t *testing.T) {
	t.Parallel()
	c, commands := closingGuest(t, 3*time.Second, false)
	code, err := c.Exec(t.Context(), Exec{Argv: []string{"true"}}, io.Discard, io.Discard)
	if err != nil || code != 7 {
		t.Errorf("code %d, %v", code, err)
	}
	if n := commands.Load(); n != 1 {
		t.Errorf("the guest got %d commands, want 1", n)
	}
}

func TestCommandFailsSoonWhenItsBoxIsGone(t *testing.T) {
	t.Parallel()
	c, _ := closingGuest(t, time.Hour, true)
	start := time.Now()
	if _, err := c.Exec(t.Context(), Exec{Argv: []string{"true"}}, io.Discard, io.Discard); err == nil {
		t.Error("a command ran in no box")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("it took %s to fail", d)
	}
}

// FuzzClientResponses feeds a guest's arbitrary reply to each client call: a
// guest is untrusted, so whatever it sends must end in a result or an error,
// never a panic or a hang.
func FuzzClientResponses(f *testing.F) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.Fatal(err)
	}
	defer ln.Close()
	var current atomic.Pointer[[]byte]
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if _, err := ReadLine(conn); err == nil {
				io.WriteString(conn, "OK 1\n")
				var req Request
				if wire.Read(conn, &req) == nil {
					conn.Write(*current.Load())
				}
			}
			conn.Close()
		}
	}()

	frame := func(rs ...Response) []byte {
		var b bytes.Buffer
		for _, r := range rs {
			wire.Write(&b, r)
		}
		return b.Bytes()
	}
	f.Add(uint8(0), frame(Response{Type: RespHello, Version: Version, Guest: "v"}))
	f.Add(uint8(1), frame(Response{Type: RespStdout, Data: []byte("out")}, Response{Type: RespStderr, Data: []byte("err")}, Response{Type: RespExit, ExitCode: 3}))
	f.Add(uint8(1), frame(Response{Type: "bogus"}))
	f.Add(uint8(2), frame(Response{Type: RespStatus, Status: &Status{Threads: []ThreadStatus{{N: 1}}, Git: &GitStatus{Branch: "main"}}}))
	f.Add(uint8(3), frame(Response{Type: RespThread, Thread: &ThreadStatus{N: 2, Agent: "claude"}}))
	f.Add(uint8(4), frame(Response{Type: RespError, Error: "no", Code: "thread_exited"}))
	f.Add(uint8(1), []byte{0, 0, 0, 5, '{', '"'})
	f.Add(uint8(2), []byte{0xff, 0xff, 0xff, 0xff})
	f.Add(uint8(3), []byte(`{"type":"thread","thread":null}`))

	f.Fuzz(func(t *testing.T, call uint8, reply []byte) {
		current.Store(&reply)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		c := &Client{Addr: ln.Addr().String(), Token: "tok"}
		switch call % 6 {
		case 0:
			c.Hello(ctx)
		case 1:
			c.Exec(ctx, Exec{Argv: []string{"true"}}, io.Discard, io.Discard)
		case 2:
			c.Status(ctx, StatusParams{Git: true})
		case 3:
			c.Thread(ctx, ThreadOp{Op: ThreadNew})
		case 4:
			c.Files(ctx, Files{Files: []File{{Path: "/x"}}})
		case 5:
			if conn, err := c.DialPort(ctx, 80); err == nil {
				conn.Close()
			}
		}
		if ctx.Err() != nil {
			t.Fatalf("call %d hung on reply %q", call%6, reply)
		}
	})
}

func FuzzReadLine(f *testing.F) {
	f.Add([]byte("OK 1\n"))
	f.Add(bytes.Repeat([]byte("a"), 300))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, data []byte) {
		r := bytes.NewReader(data)
		line, err := ReadLine(r)
		if err == nil && (len(line) >= 256 || bytes.IndexByte([]byte(line), '\n') >= 0) {
			t.Fatalf("bad line %q", line)
		}
		if consumed := len(data) - r.Len(); consumed > 256 {
			t.Fatalf("read %d bytes, past the 256-byte bound", consumed)
		}
	})
}
