package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A box has one holder at a time (HUTCH-346): whatever changes it, or needs it
// to stay as it is, holds it first. Copies share it. Reads never take it.
//
// Lock order: environmentEdit and templateRemoval, then a box's hold, then
// networks and templateNumber for it, then s.mu, s.movesMu and s.holdsMu, which
// are held for no I/O. An environment's delete waits for the work in it before it
// takes any. defaultMu starts a default template's build; nobody who
// holds a box takes it. One exception: a --work-from copy takes templateRemoval
// while it holds its source, a work box, which nothing holding templateRemoval
// ever waits for. Nobody waits for a box while holding another, but for a delete
// of several, in the order of their names: a create takes its new box only if
// nobody has it. What a holder calls gets the holder's
// context, so taking the box again costs nothing.

// holdKind says what using a box does while it is held.
type holdKind int

const (
	holdOpen    holdKind = iota // goes on as before
	holdSleep                   // is being put to sleep: who won't wake it is told it sleeps
	holdRestart                 // is stopped and started again: waits
	holdRemove                  // is being deleted: waits
)

// Why what a holder is doing is called off.
var (
	errWoken   = errors.New("it was woken")
	errSlept   = errors.New("it was put to sleep")
	errRemoved = errors.New("it is being removed")
	errForced  = fmt.Errorf("%w by force", errRemoved)
)

type boxHold struct {
	refs, readers, writers int            // writers are those waiting to own it
	forced                 int            // forced deletes waiting: nobody waits for a machine
	machineWaits           []*machineWait // what a forced delete ends
	owner                  *holding
	doing                  string
	changed                chan struct{} // closed and replaced when anything above changes
}

// machineWait is a wait for a held box's machine, of its owner or, when that is
// nil, of a copy of it.
type machineWait struct {
	owner  *holding
	cancel context.CancelCauseFunc
}

type holding struct {
	id      string
	kind    holdKind
	calloff []calloff
	// creating: a create of a box someone works in; removed: a delete has asked
	// for the box, which calls such a create off.
	creating, removed bool
}

// calloff ends the part of a holder's work that others needn't wait out: a
// create's setup, for a delete, or a wait for room, for a sleep too.
type calloff struct {
	cancel context.CancelCauseFunc
	create bool
}

type heldKey string

// unwaking marks the context of what a wake of a box would wait for: a copy of
// it, and whatever writes its logins, which a wake does too. If its machine puts
// the box to sleep, their commands fail, as nothing could wake it.
type unwaking string

func withoutWake(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, unwaking(id), true)
}

// held is the hold on id that ctx carries, if it still is one.
func (s *Server) held(ctx context.Context, id string) *holding {
	h, _ := ctx.Value(heldKey(id)).(*holding)
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	if e := s.holds[id]; h == nil || e == nil || e.owner != h {
		return nil
	}
	return h
}

func (e *boxHold) notify() {
	close(e.changed)
	e.changed = make(chan struct{})
}

// entry is id's, with one more reference. s.holdsMu is held.
func (s *Server) entry(id string) *boxHold {
	e := s.holds[id]
	if e == nil {
		e = &boxHold{changed: make(chan struct{})}
		s.holds[id] = e
	}
	e.refs++
	return e
}

// drop gives up a reference to id's entry. s.holdsMu is held.
func (s *Server) drop(id string, e *boxHold) {
	e.notify()
	if e.refs--; e.refs == 0 {
		delete(s.holds, id)
	}
}

// take waits until box id can be held, or shared when h is nil, telling out and
// the operation running what it waits for. It gives up when ctx ends.
func (s *Server) take(ctx context.Context, id string, h *holding, doing string, out io.Writer) (release func(), err error) {
	s.holdsMu.Lock()
	e := s.entry(id)
	if h != nil {
		e.writers++
	}
	told := false
	for e.owner != nil || h == nil && e.writers > 0 || h != nil && e.readers > 0 {
		changed, busy := e.changed, e.doing
		s.holdsMu.Unlock()
		if !told {
			told = true
			s.tellWaiting(ctx, id, busy, out)
		}
		select {
		case <-changed:
			s.holdsMu.Lock()
		case <-ctx.Done():
			s.holdsMu.Lock()
			if h != nil {
				e.writers--
			}
			s.drop(id, e)
			s.holdsMu.Unlock()
			return nil, ctx.Err()
		}
	}
	e.doing = doing
	if h != nil {
		e.writers--
		e.owner = h
	} else {
		e.readers++
	}
	s.holdsMu.Unlock()
	if told {
		s.setWaiting(ctx, "")
	}
	return s.releaser(id, e, h), nil
}

