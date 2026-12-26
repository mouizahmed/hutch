package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"slices"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// An intent is something begun on a machine or in the bucket and not yet
// recorded as finished. It's written before the first effect, and dropped, or
// turned into what's left to do, in the transaction that records the result.
// One that no operation of this process is running is settled here.

const (
	intentCreate     = "create"      // a box being set up, on worker
	intentOnCreate   = "on_create"   // set up and usable, its last step running
	intentMove       = "move"        // a box being restored on worker, at a new ownership number
	intentDeleteCopy = "delete_copy" // a moved box's old copy, on worker
)

type intent struct {
	id, kind, target, worker string
	intentData
}

type intentData struct {
	Environment string `json:",omitempty"` // create: the box's, "" outside one
	UID         string `json:",omitempty"` // create: the box's bucket ID
	Prefix      string `json:",omitempty"` // move: the box's place in the bucket
	Owner       string `json:",omitempty"` // move: the new number; delete_copy: the old copy's
	Gen         int    `json:",omitempty"` // the generation moved
	Relocation  bool   `json:",omitempty"` // move: off a lost machine, whose copy may hold newer work
	Script      bool   `json:",omitempty"` // on_create: on-create.sh, else installing agents
}

func moveID(claimed *api.Store) string { return claimed.Prefix + " " + claimed.Owner }

func (in intent) payload() string {
	p, _ := json.Marshal(in.intentData)
	return string(p)
}

const intentSelect = `SELECT id, kind, target, worker_id, payload FROM intents`

func scanIntent(rows rowScanner) (in intent, err error) {
	var p string
	if err := rows.Scan(&in.id, &in.kind, &in.target, &in.worker, &p); err != nil {
		return in, err
	}
	return in, json.Unmarshal([]byte(p), &in.intentData)
}

func (s *store) intents(kinds ...string) ([]intent, error) {
	all, err := queryAll(s.writeDB, intentSelect+` ORDER BY created, rowid`, func(rows *sql.Rows) (intent, error) { return scanIntent(rows) })
	if len(kinds) > 0 {
		all = slices.DeleteFunc(all, func(in intent) bool { return !slices.Contains(kinds, in.kind) })
	}
	return all, err
}

func (s *store) intent(id string) (intent, bool, error) {
	in, err := scanIntent(s.writeDB.QueryRow(intentSelect+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return intent{}, false, nil
	}
	return in, err == nil, err
}

const intentInsert = `INSERT INTO intents (id, kind, target, worker_id, payload, created) VALUES (?, ?, ?, ?, ?, ?)`

// putIntent is on disk when it returns, so that a power cut can't keep an
// effect and lose the record of it.
func (s *store) putIntent(in intent) error {
	_, err := s.execOnDisk(intentInsert, in.id, in.kind, in.target, in.worker, in.payload(), time.Now().UTC())
	return err
}

// putCreate records that a box is about to be made, and takes its name: it fails
// when a box or another create has it, or, for a box someone names (own), when
// an environment's templates do.
func (s *store) putCreate(in intent, own bool) error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var box, begun, environment bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM boxes WHERE id = ?1),
		EXISTS (SELECT 1 FROM intents WHERE target = ?1 AND kind IN (?3, ?4)),
		EXISTS (SELECT 1 FROM environments WHERE slug = ?2)`, in.target, slugTaking(in.target), intentCreate, intentOnCreate).
		Scan(&box, &begun, &environment); err != nil {
		return err
	}
	switch {
	case box:
		return rpc.Errorf(rpc.Conflict, "box %q already exists", in.target)
	case begun:
		return rpc.Errorf(rpc.Conflict, "%q is left from a create that was cut off: it's cleared once its machine is back", in.target)
	case own && environment:
		return errNameReserved(in.target, slugTaking(in.target))
	}
	if _, err := tx.Exec(intentInsert, in.id, in.kind, in.target, in.worker, in.payload(), time.Now().UTC()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.changed()
	return nil
}

// updateIntent is on disk when it returns: a box that's set up, and may be in
// use, would be removed if a power cut brought back that it's being made.
func (s *store) updateIntent(in intent) error {
	_, err := s.execOnDisk(`UPDATE intents SET kind = ?, worker_id = ?, payload = ? WHERE id = ?`, in.kind, in.worker, in.payload(), in.id)
	return err
}

func (s *store) dropIntent(id string) error {
	_, err := s.exec(`DELETE FROM intents WHERE id = ?`, id)
	return err
}

// takenSlugs maps each slug whose environment would name a box there is, or one
// being made, to that box.
func takenSlugs(q querier) (map[string]string, error) {
	rows, err := q.Query(`SELECT id FROM boxes UNION ALL SELECT target FROM intents WHERE kind = ?`, intentCreate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	taken := map[string]string{}
	for rows.Next() {
		var box string
		if err := rows.Scan(&box); err != nil {
			return nil, err
		}
		if slug := slugTaking(box); slug != "" {
			taken[slug] = box
		}
	}
	return taken, rows.Err()
}

func creatingOn(tx *sql.Tx, box, worker string) bool {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM intents WHERE kind = ? AND target = ? AND worker_id = ?`, intentCreate, box, worker).Scan(&n)
	return err == nil && n > 0
}

