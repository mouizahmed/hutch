package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/names"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (s *Server) workerName(id string) string {
	ws, _ := s.store.workers()
	if i := slices.IndexFunc(ws, func(w api.Worker) bool { return w.ID == id }); i >= 0 {
		return ws[i].Name
	}
	return id
}

// workerLost reports whether a worker is gone: removed, or a machine this one
// was restored from.
func (s *Server) workerLost(id string) (bool, error) {
	ws, err := s.store.workers()
	if err != nil {
		return false, err
	}
	for _, w := range ws {
		if w.ID == id {
			return w.Gone, nil
		}
	}
	return true, nil
}

// boxWorker returns the worker that has a box. When that worker has been lost,
// the box is restored on another one from its newest backup in the bucket.
// The caller holds the box.
func (s *Server) boxWorker(ctx context.Context, b api.Box) (*workerConn, api.Box, error) {
	if w, err := s.worker(b.Worker); err == nil {
		return w, b, nil
	}
	// Another call may have moved it meanwhile.
	b, err := s.store.box(b.ID)
	if err != nil {
		return nil, b, err
	}
	if w, err := s.worker(b.Worker); err == nil {
		return w, b, nil
	}
	lost, err := s.workerLost(b.Worker)
	if err != nil {
		return nil, b, err
	}
	if !lost {
		return nil, b, fmt.Errorf("%s is on a machine that is offline", b.ID)
	}
	store, err := s.storeOf(b)
	if err != nil {
		return nil, b, err
	}
	owner, gen, err := s.latestBackup(ctx, store)
	if err != nil {
		return nil, b, fmt.Errorf("%s can't move from lost worker %s: %w", b.ID, b.Worker, err)
	}
	w, release, err := s.placeWait(ctx, need{memMiB: b.MemMiB, vcpus: b.VCPUs, class: b.Class, admitted: true, asleep: b.Kind == api.BoxSnapshot}, "", b.ID, io.Discard)
	if err != nil {
		return nil, b, err
	}
	defer release()
	s.hostEnvironment(ctx, w, store.Environment)
	claimed, err := s.claim(ctx, b.ID, store, owner, gen, w.id)
	if err != nil {
		return nil, b, err
	}
	nb, err := s.restoreClaimed(ctx, w, b.ID, claimed, gen)
	if err != nil {
		return nil, b, fmt.Errorf("restore %s on %s: %w", b.ID, w.id, err)
	}
	msg := fmt.Sprintf("restored on %s from backup %d after worker %s was lost", w.id, gen, b.Worker)
	s.store.event(b.ID, "moved", msg)
	log.Printf("%s: %s", b.ID, msg)
	if err := s.syncNetwork(ctx, w, b.ID); err != nil {
		return nil, b, err
	}
	nb.Environment, nb.Kind, nb.Branch, nb.Base, nb.UID, nb.Owner = b.Environment, b.Kind, b.Branch, b.Base, b.UID, claimed.Owner
	return w, nb, nil
}

// storeOf is where a box's backups are in the bucket.
func (s *Server) storeOf(b api.Box) (*api.Store, error) {
	// A version that a lead restored from before it was published took back is a box
	// like others, but for its place: nobody else gives a box such a name.
	if b.UID != "" && (b.Kind == api.BoxVersion || b.Kind == api.BoxWork && b.Environment != "" && slugTaking(b.ID) == s.environmentSlug(b.Environment)) {
		return s.versionStore(b.Environment, b.UID), nil
	}
	if b.Kind == api.BoxDefault && b.UID != "" {
		return s.templateStore(b.UID), nil
	}
	if !b.Kind.Yours() {
		return nil, fmt.Errorf("%s isn't stored in the bucket", b.ID)
	}
	uid := b.UID
	if uid == "" {
		if b.Environment == "" {
			// Made before boxes outside environments were stored: it gets its
			// place the next time it's asleep (backUnstored).
			return nil, fmt.Errorf("%s isn't stored in the bucket yet", b.ID)
		}
		uid = b.ID
	}
	return s.boxStore(b.Environment, uid, b.Owner), nil
}