func (s *Server) releaser(id string, e *boxHold, h *holding) func() {
	return sync.OnceFunc(func() {
		s.holdsMu.Lock()
		defer s.holdsMu.Unlock()
		if h != nil {
			e.owner = nil
		} else {
			e.readers--
		}
		s.drop(id, e)
	})
}

func (s *Server) tellWaiting(ctx context.Context, id, busy string, out io.Writer) {
	msg := fmt.Sprintf("%s is %s: waiting until that's done", id, busy)
	s.movesMu.Lock()
	if m := s.moves[id]; m != nil && m.restoring {
		msg = fmt.Sprintf("%s is moving to %s: waiting until it's there", id, m.to)
	}
	s.movesMu.Unlock()
	if out != nil {
		fmt.Fprintln(out, msg)
	}
	s.setWaiting(ctx, msg)
}

// hold makes the caller box id's holder until release. The context returned
// carries the hold.
func (s *Server) hold(ctx context.Context, id string, kind holdKind, doing string, out io.Writer) (context.Context, func(), error) {
	if s.held(ctx, id) != nil {
		return ctx, func() {}, nil
	}
	h := &holding{id: id, kind: kind}
	release, err := s.take(ctx, id, h, doing, out)
	if err != nil {
		return ctx, func() {}, err
	}
	return context.WithValue(ctx, heldKey(id), h), release, nil
}

// share holds box id for a copy of it, along with any other copies.
func (s *Server) share(ctx context.Context, id string, out io.Writer) (context.Context, func(), error) {
	if s.held(ctx, id) != nil {
		return ctx, func() {}, nil
	}
	release, err := s.take(ctx, id, nil, "being copied", out)
	return withoutWake(ctx, id), release, err
}

// markCreating says that ctx, which holds box id, is creating it.
func (s *Server) markCreating(ctx context.Context, id string) {
	if h := s.held(ctx, id); h != nil {
		s.holdsMu.Lock()
		defer s.holdsMu.Unlock()
		h.creating = true
	}
}

// tryHold is hold for a box nobody has or waits for; else busy says what is
// being done to it.
func (s *Server) tryHold(ctx context.Context, id string, kind holdKind, doing string) (_ context.Context, release func(), busy string) {
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	if e := s.holds[id]; e != nil {
		return ctx, func() {}, e.doing
	}
	h := &holding{id: id, kind: kind}
	e := s.entry(id)
	e.owner, e.doing = h, doing
	return context.WithValue(ctx, heldKey(id), h), s.releaser(id, e, h), ""
}

// holdBox is hold for what a sleep, a wake or a removal does: it calls off what
// the holder, or a move, can still leave undone.
func (s *Server) holdBox(ctx context.Context, id string, why error, kind holdKind, doing string, out io.Writer) (context.Context, func(), error) {
	if s.held(ctx, id) != nil {
		return ctx, func() {}, nil
	}
	s.movesMu.Lock()
	if m := s.moves[id]; m != nil {
		m.stopped = why
		if !m.restoring {
			m.cancel(why)
		}
	}
	s.movesMu.Unlock()
	removal, slept, forced := errors.Is(why, errRemoved), errors.Is(why, errSlept), errors.Is(why, errForced)
	s.holdsMu.Lock()
	if forced {
		e := s.entry(id)
		e.doing = cmp.Or(e.doing, doing)
		e.forced++
		for _, m := range e.machineWaits {
			m.cancel(why)
		}
		defer func() {
			s.holdsMu.Lock()
			defer s.holdsMu.Unlock()
			e.forced--
			s.drop(id, e)
		}()
	}
	if e := s.holds[id]; e != nil && e.owner != nil {
		h := e.owner
		h.removed = h.removed || removal
		for _, c := range h.calloff {
			if removal || slept && !c.create {
				c.cancel(why)
			}
		}
		if h.creating && removal {
			// The create is over now, so the delete must happen.
			ctx = context.WithoutCancel(ctx)
		}
	}
	s.holdsMu.Unlock()
	return s.hold(ctx, id, kind, doing, out)
}

