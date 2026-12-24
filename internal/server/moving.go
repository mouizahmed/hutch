package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A box that is moving is in s.moves, and s.moving holds it. What else would
// take it somewhere or away comes through here (HUTCH-324): a wake, a sleep or
// a removal cancels a move that hasn't begun restoring it and waits for one
// that has; a resize, a copy or a drain waits; a second move is refused.

// Why a move is cancelled, or the box it moved is left asleep.
var (
	errWoken   = errors.New("it was woken")
	errSlept   = errors.New("it was put to sleep")
	errRemoved = errors.New("it is being removed")
)

type movingBox struct {
	to        string // the destination's name, once chosen
	cancel    context.CancelCauseFunc
	restoring bool  // past cancelling: the destination is being given the box
	stopped   error // what asked for the box meanwhile
}

// unlist ends id's being listed as moving, and returns what asked for it
// meanwhile. Whatever asks from now on waits for the box itself.
func (s *Server) unlist(id string, m *movingBox) error {
	s.movesMu.Lock()
	defer s.movesMu.Unlock()
	if s.moves[id] == m {
		delete(s.moves, id)
	}
	return m.stopped
}

// startMove records id as moving and holds it, until done. The returned context
// ends when the move is cancelled.
func (s *Server) startMove(ctx context.Context, id string) (context.Context, *movingBox, func(), error) {
	mctx, cancel := context.WithCancelCause(ctx)
	m := &movingBox{cancel: cancel}
	s.movesMu.Lock()
	if other := s.moves[id]; other != nil {
		to := other.to
		s.movesMu.Unlock()
		cancel(nil)
		if to != "" {
			to = " to " + to
		}
		return nil, nil, nil, rpc.Errorf(rpc.Conflict, "%s is already moving%s: wait for that move", id, to)
	}
	s.moves[id] = m
	s.movesMu.Unlock()
	unlock := s.moving.lock(id)
	held := true
	return mctx, m, func() {
		if !held {
			return
		}
		held = false
		s.unlist(id, m)
		unlock()
		cancel(nil)
	}, nil
}

// holdBox takes id from a move, if one has it, and holds it until unlock. It
// reports whether there was one.
func (s *Server) holdBox(id string, why error) (unlock func(), moved bool) {
	s.movesMu.Lock()
	m := s.moves[id]
	if m != nil {
		m.stopped = why
		if !m.restoring {
			m.cancel(why)
		}
	}
	s.movesMu.Unlock()
	return s.moving.lock(id), m != nil
}

// tellMoving says why a command on id is about to wait, when it is.
func (s *Server) tellMoving(id string, out io.Writer) {
	s.movesMu.Lock()
	m := s.moves[id]
	var msg string
	if m != nil && m.restoring {
		msg = fmt.Sprintf("%s is moving to %s: waiting until it's there\n", id, m.to)
	}
	s.movesMu.Unlock()
	if msg != "" {
		io.WriteString(out, msg)
	}
}

// waitMove waits for a move of id to end, and holds it until unlock.
func (s *Server) waitMove(id string, out io.Writer) (unlock func()) {
	s.movesMu.Lock()
	m := s.moves[id]
	var to string
	if m != nil {
		to = m.to
	}
	s.movesMu.Unlock()
	if m != nil {
		fmt.Fprintf(out, "%s is moving to %s: waiting until it's there\n", id, to)
	}
	return s.moving.lock(id)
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
