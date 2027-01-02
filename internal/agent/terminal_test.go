//go:build linux

package agent

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

func TestRelayTerminalAcrossASave(t *testing.T) {
	for _, again := range []bool{false, true} {
		dir := t.TempDir()
		saved := filepath.Join(dir, "saved")
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for n := '1'; ; n++ {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				var req guestproto.Request
				if _, err := guestproto.ReadLine(conn); err != nil {
					return
				}
				io.WriteString(conn, "OK 1\n")
				if wire.Read(conn, &req) != nil {
					return
				}
				wire.Write(conn, guestproto.Response{Type: guestproto.RespOK})
				wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: []byte{byte(n)}})
			}
		}()
		c := &guestproto.Client{Addr: ln.Addr().String(), Token: "t", Saved: saved}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		host, caller := net.Pipe()
		done := make(chan error, 1)
		go func() {
			done <- relayTerminal(ctx, host, c.Dial, guestproto.Request{Type: guestproto.TypePTY}, again)
		}()
		caller.SetDeadline(time.Now().Add(10 * time.Second))
		read := func() guestproto.Response {
			t.Helper()
			var r guestproto.Response
			if err := wire.Read(caller, &r); err != nil {
				t.Fatal(err)
			}
			return r
		}
		if r := read(); r.Type != guestproto.RespOK {
			t.Fatal(r)
		}
		if r := read(); string(r.Data) != "1" {
			t.Fatal(r)
		}
		if err := os.WriteFile(saved, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if again {
			if r := read(); string(r.Data) != "\x1bc" {
				t.Fatalf("want the screen cleared, got %+v", r)
			}
			if r := read(); string(r.Data) != "2" {
				t.Fatalf("want the new connection's output, got %+v", r)
			}
			caller.Close()
		} else if r := read(); r.Type != guestproto.RespError || !strings.Contains(r.Error, "open it again") {
			t.Fatalf("want to be told, got %+v", r)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the relay didn't end")
		}
	}
}

func TestRelayTerminalOfARemovedBox(t *testing.T) {
	for _, again := range []bool{false, true} {
		saved := filepath.Join(t.TempDir(), "saved")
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
			var req guestproto.Request
			guestproto.ReadLine(conn)
			io.WriteString(conn, "OK 1\n")
			wire.Read(conn, &req)
			wire.Write(conn, guestproto.Response{Type: guestproto.RespOK})
			wire.Read(conn, &req)
		}()
		c := &guestproto.Client{Addr: ln.Addr().String(), Token: "t", Saved: saved}
		var removed atomic.Bool
		dial := func(ctx context.Context) (net.Conn, error) {
			if removed.Load() {
				return nil, rpc.Errorf(rpc.NotFound, "no box")
			}
			return c.Dial(ctx)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		host, caller := net.Pipe()
		go relayTerminal(ctx, host, dial, guestproto.Request{Type: guestproto.TypePTY}, again)
		caller.SetDeadline(time.Now().Add(10 * time.Second))
		var r guestproto.Response
		if err := wire.Read(caller, &r); err != nil || r.Type != guestproto.RespOK {
			t.Fatal(r, err)
		}
		removed.Store(true)
		if err := os.WriteFile(saved, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := wire.Read(caller, &r); err != nil || !strings.Contains(r.Error, "was removed") {
			t.Fatalf("again=%v: %+v, %v", again, r, err)
		}
	}
}

// A command whose caller hung up while its box was being reached is never
// delivered: the caller sends it again, and it would run twice (HUTCH-478).
func TestDialForACallerThatHungUp(t *testing.T) {
	for _, hungUp := range []bool{false, true} {
		a, b := net.Pipe()
		lead, err := yamux.Client(a, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer lead.Close()
		machine, err := yamux.Server(b, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer machine.Close()
		caller, err := lead.Open()
		if err != nil {
			t.Fatal(err)
		}
		conn, err := machine.Accept()
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(caller, "command")
		host, guest := net.Pipe()
		got := make(chan string, 1)
		go func() {
			b, _ := io.ReadAll(guest)
			got <- string(b)
		}()
		g, err := dialFor(t.Context(), conn, func(ctx context.Context) (net.Conn, error) {
			if hungUp {
				caller.Close()
				select {
				case <-ctx.Done():
				case <-time.After(5 * time.Second):
					t.Error("still dialing for a caller that hung up")
				}
			}
			return host, nil // the box answers all the same
		})
		want := ""
		if !hungUp {
			if err != nil {
				t.Fatal(err)
			}
			go rpc.Splice(conn, g)
			io.WriteString(caller, ", input")
			caller.Close()
			want = "command, input"
		} else if err == nil {
			t.Error("the box was reached for a caller that hung up")
			g.Close()
		}
		if s := <-got; s != want {
			t.Errorf("hung up %t: the guest got %q, want %q", hungUp, s, want)
		}
	}
}
