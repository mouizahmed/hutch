package server

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const commandUnreachable = 5 * time.Minute

// Every command the lead runs goes through here.
func (s *Server) exec(ctx context.Context, w *workerConn, p api.ExecParams, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	e := guestproto.Exec{Argv: p.Argv, User: p.User, Dir: p.Dir, Env: p.Env, Timeout: p.Timeout}
	return guestproto.RunCommand(ctx, s.commandConn(w, p.ID), e, stdin, held(stdout), held(stderr))
}

// heldOutputBytes is how much of a command's output hutchd keeps in memory: root
// in a box decides how much every command there writes.
const heldOutputBytes = 64 << 20

type heldWriter struct {
	w        io.Writer
	n, limit int
}

// held bounds w when it keeps in memory what is written to it.
func held(w io.Writer) io.Writer {
	switch w.(type) {
	case *bytes.Buffer, *strings.Builder:
		return &heldWriter{w: w, limit: heldOutputBytes}
	}
	return w
}

func (h *heldWriter) Write(p []byte) (int, error) {
	if len(p) > h.limit-h.n {
		return 0, rpc.Errorf(rpc.Invalid, "the command wrote more than %d MiB: write it to a file in the box instead", h.limit>>20)
	}
	h.n += len(p)
	return h.w.Write(p)
}

// It waits while the box is asleep, without waking it.
func (s *Server) commandConn(w *workerConn, box string) func(context.Context) (net.Conn, error) {
	// The box the command is for: a later one given its name has another Created,
	// while a move keeps it.
	meant, meantErr := s.store.box(box)
	open := func(ctx context.Context, w *workerConn) (net.Conn, error) {
		if meantErr != nil {
			return nil, meantErr
		}
		conn, err := rpc.OpenStream(ctx, w.sess, api.BoxGuest, api.IDParams{ID: box})
		if err != nil {
			return nil, err
		}
		// The machine found the box by its name. A name is free for another box
		// only once this record is gone, so one still here means it found ours.
		if now, err := s.store.box(box); err != nil || !now.Created.Equal(meant.Created) {
			conn.Close()
			return nil, rpc.Errorf(rpc.NotFound, "the command is gone: box %s was removed", box)
		}
		return conn, nil
	}
	first := true
	return func(ctx context.Context) (net.Conn, error) {
		if first {
			first = false
			if kind, _ := s.kindOf(box); kind == holdOpen || s.held(ctx, box) != nil {
				conn, err := open(ctx, w)
				// A sleep or a removal that began meanwhile is why it failed.
				if kind, _ := s.kindOf(box); err == nil || kind == holdOpen || s.held(ctx, box) != nil {
					return conn, err
				}
			}
		}
		since := time.Now()
		for {
			kind, _ := s.kindOf(box)
			if s.held(ctx, box) != nil {
				kind = holdOpen
			}
			b, err := s.store.box(box)
			if kind == holdRemove || rpc.KindOf(err) == rpc.NotFound {
				return nil, rpc.Errorf(rpc.NotFound, "the command is gone: box %s was deleted", box)
			}
			if err != nil {
				return nil, err
			}
			if !b.Created.Equal(meant.Created) {
				return nil, rpc.Errorf(rpc.NotFound, "the command is gone: box %s was removed", box)
			}
			switch {
			case b.State == api.BoxArchived || b.State == api.BoxFailed:
				return nil, rpc.Errorf(rpc.Conflict, "the command is gone: box %s is %s", box, b.State)
			case b.State == api.BoxAsleep && ctx.Value(unwaking(box)) != nil:
				return nil, rpc.Errorf(rpc.Conflict, "%s was put to sleep meanwhile: try again", box)
			// Its machine put it to sleep for want of memory, and everyone else waits
			// for whoever has the box.
			case b.State == api.BoxAsleep && s.held(ctx, box) != nil:
				if _, err := s.awake(ctx, box); err != nil {
					return nil, err
				}
				since = time.Now()
				continue
			// Waited for as a sleeping box is: there is nothing to connect to.
			case b.State == api.BoxAsleep || kind != holdOpen:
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
