//go:build linux

package worker

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/wire"
)

// portGuestStandIn answers one port dial over TCP as hutch-guest does and hands
// the connection over, calling at between the steps of opening it.
func portGuestStandIn(t *testing.T, at func()) (addr string, opened <-chan *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ch := make(chan *net.TCPConn, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		t.Cleanup(func() { conn.Close() })
		guestproto.ReadLine(conn)
		at()
		io.WriteString(conn, "OK hutch-guest\n")
		var req guestproto.Request
		if wire.Read(conn, &req) != nil {
			return
		}
		at()
		wire.Write(conn, guestproto.Response{Type: guestproto.RespOK})
		ch <- conn.(*net.TCPConn)
	}()
	return ln.Addr().String(), ch
}

// A save leaves a connection to a box's port open, wherever it lands, and no
// byte is lost or repeated; a stop closes it at once (HUTCH-341).
func TestPortConnectionsLiveThroughASave(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	if err := os.MkdirAll(w.boxDir("b"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A watcher that took the save for an end would have closed by now.
	save := func() {
		w.saved("b")
		time.Sleep(250 * time.Millisecond)
	}
	open := func(t *testing.T) (host net.Conn, box *net.TCPConn) {
		t.Helper()
		addr, opened := portGuestStandIn(t, save)
		b := &Box{ID: "b", Slot: 1, Token: "t", State: Running}
		if err := w.save(b); err != nil {
			t.Fatal(err)
		}
		c := w.portGuest(b)
		c.Addr = addr
		host, err := c.DialPort(t.Context(), 80)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { host.Close() })
		box = <-opened
		host.SetDeadline(time.Now().Add(30 * time.Second))
		box.SetDeadline(time.Now().Add(30 * time.Second))
		return host, box
	}
	data := bytes.Repeat([]byte("0123456789abcdef"), 1<<19)
	// send writes data from one end and saves part way through; the other end
	// must get exactly it.
	send := func(t *testing.T, from, to net.Conn) {
		t.Helper()
		go func() {
			from.Write(data[:len(data)/2])
			save()
			from.Write(data[len(data)/2:])
		}()
		got := make([]byte, len(data))
		if _, err := io.ReadFull(to, got); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("across a save: %v, same bytes %v", err, bytes.Equal(got, data))
		}
	}

	t.Run("opening, idle and mid-transfer", func(t *testing.T) {
		host, box := open(t)
		save()
		send(t, host, box)
		send(t, box, host)
	})
	t.Run("half-closed and closing", func(t *testing.T) {
		host, box := open(t)
		if err := box.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		save()
		if n, err := host.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("host read %d, %v after the box closed its side", n, err)
		}
		send(t, host, box)
		host.Close()
		save()
		if rest, err := io.ReadAll(box); err != nil || len(rest) != 0 {
			t.Fatalf("box read %d bytes, %v at the close", len(rest), err)
		}
	})
	t.Run("stop", func(t *testing.T) {
		host, _ := open(t)
		start := time.Now()
		w.rewrite("b", w.stoppedPath("b"))
		if _, err := host.Read(make([]byte, 1)); err == nil {
			t.Fatal("a connection survived a stop")
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("closed %s after the stop", d)
		}
	})
}

// Deleting a box ends the connections to it, one never saved or stopped before
// included: its folder is gone before they look.
func TestDeleteEndsConnections(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	if err := os.MkdirAll(w.boxDir("b"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := &Box{ID: "b", Token: "t"}
	// Its start; no guest answers here.
	if err := w.guestRestore(t.Context(), b, time.Millisecond); err == nil {
		t.Fatal("a guest answered")
	}
	b.State = Running
	if err := w.save(b); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*guestproto.Client{"port": w.portGuest(b), "guest": w.guest(b)} {
		addr, _ := portGuestStandIn(t, func() {})
		c.Addr = addr
		conn, err := c.DialPort(t.Context(), 80)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		defer func() {
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("%s: still open after the box was deleted: %v", name, err)
			}
		}()
	}
	if err := w.Remove("b"); err != nil {
		t.Fatal(err)
	}
}
