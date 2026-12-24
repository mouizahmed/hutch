//go:build linux

package worker

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// anyGuest stands in for whatever now answers at an address or socket. It takes
// every handshake, as a copy does its source's, and counts the requests sent to it.
func anyGuest(t *testing.T, network, addr string) (at string, requests *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	requests = new(atomic.Int32)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				guestproto.ReadLine(conn)
				io.WriteString(conn, "OK hutch-guest\n")
				var req guestproto.Request
				if wire.Read(conn, &req) == nil {
					requests.Add(1)
					wire.Write(conn, guestproto.Response{Type: guestproto.RespOK})
				}
			}()
		}
	}()
	return ln.Addr().String(), requests
}

// A request meant for one box never reaches another that has since taken its
// address or socket, whatever kind of request it is (HUTCH-344).
func TestLateRequestsAreRefused(t *testing.T) {
	requests := map[string]func(context.Context, *guestproto.Client) error{
		"hello": func(ctx context.Context, c *guestproto.Client) error { _, err := c.Hello(ctx); return err },
		"status": func(ctx context.Context, c *guestproto.Client) error {
			_, err := c.Status(ctx, guestproto.StatusParams{})
			return err
		},
		"thread": func(ctx context.Context, c *guestproto.Client) error {
			_, err := c.Thread(ctx, guestproto.ThreadOp{Op: guestproto.ThreadRm})
			return err
		},
		"files": func(ctx context.Context, c *guestproto.Client) error { return c.Files(ctx, guestproto.Files{}) },
		"exec": func(ctx context.Context, c *guestproto.Client) error {
			_, err := c.Exec(ctx, guestproto.Exec{Argv: []string{"true"}}, io.Discard, io.Discard)
			return err
		},
		"port": func(ctx context.Context, c *guestproto.Client) error {
			_, err := c.DialPort(ctx, 80)
			return err
		},
		"terminal": func(ctx context.Context, c *guestproto.Client) error { _, err := c.Dial(ctx); return err },
	}
	// What happened to box "a" between reading its record and reaching it. Its
	// slot is free for "b" only once its record is gone or says it has none.
	changes := map[string]struct {
		change func(t *testing.T, w *Worker, a Box)
		want   rpc.Kind
	}{
		"deleted, and another box given its slot": {func(t *testing.T, w *Worker, a Box) {
			os.RemoveAll(w.boxDir("a"))
			record(t, w, &Box{ID: "b", Slot: a.Slot, State: Running, Created: time.Now(), Started: 2})
		}, rpc.NotFound},
		"deleted, and its name used again": {func(t *testing.T, w *Worker, a Box) {
			a.Created, a.Started = a.Created.Add(time.Second), 2
			record(t, w, &a)
		}, rpc.NotFound},
		"put to sleep": {func(t *testing.T, w *Worker, a Box) {
			a.State, a.Slot = Asleep, 0
			record(t, w, &a)
		}, ""},
		"restarted": {func(t *testing.T, w *Worker, a Box) {
			a.Started = 2
			record(t, w, &a)
		}, rpc.Conflict},
	}
	for _, backend := range []string{"firecracker", "gvisor"} {
		for change, c := range changes {
			for name, request := range requests {
				t.Run(backend+"/"+change+"/"+name, func(t *testing.T) {
					w := &Worker{Root: t.TempDir()}
					a := Box{ID: "a", Slot: 1, State: Running, Created: time.Now(), Started: 1, Token: "t"}
					if backend == "gvisor" {
						a.GVisor = "1"
					}
					record(t, w, &a)
					client := w.guest(&a)
					var got *atomic.Int32
					if backend == "gvisor" {
						client.Addr, got = anyGuest(t, "tcp", "127.0.0.1:0")
					} else {
						client.UDSPath, got = anyGuest(t, "unix", filepath.Join(t.TempDir(), "v.sock"))
					}
					c.change(t, w, a)
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					err := request(ctx, client)
					if c.want == "" {
						var asleep NotRunningError
						if !errors.As(err, &asleep) {
							t.Errorf("answered %v, want that the box is asleep", err)
						}
					} else if rpc.KindOf(err) != c.want {
						t.Errorf("answered %v, want %s", err, c.want)
					}
					if n := got.Load(); n != 0 {
						t.Errorf("%d requests reached what has the address now", n)
					}
				})
			}
		}
	}
}

// A dialer that connects again stays with the box it first found.
func TestDialerKeepsToItsBox(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	a := Box{ID: "a", Slot: 1, State: Running, Created: time.Now(), Started: 1}
	record(t, w, &a)
	dial := w.DialGuest("a")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	dial(ctx) // nothing answers; the box is found
	a.Created = a.Created.Add(time.Second)
	record(t, w, &a)
	if _, err := dial(t.Context()); rpc.KindOf(err) != rpc.NotFound {
		t.Errorf("a box given the same name was dialed: %v", err)
	}
}

func record(t *testing.T, w *Worker, b *Box) {
	t.Helper()
	if err := os.MkdirAll(w.boxDir(b.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.save(b); err != nil {
		t.Fatal(err)
	}
}
