package agent

import (
	"context"
	"net"
	"sync"

	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// relayTerminal carries a terminal's frames between conn and hutch-guest, from
// first, the request that opens it. A save or a sleep ends the connection to the
// guest. A thread runs on in the box, so again (not nil) attaches to it anew and
// the screen is redrawn from its scrollback; a shell dies with its connection,
// and the caller is told why.
func relayTerminal(ctx context.Context, conn net.Conn, dial func(context.Context) (net.Conn, error), first guestproto.Request, again bool) error {
	g, err := dial(ctx)
	if err != nil {
		return err
	}
	var mu sync.Mutex // guards g and first, which input follows
	if err := wire.Write(g, first); err != nil {
		g.Close()
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		g.Close()
	}()
	go func() {
		for {
			var in guestproto.Input
			err := wire.Read(conn, &in)
			mu.Lock()
			if err != nil {
				cancel()
				g.Close()
				mu.Unlock()
				return
			}
			if first.Attach != nil && in.Type == guestproto.InputResize {
				a := *first.Attach
				a.Rows, a.Cols = in.Rows, in.Cols
				first.Attach = &a
			}
			wire.Write(g, in) // a lost connection shows on the output side
			mu.Unlock()
		}
	}()
	// The guest's "ok" is passed on once: a new attach's is not.
	answered, reattached := false, false
	for {
		var r guestproto.Response
		if err := wire.Read(g, &r); err != nil {
			if ctx.Err() != nil {
				return nil // the caller hung up
			}
			// The terminal ends with an exit or an error: this is neither.
			why := "the box was saved or stopped, which ended this terminal's connection; open it again"
			if answered && guestproto.Lost(g) {
				next, err := dial(ctx)
				if err == nil && again {
					mu.Lock()
					g.Close()
					g = next
					err = wire.Write(g, first)
					mu.Unlock()
					if err == nil {
						reattached = true
						continue
					}
				} else if err == nil {
					next.Close()
				}
				if rpc.KindOf(err) == rpc.NotFound {
					why = "the box was removed, which ended this terminal's connection"
				} else if again {
					why = "the box went to sleep, which ended this terminal's connection; attach again to wake it"
				}
			}
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespError, Error: why})
		}
		if reattached && r.Type == guestproto.RespOK {
			// Clear the screen: the scrollback comes again.
			reattached = false
			r = guestproto.Response{Type: guestproto.RespStdout, Data: []byte("\x1bc")}
		}
		answered = true
		if err := wire.Write(conn, r); err != nil {
			return nil
		}
		if r.Type == guestproto.RespExit || r.Type == guestproto.RespError {
			return nil
		}
	}
}