// callable returns a context that ends when the holder of id, which ctx is, is
// called off; done ends that.
func (s *Server) callable(ctx context.Context, id string, create bool) (_ context.Context, done func()) {
	h := s.held(ctx, id)
	if h == nil {
		return ctx, func() {}
	}
	cctx, cancel := context.WithCancelCause(ctx)
	s.holdsMu.Lock()
	h.calloff = append(h.calloff, calloff{cancel: cancel, create: create})
	if create && h.removed {
		cancel(errRemoved)
	}
	s.holdsMu.Unlock()
	return cctx, func() { cancel(nil) }
}

// overtakable returns a context that a forced delete of box id ends, for what
// is waited for from the box's machine while the box is held.
func (s *Server) overtakable(ctx context.Context, id string) (_ context.Context, done func()) {
	h := s.held(ctx, id)
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	e := s.holds[id]
	if e == nil {
		return ctx, func() {}
	}
	cctx, cancel := context.WithCancelCause(ctx)
	m := &machineWait{h, cancel}
	e.machineWaits = append(e.machineWaits, m)
	if e.forced > 0 {
		cancel(errForced)
	}
	return cctx, func() {
		cancel(nil)
		s.holdsMu.Lock()
		defer s.holdsMu.Unlock()
		e.machineWaits = slices.DeleteFunc(e.machineWaits, func(o *machineWait) bool { return o == m })
	}
}

// commit ends the waits of id's holder that could be called off: what follows is
// done to the end.
func (s *Server) commit(ctx context.Context, id string) error {
	if h := s.held(ctx, id); h != nil {
		s.holdsMu.Lock()
		h.calloff = slices.DeleteFunc(h.calloff, func(c calloff) bool { return !c.create })
		if e := s.holds[id]; e != nil {
			e.machineWaits = slices.DeleteFunc(e.machineWaits, func(m *machineWait) bool { return m.owner == h })
		}
		s.holdsMu.Unlock()
	}
	return context.Cause(ctx)
}

// setKind changes what using a held box does, until restore.
func (s *Server) setKind(ctx context.Context, id string, kind holdKind) (restore func()) {
	h := s.held(ctx, id)
	if h == nil {
		return func() {}
	}
	set := func(kind holdKind) (was holdKind) {
		s.holdsMu.Lock()
		defer s.holdsMu.Unlock()
		was, h.kind = h.kind, kind
		if e := s.holds[id]; e != nil {
			e.notify()
		}
		return was
	}
	was := set(kind)
	return func() { set(was) }
}

// kindOf is what using box id does right now.
func (s *Server) kindOf(id string) (holdKind, <-chan struct{}) {
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	if e := s.holds[id]; e != nil && e.owner != nil {
		return e.owner.kind, e.changed
	}
	return holdOpen, nil
}

// settled waits until box id isn't being stopped, unless ctx holds it.
func (s *Server) settled(ctx context.Context, id string, out io.Writer) error {
	if s.held(ctx, id) != nil {
		return nil
	}
	told := false
	for {
		kind, changed := s.kindOf(id)
		if kind == holdOpen {
			if told {
				s.setWaiting(ctx, "")
			}
			return nil
		}
		if !told {
			told = true
			s.holdsMu.Lock()
			busy := "busy"
			if e := s.holds[id]; e != nil {
				busy = e.doing
			}
			s.holdsMu.Unlock()
			s.tellWaiting(ctx, id, busy, out)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// A box is being created until its setup, and its on-create.sh, have ended
// (api.Box.Creating). Until then only a delete changes it, and until its setup
// has ended nothing uses it.

func stillCreating(id string) error {
	return rpc.Errorf(rpc.Conflict, "%s is still being created", id)
}

// refuseCreating refuses to change a box that is being created, unless ctx is
// its creator's. The record says so across a restart; the hold, before there is
// a record.
func (s *Server) refuseCreating(ctx context.Context, id string) error {
	if s.held(ctx, id) != nil {
		return nil
	}
	s.holdsMu.Lock()
	e := s.holds[id]
	creating := e != nil && e.owner != nil && e.owner.creating
	s.holdsMu.Unlock()
	if b, err := s.store.box(id); creating || err == nil && b.Creating != "" {
		return stillCreating(id)
	}
	return nil
}

// usable refuses to use b while Hutch sets it up.
func (s *Server) usable(ctx context.Context, b api.Box) error {
	if b.Creating == api.CreatingSetup && s.held(ctx, b.ID) == nil {
		return stillCreating(b.ID)
	}
	return nil
}
