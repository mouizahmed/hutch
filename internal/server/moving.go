package server

import (
	"context"
	"io"
	"sync"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A box that is moving is in s.moves, and its mover holds it (hold.go). A wake,
// a sleep or a removal cancels a move that hasn't begun restoring the box
// (HUTCH-324); a second move is refused.

type movingBox struct {
	to        string // the destination's name, once chosen
	cancel    context.CancelCauseFunc
	restoring bool  // past cancelling: the destination is being given the box
	stopped   error // what asked for the box meanwhile
	ended     bool
}

// unlist ends id's being listed as moving, and returns what asked for it
// meanwhile. Whatever asks from now on waits for the box itself.
func (s *Server) unlist(id string, m *movingBox) error {
	s.movesMu.Lock()
	defer s.movesMu.Unlock()
	m.ended = true
	if s.moves[id] == m {
		delete(s.moves, id)
	}
	return m.stopped
}

// startMove records id as moving and holds it, until done. ctx carries the
// hold; mctx also ends when the move is cancelled, which it may be while it
// still waits for the box.
func (s *Server) startMove(ctx context.Context, id string, out io.Writer) (hctx, mctx context.Context, m *movingBox, done func(), err error) {
	mctx, cancel := context.WithCancelCause(ctx)
	m = &movingBox{cancel: cancel}
	mine := s.held(ctx, id) != nil
	s.movesMu.Lock()
	other := s.moves[id]
	// A move listed while the caller holds the box is only waiting for it.
	if other != nil && !mine {
		to := other.to
		s.movesMu.Unlock()
		cancel(nil)
		if to != "" {
			to = " to " + to
		}
		return nil, nil, nil, nil, rpc.Errorf(rpc.Conflict, "%s is already moving%s: wait for that move", id, to)
	}
	s.moves[id] = m
	s.movesMu.Unlock()
	mctx, release, err := s.hold(mctx, id, holdOpen, "being moved", out)
	if err != nil {
		s.unlist(id, m)
		if cause := context.Cause(mctx); cause != nil {
			err = rpc.Errorf(rpc.Conflict, "move of %s cancelled: %w", id, cause)
		}
		cancel(nil)
		return nil, nil, nil, nil, err
	}
	hctx = ctx
	if h := s.held(mctx, id); h != nil {
		hctx = context.WithValue(ctx, heldKey(id), h)
	}
	return hctx, mctx, m, sync.OnceFunc(func() {
		s.unlist(id, m)
		s.movesMu.Lock()
		if other != nil && !other.ended {
			s.moves[id] = other
		}
		s.movesMu.Unlock()
		release()
		cancel(nil)
	}), nil
}

// abandonMove gives up a move whose restore on worker dest failed. The
// destination may have the box all the same (the answer was lost): its copy is
// removed over its connection as it is now, or, without one, the intent is kept
// for its next connection to settle.
func (s *Server) abandonMove(ctx context.Context, dest, box string, claimed *api.Store, gen int, cause error) {
	// Conflict: what the destination has under that name was there before.
	if rpc.KindOf(cause) != rpc.Conflict {
		// Given up before looking for a connection: one made after this sees it.
		s.live.Delete(moveID(claimed))
		w, err := s.worker(dest)
		if err != nil || !s.removeCopy(ctx, w, box) {
			return
		}
	}
	s.unclaim(ctx, claimed, gen)
}
