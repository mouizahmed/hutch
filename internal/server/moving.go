package server

import (
	"context"
	"io"
	"log"
	"slices"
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

// abandonClaim gives up a claim whose restore on worker dest failed. The
// destination may have the box all the same (the answer was lost): its copy is
// removed over its connection as it is now, or, without one, the claim is kept
// for its next connection to settle.
func (s *Server) abandonClaim(ctx context.Context, dest, box string, claimed *api.Store, gen int, cause error) {
	// Conflict: what the destination has under that name was there before.
	if rpc.KindOf(cause) != rpc.Conflict {
		// Given up before looking for a connection: one made after this sees it.
		s.claiming.Delete(claimRow{prefix: claimed.Prefix, owner: claimed.Owner}.key())
		w, err := s.worker(dest)
		if err != nil || !s.removeCopy(ctx, w, box) {
			return
		}
	}
	s.unclaim(ctx, claimed, gen)
}

// settleCopy deals with w's copy of b when a move left it there, and reports
// whether it is left out of what w has:
//   - the destination's copy of a move still running is the move's to decide;
//   - a move that stopped before it was recorded is cancelled: the destination's
//     copy goes and the box stays on its source. With the source lost, the
//     destination's copy is the box, and the source's goes if it comes back;
//   - the source's copy of a move that was recorded goes.
func (s *Server) settleCopy(ctx context.Context, w *workerConn, b api.Box) bool {
	claims, err := s.store.claims("")
	if err != nil {
		log.Printf("claims: %v", err)
		return false
	}
	i := slices.IndexFunc(claims, func(c claimRow) bool { return c.box == b.ID && c.worker == w.id && c.owner == b.Owner })
	known, err := s.store.box(b.ID)
	if i >= 0 && (err != nil || known.Worker != w.id) { // else its restore is recorded: it's the box
		if _, live := s.claiming.Load(claims[i].key()); live {
			return true
		}
	}
	if !b.State.Sleeping() {
		return false
	}
	if (err != nil || known.Worker != w.id) && s.store.movedCopy(b.ID, w.id, b.Owner, b.Generation) {
		if !s.removeCopy(ctx, w, b.ID) {
			return false
		}
		if err := s.store.dropMovedCopy(b.ID, b.Owner, b.Generation); err != nil {
			log.Printf("moves: %v", err)
		}
		return true
	}
	if i < 0 || err != nil || known.Worker == w.id || known.Owner == b.Owner || claims[i].gen != b.Generation {
		return false
	}
	if lost, err := s.workerLost(known.Worker); err == nil && lost {
		if err := s.store.putMovedCopy(b.ID, known.Worker, known.Owner, b.Generation); err != nil {
			log.Printf("moves: %v", err)
		}
		return false
	}
	// A copy that can't be removed keeps its claim, so it's tried again.
	if s.removeCopy(ctx, w, b.ID) {
		s.unclaim(ctx, &api.Store{Prefix: claims[i].prefix, Owner: claims[i].owner}, claims[i].gen)
	}
	return true
}

// removeCopy removes a copy of box that a move left on w. The worker does it
// once any restore of the box there has ended.
func (s *Server) removeCopy(ctx context.Context, w *workerConn, box string) bool {
	if err := rpc.Call(ctx, w.sess, api.BoxRm, api.IDParams{ID: box}, nil); err != nil {
		log.Printf("worker %s: remove the copy of %s a move left: %v", w.id, box, err)
		return false
	}
	log.Printf("worker %s: removed the copy of %s a move left", w.id, box)
	return true
}