// newest returns the newest backup the bucket holds at a place, readable with the
// key of its namespace, or nil when there is none or no bucket.
func (s *Server) newest(ctx context.Context, at *api.Store) (m *durable.Manifest, owner string, gen int, err error) {
	stored, err := s.listBackups(ctx, at)
	if err == nil && len(stored) > 0 {
		owner, gen, err = s.latestBackup(ctx, at)
	}
	if gen == 0 || err != nil {
		if errors.Is(err, errNoBackup) || errors.Is(err, errNoBucket) {
			err = nil
		}
		return nil, "", 0, err
	}
	st, err := s.bucketStore()
	if err == nil {
		m, err = st.GetManifest(ctx, s.master.EnvironmentKey(at.Environment), durable.ManifestName(at.Prefix, owner, gen))
	}
	return m, owner, gen, err
}

// needsStore reports whether a box, as the lead has it and as its worker
// reports it, is an asleep box outside an environment that was made before such
// boxes were stored: neither has a place for it in the bucket.
func needsStore(known, reported api.Box) bool {
	return known.Kind == api.BoxWork && known.Environment == "" && known.UID == "" && reported.UID == "" && reported.State.Sleeping()
}

// backUnstored gives such a box a place in the bucket of its own, which its
// worker then uploads its newest generation to. A worker too old to take it is
// logged and skipped, and tried again after the box next wakes and sleeps.
func (s *Server) backUnstored(ctx context.Context, w *workerConn, b api.Box) {
	if !s.gate.enter() {
		return
	}
	defer s.gate.leave()
	uid := "b-" + randomHex(8)
	store := s.boxStore("", uid, "")
	s.hostEnvironment(ctx, w, store.Environment)
	if _, err := s.callForBox(ctx, w, api.BoxSetStore, api.SetStoreParams{ID: b.ID, Store: *store}); err != nil {
		log.Printf("worker %s: give %s a place in the bucket: %v", w.id, b.ID, err)
		return
	}
	m, _ := s.store.meta(b.ID)
	m.uid = uid
	if err := s.store.putMeta(b.ID, m); err != nil {
		log.Printf("worker %s: record %s's place in the bucket: %v", w.id, b.ID, err)
	}
}

