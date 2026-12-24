package server

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// commandUnreachable is how long a command waits for a running box it can't
// reach before its caller is told.
const commandUnreachable = 5 * time.Minute

// exec runs p in its box, which is awake on w, with stdin as its input (nil for
// none). Every command the lead runs goes through here. It belongs to the box:
// it carries on through a save, a sleep or a restart of the box's machine, and
// ends when it exits or ctx is canceled.
func (s *Server) exec(ctx context.Context, w *workerConn, p api.ExecParams, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	e := guestproto.Exec{Argv: p.Argv, User: p.User, Dir: p.Dir, Env: p.Env, Timeout: p.Timeout}
	return guestproto.RunCommand(ctx, s.commandConn(w, p.ID), e, stdin, stdout, stderr)
}

// commandConn dials box's hutch-guest for one command: on w first, then on
// whichever machine has the box. It waits while the box is asleep, without
// waking it, and fails once the command can't be there any more.
func (s *Server) commandConn(w *workerConn, box string) func(context.Context) (net.Conn, error) {
	open := func(ctx context.Context, w *workerConn) (net.Conn, error) {
		return rpc.OpenStream(ctx, w.sess, api.BoxGuest, api.IDParams{ID: box})
	}
	first := true
	return func(ctx context.Context) (net.Conn, error) {
		if first {
			first = false
			return open(ctx, w)
		}
		since := time.Now()
		for {
			b, err := s.store.box(box)
			if err != nil {
				return nil, err
			}
			switch b.State {
			case api.BoxArchived, api.BoxFailed:
				return nil, rpc.Errorf(rpc.Conflict, "the command is gone: box %s is %s", box, b.State)
			case api.BoxAsleep:
				since = time.Now()
			default:
				if wk, err := s.worker(b.Worker); err == nil {
					if conn, err := open(ctx, wk); err == nil {
						return conn, nil
					}
				}
				if time.Since(since) > commandUnreachable {
					return nil, rpc.Errorf(rpc.Unavailable, "lost box %s: its machine can't be reached", box)
				}
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }
