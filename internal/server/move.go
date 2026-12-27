package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/link"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (s *Server) boxMove(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.MoveParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	if b, err := s.store.box(p.ID); err == nil && b.Kind == api.BoxSnapshot {
		return nil, notVersion(b)
	}
	stdout, stderr := out.Writers()
	return s.move(ctx, p.ID, moveOpts{to: p.To, mode: moveQueued}, stdout, stderr)
}

// moveOpts: to is the machine to move to, else the scheduler's choice.
type moveOpts struct {
	to   string
	mode moveMode
}

// moveMode says what a move does when no machine has room, and whether the box
// is awake afterwards. A box that was awake is always awake again.
type moveMode int

const (
	// moveNow fails when no machine has room; the box stays where it is.
	moveNow moveMode = iota
	// moveQueued waits until a machine has room.
	moveQueued
	// moveQueuedWake waits for room, and the box is awake afterwards even if
	// it was asleep.
	moveQueuedWake
	// moveForWake is for a wake that waits: only a machine of the box's class
	// with room to run it will do, and the caller wakes it.
	moveForWake
)

// move puts a box on another worker through the bucket: warm (processes and all)
// on a worker of its machine class, else cold (its disk, booted; agents' threads
// come back exited). A box that was awake is awake again afterwards.
func (s *Server) move(ctx context.Context, id string, o moveOpts, stdout, stderr io.Writer) (api.MoveResult, error) {
	var r api.MoveResult
	if err := s.refuseCreating(ctx, id); err != nil {
		return r, err
	}
	ctx, mctx, m, done, err := s.startMove(ctx, id, stderr)
	if err != nil {
		return r, err
	}
	defer done()
	b, err := s.store.box(id)
	if err != nil {
		return r, err
	}
	if !b.Kind.Yours() {
		return r, fmt.Errorf("%s is a template box; it isn't moved", id)
	}
	store, err := s.storeOf(b)
	if err != nil {
		return r, err
	}
	src, err := s.worker(b.Worker)
	if err != nil {
		return r, err
	}
	// A queued move waits for room, which no machine but this one will ever have.
	if o.mode == moveQueued && o.to == "" {
		ws, err := s.store.workers()
		if err != nil {
			return r, err
		}
		if !slices.ContainsFunc(ws, func(w api.Worker) bool { return !w.Gone && w.ID != src.id }) {
			return r, rpc.Errorf(rpc.Invalid, "there is no other machine to move %s to: add one with hutch machine add <ssh-host>", id)
		}
	}
	if o.to == src.id || o.to == src.info.Name {
		return r, fmt.Errorf("%s is already on %s", id, src.info.Name)
	}
	awake := b.State == api.BoxRunning
	n := need{memMiB: b.MemMiB, vcpus: b.VCPUs, class: b.Class, avoid: src.id, asleep: !awake && o.mode != moveQueuedWake && o.mode != moveForWake, strict: o.mode == moveForWake}
	var w *workerConn
	var release func()
	// Until the restore begins, whatever asks for the box cancels the move.
	cancelled := func(err error) error {
		if cause := context.Cause(mctx); cause != nil {
			return rpc.Errorf(rpc.Conflict, "move of %s cancelled: %w; it is still on %s", id, cause, src.info.Name)
		}
		return err
	}
	if o.mode == moveQueued || o.mode == moveQueuedWake {
		w, release, err = s.placeWait(mctx, n, o.to, id, stderr)
	} else {
		w, release, err = s.place(n, o.to)
	}
	if err != nil {
		return r, cancelled(err)
	}
	defer func() { release() }()
	s.movesMu.Lock()
	m.to = w.info.Name
	s.movesMu.Unlock()
	if mctx.Err() != nil {
		return r, cancelled(nil)
	}
	if awake {
		defer s.setKind(ctx, id, holdRestart)()
		fmt.Fprintf(stdout, "Saving %s...\n", id)
		if b, err = s.callForBox(context.WithoutCancel(ctx), src, api.BoxSleep, api.IDParams{ID: id}); err != nil {
			return r, err
		}
	}
	fmt.Fprintf(stdout, "Waiting for save %d to reach the bucket...\n", b.Generation)
	if err := s.waitStored(mctx, id, store, b.Generation, 30*time.Minute); err != nil {
		return r, cancelled(err)
	}
	s.hostEnvironment(mctx, w, store.Environment)
	claimed, err := s.claim(mctx, id, store, store.Owner, b.Generation, w.id)
	if err != nil {
		return r, cancelled(err)
	}
	s.movesMu.Lock()
	m.restoring = mctx.Err() == nil
	restoring := m.restoring
	s.movesMu.Unlock()
	// From here the move runs to its end, whoever gives up on it.
	ctx = context.WithoutCancel(ctx)
	if !restoring {
		s.abandonMove(ctx, claimed)
		return r, cancelled(nil)
	}
	fmt.Fprintf(stdout, "Restoring on %s...\n", w.info.Name)
	nb, err := s.restoreClaimed(ctx, w, id, claimed, b.Generation)
	if err != nil {
		return r, fmt.Errorf("restore on %s: %w (the box is still on %s)", w.info.Name, err, src.info.Name)
	}
	if err := s.clearName(ctx, src, id); err != nil {
		fmt.Fprintf(stderr, "warning: %v\n", err)
	}
	r = api.MoveResult{From: src.info.Name, To: w.info.Name, Kind: "warm"}
	if nb.State == api.BoxArchived {
		r.Kind = "cold"
	}
	s.store.event(id, "moved", fmt.Sprintf("%s move from %s to %s", r.Kind, r.From, r.To))
	stopped := s.unlist(id, m)
	if (awake || o.mode == moveQueuedWake) && !errors.Is(stopped, errSlept) && !errors.Is(stopped, errRemoved) {
		release()
		release = func() {}
		// A sleep or a removal calls off the wait for room to wake it.
		wctx, woken := s.callable(ctx, id, false)
		defer woken()
		// The wake sends the box's network policy first.
		if _, err := s.awake(wctx, id); err != nil {
			if cause := context.Cause(wctx); errors.Is(cause, errSlept) || errors.Is(cause, errRemoved) {
				return r, nil
			}
			return r, fmt.Errorf("moved, but waking failed: %w", err)
		}
		return r, nil
	}
	// The restored copy has the policy it was saved with.
	if err := s.syncNetwork(ctx, w, id); err != nil {
		return r, fmt.Errorf("moved, but %w", err)
	}
	return r, nil
}

// stored reports whether the bucket has box id's generation gen. Its machine has
// to say it uploaded it: a machine put back to an earlier state, or that lost its
// last saves in a power cut, uses the numbers of backups the bucket has again.
func (s *Server) stored(ctx context.Context, id string, store *api.Store, gen int) bool {
	b, err := s.store.box(id)
	if err != nil || b.Uploaded < gen {
		return false
	}
	have, err := s.storedGeneration(ctx, store)
	return err == nil && have >= gen
}

// waitStored waits until the bucket has box id's generation gen.
func (s *Server) waitStored(ctx context.Context, id string, store *api.Store, gen int, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		if s.stored(ctx, id, store, gen) {
			return nil
		}
		b, err := s.store.box(id)
		if err != nil {
			return err
		}
		if lost, err := s.workerLost(b.Worker); err == nil && lost || b.Generation < gen {
			return fmt.Errorf("save %d of %s was lost before it reached the bucket: try again", gen, id)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("save %d didn't reach the bucket within %s", gen, timeout)
		case <-time.After(3 * time.Second):
		}
	}
}

// workerRm forgets a worker and revokes its link certificate. A connected one is
// drained first: each box moves to another machine (warm within its class, cold
// across), and one that can't stops the drain where it is. A lost one (the CLI
// fenced it first, or you said it's down) has its boxes come back elsewhere from
// the bucket.
func (s *Server) workerRm(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.MachineRmParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	local := s.local
	s.mu.Unlock()
	if p.ID == local {
		return nil, errors.New("that's the lead's own machine: it can't be removed")
	}
	ws, err := s.store.workers()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(ws, func(w api.Worker) bool { return w.ID == p.ID && !w.Gone })
	if i < 0 {
		return nil, fmt.Errorf("no worker %s", p.ID)
	}
	w := ws[i]
	_, err = s.worker(w.ID)
	switch online := err == nil; {
	case online && p.Lost:
		return nil, fmt.Errorf("%s is connected, so it isn't lost: hutch machine rm %s moves its boxes off it", w.Name, w.Name)
	case online:
		if err := s.drain(ctx, w, out); err != nil {
			return nil, err
		}
	case !p.Lost:
		return nil, fmt.Errorf("%s is offline, so its boxes can't move off it: wait for it, or if it's gone for good, hutch machine rm --lost %s brings them back elsewhere from the bucket", w.Name, w.Name)
	default:
		if v := s.vault.Load(); p.Down && v != nil {
			if err := link.StillAlive(ctx, v.bucket, w.ID, w.Name); err != nil {
				return nil, err
			}
		}
		if err := s.lose(ctx, w, out); err != nil {
			return nil, err
		}
	}
	s.settleLost(context.WithoutCancel(ctx))
	s.store.event("", "worker removed", w.Name)
	s.mu.Lock()
	if c := s.workers[w.ID]; c != nil {
		c.sess.Close()
	}
	delete(s.workerMetrics, w.ID)
	s.mu.Unlock()
	s.wakeLink()
	// A stream opened after removal returns should start without the machine.
	if err := s.refreshEvents(); err != nil {
		log.Printf("worker %s: refresh events after removal: %v", w.ID, err)
	}
	return nil, nil
}

// workerDrain sets whether a machine takes new boxes; its boxes stay where they are.
func (s *Server) workerDrain(_ context.Context, p api.MachineDrainParams, _ *rpc.Out) (any, error) {
	return nil, s.store.setDraining(p.ID, p.Draining)
}

// drain moves every box off a worker until none is left, and marks it gone. It takes
// no new boxes meanwhile, but for copies of its own and what was on its way; a box that
// can't move stops the drain, and the worker takes boxes again.
func (s *Server) drain(ctx context.Context, w api.Worker, out *rpc.Out) (err error) {
	stdout, stderr := out.Writers()
	if err := s.store.setDraining(w.ID, true); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			s.store.setDraining(w.ID, false)
		}
	}()
	for told := false; ; {
		if err := s.moveOff(ctx, w, stdout, stderr); err != nil {
			return err
		}
		// What is still being placed there has no record yet.
		s.mu.Lock()
		placing := s.placing[w.ID] > 0
		s.mu.Unlock()
		if !placing {
			if gone, err := s.store.setEmptyWorkerGone(w.ID); err != nil || gone {
				return err
			}
		}
		if !told {
			told = true
			begun, err := s.store.intents(intentCreate, intentOnCreate, intentMove, intentBuild, intentPublish)
			if err != nil {
				return err
			}
			what := "what is being placed on it"
			for _, in := range begun {
				if in.worker == w.ID {
					what = fmt.Sprintf("%s, whose %s isn't settled", in.target, strings.ReplaceAll(in.kind, "_", "-"))
				}
			}
			fmt.Fprintf(stdout, "Waiting for %s, and anything else begun on %s...\n", what, w.Name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(drainPoll):
		}
	}
}

var drainPoll = time.Second

// moveOff moves the boxes a worker has now to others.
func (s *Server) moveOff(ctx context.Context, w api.Worker, stdout, stderr io.Writer) error {
	boxes, err := s.store.boxes()
	if err != nil {
		return err
	}
	// The default template last: a box not uploaded yet uploads in full without it.
	slices.SortStableFunc(boxes, func(a, b api.Box) int {
		if a.Kind == b.Kind {
			return 0
		} else if a.Kind == api.BoxDefault {
			return 1
		} else if b.Kind == api.BoxDefault {
			return -1
		}
		return 0
	})
	for _, b := range boxes {
		if b.Worker != w.ID {
			continue
		}
		if b.Kind.Yours() {
			// A move under way may take it off this worker.
			_, release, err := s.hold(ctx, b.ID, holdOpen, "being moved", stdout)
			if err != nil {
				return err
			}
			release()
			now, err := s.store.box(b.ID)
			if rpc.KindOf(err) == rpc.NotFound || err == nil && now.Worker != w.ID {
				continue
			} else if err != nil {
				return err
			}
			b = now
		}
		stop := func(why string) error {
			return fmt.Errorf("%s %s, so %s isn't removed; it takes new boxes again", b.ID, why, w.Name)
		}
		switch b.Kind {
		case api.BoxDefault:
			// Rebuilt on whichever machine needs one; nothing to keep.
			if err := s.removeBox(ctx, b.ID); err != nil {
				return stop("can't be removed: " + err.Error())
			}
			continue
		case api.BoxVersion:
			// Other machines copy a template version from the bucket.
			store, err := s.storeOf(b)
			if err != nil {
				return stop(err.Error())
			}
			if err := s.waitStored(ctx, b.ID, store, b.Generation, 30*time.Minute); err != nil {
				return stop("(a template version) isn't in the bucket: " + err.Error())
			}
			continue
		case api.BoxTemplate:
			return stop(fmt.Sprintf("is %s's template box, which isn't kept in the bucket: delete box %s first", b.Environment, b.ID))
		case api.BoxWork, api.BoxSnapshot:
		}
		r, err := s.move(ctx, b.ID, moveOpts{mode: moveNow}, stdout, stderr)
		if err != nil {
			return stop("can't move: " + err.Error())
		}
		fmt.Fprintf(stdout, "%s: %s move to %s\n", b.ID, r.Kind, r.To)
	}
	return nil
}