// reconcile compares a reconnecting worker's boxes with what the lead knows, by
// ownership number. Its copy of a box is the box when the lead has it there at
// that number, or at a lower one (a move the lead's database missed), and is
// adopted when the lead has never heard of it. A copy that lost to a higher
// number elsewhere, or of a box that was removed, is stale: it's kept asleep as
// a new box, <name>-returned, never deleted. It returns the boxes to record, and
// separately the template versions the worker holds copies of.
func (s *Server) reconcile(ctx context.Context, w *workerConn, boxes []api.Box) (keep []api.Box, copies []string) {
	boxes = s.settlePublishes(ctx, w, boxes)
	// Settled before a destination's copy could outrank a box used since.
	skip := s.settleConnected(ctx, w, boxes)
	for _, b := range boxes {
		if skip[b.ID] {
			continue
		}
		// A worker reports a box's storage namespace as its environment; for a box
		// outside an environment that's a namespace of its own, which isn't one.
		ns := b.Environment
		b.Environment = userEnvironment(ns)
		if b.Kind != api.BoxSnapshot { // all a machine knows of kinds
			b.Kind = api.BoxWork
		}
		known, err := boxIn(s.store.writeDB, b.ID)
		// Deleted, or moved off, since it was settled.
		if _, going, err := s.store.removalOf(w.id, b); err != nil || going {
			continue
		}
		// Another that had the name, from before the lead was restored: a build with a
		// version's number, or a box where there's a snapshot now.
		snapshot := known.Kind == api.BoxSnapshot || known.Kind == api.BoxWork && b.Kind == api.BoxSnapshot
		another := err == nil && b.UID != known.UID && (known.Kind == api.BoxVersion || snapshot)
		if err == nil && known.Worker != w.id && known.Kind == api.BoxVersion && !another {
			copies = append(copies, b.ID)
			continue
		}
		// A lost machine added again before its box was restored elsewhere has
		// the box, with work the bucket may lack.
		returned := false
		if err == nil && known.Kind.Yours() && b.Owner == known.Owner {
			lost, lerr := s.workerLost(known.Worker)
			returned = lerr == nil && lost
		}
		switch {
		case err != nil && !s.store.removed(b):
			// The namespace is the worker's word, and it decides which keys and
			// logins the worker is sent: keep it only when the bucket has this
			// box's backup sealed under that namespace's key, which a worker
			// can't make without having held the key. A box outside an environment
			// can only claim its own namespace.
			if b.Environment == "" && ns != "" && ns != storageNS("", b.UID) {
				ns = "" // another box's, or no uid
			}
			var stored *durable.Manifest
			if store, err := s.storeOf(b); ns != "" && b.UID != "" && err == nil {
				// The machine isn't taken in until it's answered.
				actx, cancel := context.WithTimeout(ctx, s.waits.ask)
				stored, _, _, _ = s.newest(actx, store)
				cancel()
			}
			if ns != "" && stored == nil {
				log.Printf("worker %s: adopting %s without its claimed environment %s: no backup of it there", w.id, b.ID, ns)
				s.store.event(b.ID, "adopted", fmt.Sprintf("without the environment %s it claimed: no backup of it in that environment", ns))
				b.Environment, ns = "", ""
			}
			// The lead didn't make it, so its policy is the worker's word.
			b.Worker = w.id
			err := s.store.putBox(b)
			if err == nil {
				err = s.store.adoptBoxNetwork(b)
			}
			if err != nil {
				log.Printf("worker %s: adopt %s: %v", w.id, b.ID, err)
				continue
			}
			if ns != "" || b.Kind == api.BoxSnapshot {
				meta := boxMeta{environment: b.Environment, kind: b.Kind}
				if ns != "" {
					meta.uid = b.UID
				}
				// The template it shares, from the manifest the lead checked.
				if stored != nil && strings.HasPrefix(stored.Shared, durable.SharedPrefix) {
					meta.shared = stored.Shared
				}
				if err := s.store.putMeta(b.ID, meta); err != nil {
					break // its environment is going, with its place in the bucket
				}
				s.store.setOwner(b.ID, b.Owner)
			}
			if b.Creating != "" {
				s.warnBox(b.ID, io.Discard, "the lead lost its record of creating this box, so its setup may not have finished, and it may be in no environment: delete it and create it again")
			}
			s.store.event(b.ID, "adopted", fmt.Sprintf("%s reported it and the lead had no record of it", w.info.Name))
			keep = append(keep, b)
			continue
		case err == nil && !known.Kind.Yours() && !another:
			// A default template stored elsewhere than the lead records (a lead
			// restored from an older backup) is built again.
			if known.Kind == api.BoxDefault && b.UID != known.UID {
				if meta, err := s.store.meta(b.ID); err == nil {
					meta.commits = nil
					s.store.putMeta(b.ID, meta)
				}
			}
			keep = append(keep, b)
			continue
		case err == nil && !another && (known.Worker == w.id && !durable.OwnerLess(b.Owner, known.Owner) || durable.OwnerLess(known.Owner, b.Owner) ||
			returned):
			if b.Owner != known.Owner {
				s.store.setOwner(b.ID, b.Owner)
			}
			keep = append(keep, b)
			continue
		}
		why := "it was removed"
		if another {
			why = "the name is another's now"
		} else if err == nil {
			why = fmt.Sprintf("the box is on %s at a higher ownership number", known.Worker)
		}
		r, rerr := s.returned(ctx, w, b)
		if rerr != nil {
			log.Printf("worker %s: keep stale %s: %v", w.id, b.ID, rerr)
			if r.ID != "" && r.ID != b.ID {
				keep = append(keep, r)
			} else if err == nil && known.Worker == w.id {
				keep = append(keep, b)
			}
			continue
		}
		keep = append(keep, r)
		if another {
			if err := s.store.purgeVersion(b.UID, s.versionStore(known.Environment, b.UID)); err != nil {
				log.Printf("worker %s: %s: %v", w.id, b.ID, err)
			}
		}
		msg := fmt.Sprintf("%s had an older copy of %s (%s); it's kept asleep as %s", w.info.Name, b.ID, why, r.ID)
		s.store.event(r.ID, "returned", msg)
		s.notify("returned", r.ID, "Old copy kept", msg)
	}
	return keep, copies
}

// returned puts a worker's stale copy of a box to sleep under a name of its own,
// with its own place in the bucket, so it never writes over the box.
func (s *Server) returned(ctx context.Context, w *workerConn, b api.Box) (api.Box, error) {
	if b.State == api.BoxRunning || b.State == api.BoxCrashed {
		if err := rpcCall(ctx, w, api.BoxSleep, api.IDParams{ID: b.ID}); err != nil {
			return b, err
		}
	}
	name := names.Fit(b.ID, "-returned", names.Max)
	for i := 2; ; i++ {
		if _, err := s.store.box(name); err != nil && !slices.ContainsFunc(w.info.Boxes, func(o api.Box) bool { return o.ID == name }) {
			break
		}
		name = names.Fit(b.ID, fmt.Sprintf("-returned-%d", i), names.Max)
	}
	// A delete of it waits until its machine has it under that name.
	ctx, release, busy := s.tryHold(ctx, name, holdOpen, "being kept as an old copy")
	if busy != "" {
		return b, rpc.Errorf(rpc.Conflict, "%s is %s", name, busy)
	}
	defer release()
	// Recorded before it gets its place in the bucket, which its environment's delete
	// would empty. If the rename fails, it isn't among those kept.
	nb, uid := b, "b-"+randomHex(8)
	nb.ID, nb.Worker, nb.State = name, w.id, api.BoxAsleep
	err := s.putReturned(nb, b.ID, boxMeta{environment: b.Environment, uid: uid, kind: b.Kind})
	if errors.Is(err, errEnvironmentGone) {
		b.Environment = ""
		err = s.putReturned(nb, b.ID, boxMeta{uid: uid, kind: b.Kind})
	}
	if err != nil {
		return b, err
	}
	p := api.RenameParams{ID: b.ID, NewID: name, Store: s.boxStore(b.Environment, uid, ""), Archived: true}
	nb = api.Box{}
	if err := rpc.Call(ctx, w.sess, api.BoxRename, p, &nb); err != nil {
		return b, err
	}
	nb.Worker, nb.Environment = w.id, userEnvironment(nb.Environment)
	return nb, s.store.putBox(nb)
}

// putReturned records b, a copy of box of, with all it needs to be used, at once.
// It's the same box's copy, so what the lead holds for the box is its too. A removed
// box's record went with it: then its machine's word counts, as for one adopted.
func (s *Server) putReturned(b api.Box, of string, m boxMeta) error {
	egress, domains, inbound := s.store.boxNetwork(of)
	allow := s.store.boxAllow(of)
	if egress == "" {
		egress, domains, allow = cmp.Or(b.Egress, keys.EgressOpen), b.Domains, b.Allow
	}
	_, err := s.store.decide(func(tx *sql.Tx) ([]intent, error) {
		if _, err := tx.Exec(putBoxSQL, putBoxArgs(false, b, b.Worker, time.Now().UTC())...); err != nil {
			return nil, err
		}
		if err := putMetaIn(tx, b.ID, m); err != nil {
			return nil, err
		}
		return nil, writeBoxNetwork(tx, "INSERT OR REPLACE", b.ID, egress, domains, allow, inbound)
	})
	return err
}

// archiveLoop archives boxes asleep for longer than archive_after: their memory is
// dropped and their disk kept.
func (s *Server) archiveLoop(ctx context.Context) {
	s.recur(ctx, nil, time.Hour, func() time.Duration {
		s.archiveIdle(ctx)
		return time.Hour
	})
}

func (s *Server) archiveIdle(ctx context.Context) {
	cfg, err := s.settings()
	if err != nil {
		return
	}
	after := cfg.Duration("archive_after")
	since, err := s.store.statesSince()
	if err != nil {
		log.Printf("archive: statesSince: %v", err)
		return
	}
	boxes, err := s.store.boxes()
	if err != nil {
		return
	}
	for _, b := range boxes {
		if b.State != api.BoxAsleep || b.Kind != "" || time.Since(since[b.ID]) < after {
			continue
		}
		w, err := s.worker(b.Worker)
		if err != nil {
			continue
		}
		// A box something has is left for the next round.
		hctx, release, busy := s.tryHold(ctx, b.ID, holdOpen, "being archived")
		if busy != "" {
			continue
		}
		if cur, cerr := s.store.box(b.ID); cerr != nil || cur.State != api.BoxAsleep {
			release()
			continue
		}
		_, err = s.callForBox(hctx, w, api.BoxArchive, api.IDParams{ID: b.ID})
		release()
		if err != nil {
			log.Printf("archive %s: %v", b.ID, err)
			continue
		}
		s.store.event(b.ID, "archived", fmt.Sprintf("asleep for %s; memory dropped, disk kept", after))
	}
}

// maxAwakeLoop puts boxes to sleep that have been awake for limits.box_max_awake,
// even mid-task: a checkpoint loses nothing, and waking gives a fresh allowance.
func (s *Server) maxAwakeLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
		v, err := s.limits("limits.box_max_awake")
		if err != nil {
			continue
		}
		max := v.(time.Duration)
		since, err := s.store.statesSince()
		if err != nil {
			log.Printf("max awake: statesSince: %v", err)
			continue
		}
		boxes, err := s.store.boxes()
		if err != nil {
			continue
		}
		for _, b := range boxes {
			// Only plain boxes: a template or the default template mid-build
			// must not be put to sleep (as the archive sweep also skips them).
			if b.State != api.BoxRunning || b.Kind != api.BoxWork || b.Creating != "" || time.Since(since[b.ID]) < max {
				continue
			}
			w, err := s.worker(b.Worker)
			if err != nil {
				continue
			}
			hctx, release, busy := s.tryHold(ctx, b.ID, holdSleep, "being put to sleep")
			if busy != "" {
				continue
			}
			_, err = s.callForBox(hctx, w, api.BoxSleep, api.IDParams{ID: b.ID})
			release()
			if err != nil {
				log.Printf("max awake %s: %v", b.ID, err)
				continue
			}
			msg := fmt.Sprintf("%s was awake for %s (limits.box_max_awake) and was put to sleep; hutch wake %s starts it again", b.ID, max, b.ID)
			s.store.event(b.ID, "force-slept", msg)
			s.notify("force-slept", b.ID, "Box put to sleep", msg)
		}
	}
}

// expiryLoop removes boxes whose ttl has passed, as hutch rm --force does:
// running or asleep, with their backups.
func (s *Server) expiryLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
		s.removeExpired(ctx)
	}
}

func (s *Server) removeExpired(ctx context.Context) {
	boxes, err := s.store.boxes()
	if err != nil {
		return
	}
	for _, b := range boxes {
		if b.Expires == nil || time.Now().Before(*b.Expires) {
			continue
		}
		// A handover pauses changes: the expiry stays in the database it copies.
		if !s.gate.enter() {
			return
		}
		err := s.removeBox(ctx, b.ID)
		s.gate.leave()
		if err != nil {
			log.Printf("expire %s: %v", b.ID, err)
			continue
		}
		log.Printf("expire %s: removed, its ttl passed at %s", b.ID, b.Expires.Format(time.RFC3339))
	}
}

// admitWake waits while limits.awake_boxes, or machine.max_boxes on the box's
// machine, is reached, then counts the box as starting until release. A box
// queued on its full machine for placement.move_queued_after moves to one of its
// class with room; it returns the box as it is then.
func (s *Server) admitWake(ctx context.Context, b api.Box) (api.Box, func(), error) {
	var queued time.Time
	for {
		boxes, err := s.store.boxes()
		if err != nil {
			return b, nil, err
		}
		running, there := 0, 0
		for _, o := range boxes {
			if o.State == api.BoxRunning {
				running++
				if o.Worker == b.Worker {
					there++
				}
			}
		}
		lim, err := s.limitInt("limits.awake_boxes")
		if err != nil {
			return b, nil, err
		}
		cfg, err := s.settingsOn(b.Worker)
		if err != nil {
			return b, nil, err
		}
		max := cfg.Int("machine.max_boxes")
		s.mu.Lock()
		reason, full := "", false
		switch {
		case int64(running+s.starting) >= lim:
			reason = fmt.Sprintf("limits.awake_boxes (%d) reached", lim)
		case max > 0 && int64(there+s.placing[b.Worker]) >= max:
			reason, full = fmt.Sprintf("machine.max_boxes (%d) reached on its machine", max), true
		}
		if reason == "" {
			s.starting++
			s.placing[b.Worker]++
			s.mu.Unlock()
			return b, func() {
				s.mu.Lock()
				s.starting--
				s.placing[b.Worker]--
				s.mu.Unlock()
			}, nil
		}
		s.mu.Unlock()
		if queued.IsZero() {
			queued = time.Now()
			msg := fmt.Sprintf("%s is queued: %s", b.ID, reason)
			s.notify("queued", b.ID, "Box queued", msg)
			s.store.event(b.ID, "queued", msg)
		}
		if after := cfg.Duration("placement.move_queued_after"); full && after > 0 && time.Since(queued) >= after {
			if moved, err := s.moveQueued(ctx, b, after); err == nil {
				b, queued = moved, time.Time{}
				continue
			}
		}
		select {
		case <-ctx.Done():
			return b, nil, ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

// moveQueued moves a box whose wake waited on its full machine for after to a
// machine of its class with room, if its newest generation is in the bucket.
func (s *Server) moveQueued(ctx context.Context, b api.Box, after time.Duration) (api.Box, error) {
	store, err := s.storeOf(b)
	if err != nil {
		return b, err
	}
	if !s.stored(ctx, b.ID, store, b.Generation) {
		return b, fmt.Errorf("generation %d isn't in the bucket yet", b.Generation)
	}
	r, err := s.move(ctx, b.ID, moveOpts{mode: moveForWake}, io.Discard, io.Discard)
	if err != nil {
		return b, err
	}
	msg := fmt.Sprintf("%s moved from %s to %s: its machine stayed full for %s", b.ID, r.From, r.To, after)
	s.store.event(b.ID, "moved", msg)
	s.notify("moved", b.ID, "Box moved", msg)
	return s.store.box(b.ID)
}

// recoverCrash tells you a box's VM died and wakes it, with its files as they
// were or, if its disk couldn't be used, from its last save.
func (s *Server) recoverCrash(workerID string, c api.Crash) {
	// Of a copy left on a machine that was away, which isn't the box.
	if b, err := s.store.box(c.Box); err != nil || b.Worker != workerID {
		return
	}
	if c.State == api.BoxFailed {
		msg := fmt.Sprintf("%s's VM died on %s (%s) before it had ever been saved; it can't be recovered (its pushed commits are on origin)", c.Box, workerID, c.How)
		s.store.event(c.Box, "crashed", msg)
		s.notify("crashed", c.Box, "Box lost", msg)
		return
	}
	if c.Slept {
		if c.State == api.BoxRunning {
			return // the monitor still has to recover the VM
		}
		title, msg := "Box rolled back", fmt.Sprintf("%s went back to its save of %s: %s", c.Box, c.Since.UTC().Format(time.RFC3339), c.How)
		if c.State == api.BoxArchived {
			title, msg = "Box lost its programs", fmt.Sprintf("%s kept its files and lost its running programs: %s", c.Box, c.How)
		}
		s.store.event(c.Box, "crashed", msg)
		s.notify("crashed", c.Box, title, msg)
		return
	}
	msg := fmt.Sprintf("%s's VM died on %s (%s); rolled back to its save of %s (%s ago) and waking it",
		c.Box, workerID, c.How, c.Since.UTC().Format(time.RFC3339), time.Since(c.Since).Round(time.Second))
	title := "Box rolled back"
	if c.Kept {
		title = "Box restarted"
		msg = fmt.Sprintf("%s's VM died on %s (%s); it's starting again with its files as they were. Its programs ended: open an agent's terminal to resume its conversation", c.Box, workerID, c.How)
	}
	if c.Repaired {
		msg += ". Its disk was damaged and has been repaired, so files may be missing: what was found of them is in /lost+found"
	}
	s.store.event(c.Box, "crashed", msg)
	s.notify("crashed", c.Box, title, msg)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if _, err := s.awake(ctx, c.Box); err != nil {
		log.Printf("wake %s after its crash: %v", c.Box, err)
	}
}