// recordMove is on disk when it returns: the old copy is removed next.
func (s *store) recordMove(in intent, b api.Box) error {
	err := s.onDisk(func(tx *sql.Tx) error {
		var from, owner string
		if err := tx.QueryRow(`SELECT worker_id, COALESCE(owner, '') FROM boxes LEFT JOIN box_meta ON box_id = id WHERE id = ?`, in.target).Scan(&from, &owner); err != nil {
			return err
		}
		now := time.Now().UTC()
		if _, err := tx.Exec(putBoxSQL, putBoxArgs(false, b, b.Worker, now)...); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE box_meta SET owner = ? WHERE box_id = ?`, in.Owner, in.target); err != nil {
			return err
		}
		// The box is back where an older move left a copy: that one is gone.
		if _, err := tx.Exec(`DELETE FROM intents WHERE kind = ? AND target = ? AND worker_id = ?`, intentDeleteCopy, in.target, b.Worker); err != nil {
			return err
		}
		if from != b.Worker && !in.Relocation {
			old := intent{intentData: intentData{Owner: owner, Gen: in.Gen}}
			_, err := tx.Exec(`UPDATE intents SET kind = ?, worker_id = ?, payload = ? WHERE id = ?`, intentDeleteCopy, from, old.payload(), in.id)
			return err
		}
		_, err := tx.Exec(`DELETE FROM intents WHERE id = ?`, in.id)
		return err
	})
	if err == nil {
		s.changed()
	}
	return err
}

func (s *Server) warnCutOff() {
	cut, err := s.store.intents(intentOnCreate)
	if err != nil {
		log.Printf("intents: %v", err)
		return
	}
	for _, in := range cut {
		if in.Script {
			s.warnBox(in.target, io.Discard, "hutchd stopped while on-create.sh ran, so it may not have finished: run it again in the box with bash -eo pipefail %s/on-create.sh", recipeDir)
		} else {
			s.warnBox(in.target, io.Discard, "hutchd stopped while agents were being installed, so some may be missing: make the box again to install them")
		}
		if err := s.store.dropIntent(in.id); err != nil {
			log.Printf("intents: %v", err)
		}
	}
}

func (s *Server) settleLost(ctx context.Context) {
	left, err := s.store.intents(intentCreate, intentMove)
	if err != nil {
		log.Printf("intents: %v", err)
		return
	}
	for _, in := range left {
		// A create waits for its machine, which may be connecting now.
		if lost, err := s.workerLost(in.worker); in.kind == intentCreate && (err != nil || !lost) {
			continue
		}
		s.settleIntent(ctx, in, nil, nil, true)
	}
}

// settleConnected settles what waits on machine w, which has just connected with
// boxes and isn't yet taken in. It returns those to leave out of what w has, and
// keeps in w what has to wait until w takes calls.
func (s *Server) settleConnected(ctx context.Context, w *workerConn, boxes []api.Box) map[string]bool {
	out := map[string]bool{}
	left, err := s.store.intents(intentCreate, intentMove, intentDeleteCopy)
	if err != nil {
		log.Printf("intents: %v", err)
		return out
	}
	for _, in := range left {
		// A lost machine added again has the old one's copies, under a new ID.
		if in.worker != w.id {
			if lost, err := s.workerLost(in.worker); in.kind != intentDeleteCopy || err != nil || !lost {
				continue
			}
		}
		skip, later := s.settleIntent(ctx, in, w, boxes, false)
		if skip {
			out[in.target] = true
		}
		if later {
			w.unsettled = append(w.unsettled, in)
		}
	}
	return out
}

// settleLater is for what settleConnected couldn't do: an operation still had it,
// or something held its box. One that gave up in between saw no connection yet.
func (s *Server) settleLater(ctx context.Context, w *workerConn) {
	later := w.unsettled
	// A move recorded while w was connecting left a copy here all the same.
	moved, err := s.store.intents(intentDeleteCopy)
	if err != nil {
		log.Printf("intents: %v", err)
	}
	for _, in := range moved {
		if in.worker == w.id && slices.ContainsFunc(w.reported, func(b api.Box) bool { return b.ID == in.target }) {
			later = append(later, in)
		}
	}
	for _, in := range later {
		s.settleIntent(ctx, in, w, w.reported, true)
	}
}

// settleIntent finishes or undoes what in began, unless an operation of this process is
// still at it. w is in's machine and boxes what it has, or both are nil. skip
// says to leave w's copy of the box out of what w has, and later that it couldn't
// be settled now; wait has it wait for whatever holds the box instead.
func (s *Server) settleIntent(ctx context.Context, in intent, w *workerConn, boxes []api.Box, wait bool) (skip, later bool) {
	// Whether w's copy isn't the box the lead has, so reconcile mustn't see it
	// while it's undecided.
	undecided := func() bool {
		if w == nil {
			return false
		}
		b, err := s.store.box(in.target)
		return err != nil || b.Worker != w.id
	}
	if _, live := s.live.Load(in.id); live {
		return undecided(), true
	}
	// A moved box's old copy is nothing anyone holds.
	if in.kind != intentDeleteCopy {
		release := func() {}
		var err error
		switch {
		case wait:
			ctx, release, err = s.hold(ctx, in.target, holdOpen, "being cleared up", nil)
		case s.held(ctx, in.target) == nil:
			var busy string
			if ctx, release, busy = s.tryHold(ctx, in.target, holdOpen, "being cleared up"); busy != "" {
				return undecided(), true
			}
		}
		if err != nil {
			return undecided(), true
		}
		defer release()
	}
	// Whatever held the box may have settled it.
	in, found, err := s.store.intent(in.id)
	if err != nil {
		log.Printf("intents: %v", err)
	}
	if err != nil || !found {
		return false, false
	}
	var reported *api.Box
	if i := slices.IndexFunc(boxes, func(b api.Box) bool { return b.ID == in.target }); i >= 0 {
		reported = &boxes[i]
	}
	lost, err := s.workerLost(in.worker)
	if err != nil {
		log.Printf("intents: %v", err)
		return undecided(), false
	}
	switch in.kind {
	case intentCreate:
		return s.settleCreate(ctx, in, w, reported, lost), false
	case intentMove:
		return s.settleMove(ctx, in, w, reported, lost), false
	case intentDeleteCopy:
		return s.settleDeleteCopy(ctx, in, w, reported), false
	}
	return false, false
}

func (s *Server) settleCreate(ctx context.Context, in intent, w *workerConn, reported *api.Box, lost bool) (skip bool) {
	other := false
	if !lost {
		if w == nil {
			return false
		}
		// The create's own box has its bucket ID; a Hutch box has none.
		if reported != nil {
			// The machine's mark is cleared only once a create is recorded as
			// ended, so a lead that lost that record to a power cut keeps the box.
			if reported.Creating == "" && reported.UID == in.UID {
				s.dropIntent(in.id)
				return false
			}
			other = reported.UID != in.UID && (in.UID != "" || reported.Creating == "")
		}
		// Asked even when not reported: the machine may still be starting it,
		// which removal waits for.
		if !other && !s.removeCopy(ctx, w, in.target) {
			b, err := s.store.box(in.target)
			return err != nil || b.Worker != w.id
		}
	}
	s.forgetCreate(ctx, in, other)
	return !other
}

func (s *Server) forgetCreate(ctx context.Context, in intent, other bool) {
	if in.UID != "" {
		store := s.boxStore(in.Environment, in.UID, "")
		defer s.removals.close(store.Prefix)()
		s.deletePrefix(ctx, store.Prefix)
		if in.Environment == "" {
			s.forgetNamespace(ctx, store)
		}
	}
	var err error
	if b, berr := s.store.box(in.target); other || berr == nil && b.Worker != in.worker {
		err = s.store.dropIntent(in.id)
	} else {
		err = s.store.deleteBox(in.target, "removed: its create was cut off")
	}
	if err != nil {
		log.Printf("intents: %v", err)
	}
}

func (s *Server) settleMove(ctx context.Context, in intent, w *workerConn, reported *api.Box, destLost bool) (skip bool) {
	claimed := &api.Store{Prefix: in.Prefix, Owner: in.Owner}
	b, err := s.store.box(in.target)
	if err != nil && rpc.KindOf(err) != rpc.NotFound {
		return w != nil
	}
	found := err == nil
	if w == nil || destLost {
		// While the destination is offline, the box may be there.
		if destLost || !found {
			s.unclaim(ctx, claimed, in.Gen)
		}
		return false
	}
	switch {
	case found && b.Worker == w.id:
	// What w has may be another copy, which isn't this move's to remove.
	case reported != nil && reported.Owner != in.Owner:
	case reported != nil && found:
		sourceLost, err := s.workerLost(b.Worker)
		if err != nil {
			return true
		}
		if sourceLost || !reported.State.Sleeping() || reported.Generation != in.Gen {
			there := *reported
			there.Worker = w.id
			if err := s.store.recordMove(in, there); err != nil {
				log.Printf("intents: %v", err)
				return true
			}
			return false
		}
		fallthrough
	default:
		if reported != nil && !reported.State.Sleeping() {
			return false
		}
		// One not reported may still be restoring, which removal waits for.
		if !s.removeCopy(ctx, w, in.target) {
			return !found || b.Worker != w.id
		}
		s.unclaim(ctx, claimed, in.Gen)
		return true
	}
	s.unclaim(ctx, claimed, in.Gen)
	return false
}

// One used since it was moved isn't removed: reconcile keeps it as -returned.
func (s *Server) settleDeleteCopy(ctx context.Context, in intent, w *workerConn, reported *api.Box) (skip bool) {
	gone := reported == nil && w.id == in.worker
	if !gone {
		if reported == nil || !reported.State.Sleeping() || reported.Owner != in.Owner || reported.Generation != in.Gen {
			return false
		}
		if b, err := s.store.box(in.target); err == nil && b.Worker == w.id || !s.removeCopy(ctx, w, in.target) {
			return false
		}
	}
	if err := s.store.dropIntent(in.id); err != nil {
		log.Printf("intents: %v", err)
	}
	return !gone
}

// removeCopy removes a copy of box that a cut-off create or a move left on w. The
// worker does it once any boot or restore of the box there has ended.
func (s *Server) removeCopy(ctx context.Context, w *workerConn, box string) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := rpc.Call(ctx, w.sess, api.BoxRm, api.IDParams{ID: box}, nil); err != nil {
		log.Printf("worker %s: remove the copy of %s left there: %v", w.id, box, err)
		return false
	}
	log.Printf("worker %s: removed the copy of %s left there", w.id, box)
	return true
}