// boxResize changes a box's size with a cold boot: it sleeps (a save), drops
// its memory, takes the new size, and wakes, on another worker if it no longer
// fits its own. Its agents' threads come back exited.
func (s *Server) boxResize(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.ResizeParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	stdout, stderr := out.Writers()
	return s.resize(ctx, p, stdout, stderr)
}

func (s *Server) resize(ctx context.Context, p api.ResizeParams, stdout, stderr io.Writer) (any, error) {
	if err := s.refuseCreating(ctx, p.ID); err != nil {
		return nil, err
	}
	// Held until it's awake again.
	ctx, release, err := s.hold(ctx, p.ID, holdOpen, "being resized", stderr)
	if err != nil {
		return nil, err
	}
	defer release()
	b, err := s.store.box(p.ID)
	if err != nil {
		return nil, err
	}
	if err := notVersion(b); err != nil {
		return nil, err
	}
	if b.Kind != api.BoxWork {
		return nil, fmt.Errorf("%s is a template box; change the environment size instead", p.ID)
	}
	n := need{memMiB: b.MemMiB, vcpus: b.VCPUs}
	if p.MemMiB > 0 {
		n.memMiB = p.MemMiB
	}
	if p.VCPUs > 0 {
		n.vcpus = p.VCPUs
	}
	if err := s.checkFits(n, ""); err != nil {
		return nil, err
	}
	w, b, err := s.boxWorker(ctx, b)
	if err != nil {
		return nil, err
	}
	awake := b.State == api.BoxRunning
	if awake {
		defer s.setKind(ctx, p.ID, holdRestart)()
		fmt.Fprintf(stdout, "Saving %s...\n", p.ID)
		if _, err := s.callForBox(ctx, w, api.BoxSleep, api.IDParams{ID: p.ID}); err != nil {
			return nil, err
		}
	}
	nb, err := s.callForBox(ctx, w, api.BoxResize, p)
	if err != nil {
		return nil, err
	}
	s.store.event(p.ID, "resized", fmt.Sprintf("%d vCPU, %s", nb.VCPUs, mib(nb.MemMiB)))
	fmt.Fprintf(stdout, "%s is now %d vCPU, %s.\n", p.ID, nb.VCPUs, mib(nb.MemMiB))
	if !awake {
		return nb, nil
	}
	// A sleep or a removal doesn't wait for room with it: the box then stays
	// asleep, with its new size.
	wctx, done := s.callable(ctx, p.ID, false)
	defer done()
	if err := s.restartResized(wctx, w, p.ID, n, stdout, stderr); err != nil {
		switch cause := context.Cause(wctx); {
		case errors.Is(cause, errRemoved):
			return nil, rpc.Errorf(rpc.Conflict, "%s was deleted", p.ID)
		case !errors.Is(cause, errSlept):
			return nil, err
		}
		fmt.Fprintf(stdout, "%s was put to sleep meanwhile, so it stays asleep.\n", p.ID)
	}
	return s.store.box(p.ID)
}

// restartResized wakes box id, which has the size n now, where that fits: on w,
// which it is on, or else another machine.
func (s *Server) restartResized(ctx context.Context, w *workerConn, id string, n need, stdout, stderr io.Writer) error {
	if _, release, err := s.place(n, w.id); err == nil {
		release()
	} else if other := (need{memMiB: n.memMiB, vcpus: n.vcpus, avoid: w.id}); func() bool {
		_, release, err := s.place(other, "")
		if err == nil {
			release()
		}
		return err == nil
	}() {
		fmt.Fprintf(stdout, "It no longer fits %s; moving it.\n", w.info.Name)
		_, err := s.move(ctx, id, moveOpts{mode: moveQueuedWake}, stdout, stderr)
		return err
	} else {
		// No other machine has room either: wait here, visibly, for room on
		// its own machine (a move would avoid it and never find any).
		_, release, err := s.placeWait(ctx, n, w.id, id, stderr)
		if err != nil {
			return err
		}
		release()
	}
	fmt.Fprintf(stdout, "Booting %s with its new size...\n", id)
	_, err := s.awake(ctx, id)
	return err
}

