package guestproto

import (
	"context"
	"io"
	"net"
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
		// Wait past the caller's dial deadline before echoing.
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

	// Wait until the dial context's deadline has expired.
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