// relieve moves the working box using the most memory off a worker under memory
// pressure, one move at a time per worker.
func (s *Server) relieve(w *workerConn) {
	s.mu.Lock()
	if s.relieving[w.id] {
		s.mu.Unlock()
		return
	}
	s.relieving[w.id] = true
	peaks := maps.Clone(s.peaks)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.relieving, w.id)
		s.mu.Unlock()
	}()
	boxes, err := s.store.boxes()
	if err != nil {
		return
	}
	var pick api.Box
	for _, b := range boxes {
		if b.Worker != w.id || b.State != api.BoxRunning || b.Kind != api.BoxWork || b.Creating != "" {
			continue
		}
		if _, err := s.storeOf(b); err != nil {
			continue
		}
		if peaks[b.ID] > peaks[pick.ID] || pick.ID == "" {
			pick = b
		}
	}
	if pick.ID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	log.Printf("memory: moving %s off %s", pick.ID, w.info.Name)
	r, err := s.move(ctx, pick.ID, moveOpts{mode: moveNow}, io.Discard, io.Discard)
	if err != nil {
		log.Printf("memory: move %s: %v", pick.ID, err)
		return
	}
	msg := fmt.Sprintf("%s moved %s from %s to %s: memory pressure", pick.ID, r.Kind, r.From, r.To)
	s.store.event(pick.ID, "moved", msg)
	s.notify("moved", pick.ID, "Box moved", msg)
}

// lose gives up a lost worker's boxes. Each in the bucket comes back elsewhere
// from its newest backup, at a raised ownership number: the awake ones at
// once, the rest when used. One never uploaded is forgotten here; its only copy
// is on that machine, and returns as <box>-returned if the machine is added again.
func (s *Server) lose(ctx context.Context, w api.Worker, out *rpc.Out) error {
	stdout, _ := out.Writers()
	boxes, err := s.store.boxes()
	if err != nil {
		return err
	}
	var wake []string
	for _, b := range boxes {
		if b.Worker != w.ID {
			continue
		}
		if b.Creating == api.CreatingSetup {
			continue // half made: settleLost removes it
		}
		if b.Kind == api.BoxVersion {
			continue // other machines copy it from the bucket
		}
		if b.Kind == api.BoxDefault {
			// Rebuilt where it's needed.
			if err := s.removeBox(ctx, b.ID); err != nil {
				return err
			}
			continue
		}
		store, err := s.storeOf(b)
		var at time.Time
		if err == nil {
			at, err = s.backupTime(ctx, store)
			if err != nil && !errors.Is(err, errNoBackup) {
				return fmt.Errorf("%s: reading the bucket: %w (nothing was changed; try again)", b.ID, err)
			}
		}
		if err != nil {
			if err := s.store.deleteBox(b.ID, "lost with "+w.Name); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "%s: lost, it never reached the bucket; its only copy is on %s\n", b.ID, w.Name)
			continue
		}
		age := time.Since(at).Round(time.Second)
		if b.State == api.BoxRunning {
			wake = append(wake, b.ID)
			fmt.Fprintf(stdout, "%s: back elsewhere now, from its backup of %s ago (work since then is lost)\n", b.ID, age)
		} else {
			fmt.Fprintf(stdout, "%s: back elsewhere when you use it, from its backup of %s ago\n", b.ID, age)
		}
		if err := s.store.setBoxAsleep(b.ID); err != nil {
			return err
		}
		s.store.event(b.ID, "lost", fmt.Sprintf("%s was lost; restored from the bucket when used, from its backup of %s ago", w.Name, age))
	}
	if err := s.store.setWorkerGone(w.ID); err != nil {
		return err
	}
	for _, id := range wake {
		go func() {
			if _, err := s.awake(context.WithoutCancel(ctx), id); err != nil {
				log.Printf("%s: restore after %s was lost: %v", id, w.Name, err)
			}
		}()
	}
	return nil
}

// backupTime is when the newest backup of a box in the bucket was written.
func (s *Server) backupTime(ctx context.Context, store *api.Store) (time.Time, error) {
	owner, gen, err := s.latestBackup(ctx, store)
	if err != nil {
		return time.Time{}, err
	}
	v := s.vault.Load()
	if v == nil {
		return time.Time{}, errNoBucket
	}
	o, err := v.bucket.Head(ctx, durable.ManifestName(store.Prefix, owner, gen))
	return o.Modified, err
}
