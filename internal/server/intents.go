package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"slices"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// An intent is something begun on a machine or in the bucket and not yet
// recorded as finished. It's written before the first effect, and dropped, or
// turned into what's left to do, in the transaction that records the result.
// One that no operation of this process is running is settled here.

const (
	intentCreate   = "create"    // a box being set up, on worker
	intentOnCreate = "on_create" // set up and usable, its last step running
	intentMove     = "move"      // a box being restored on worker, at a new ownership number
	intentCopy     = "copy"      // a template version being copied to worker
	intentBuild    = "build"     // a version being built on worker for its class; target is the build
	intentPublish  = "publish"   // a build that was tried, becoming a template version on worker
	intentRemove   = "remove"    // a copy of a box to remove from worker (removals.go)
	intentPurge    = "purge"     // what the bucket has of a box, to delete
	intentMissing  = "missing"   // a box its machine didn't have any more, to look for in the bucket
)

type intent struct {
	id, kind, target, worker string
	created                  time.Time
	intentData
}

type intentData struct {
	Environment string `json:",omitempty"` // create: the box's, "" outside one; move, remove, publish: its storage namespace
	UID         string `json:",omitempty"` // create, remove, publish: the box's bucket ID
	Prefix      string `json:",omitempty"` // move, publish: the box's place in the bucket; purge: what goes
	Owner       string `json:",omitempty"` // move: the new number; remove, purge: the copy's
	Gen         int    `json:",omitempty"` // the generation moved, or published; remove, purge: only that one
	Creating    bool   `json:",omitempty"` // remove: only a box still being created
	Relocation  bool   `json:",omitempty"` // move: off a lost machine, whose copy may hold newer work
	Script      bool   `json:",omitempty"` // on_create: on-create.sh, else installing agents

	Publish *publishing `json:",omitempty"`
}

// publishing is the version a build becomes, or with Class the version it's that
// class's build of.
type publishing struct {
	api.Template
	Class, Agents, Params string    // api.Template leaves Agents out of its JSON
	Built                 time.Time // when the build that was tried was made
	Refreshes             int       // the version in use this is a refresh of, 0 for none
	renamed               bool      // its machine has it under its new name
}

func moveID(claimed *api.Store) string { return claimed.Prefix + " " + claimed.Owner }

func (in intent) payload() string {
	p, _ := json.Marshal(in.intentData)
	return string(p)
}

const intentSelect = `SELECT id, kind, target, worker_id, payload, created FROM intents`

func scanIntent(rows rowScanner) (in intent, err error) {
	var p string
	if err := rows.Scan(&in.id, &in.kind, &in.target, &in.worker, &p, &in.created); err != nil {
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

const intentInsert = `INSERT OR REPLACE INTO intents (id, kind, target, worker_id, payload, created) VALUES (?, ?, ?, ?, ?, ?)`

// putIntent is on disk when it returns, so that a power cut can't keep an
// effect and lose the record of it.
func (s *store) putIntent(in intent) error {
	err := s.onDisk(func(tx *sql.Tx) error { return in.begin(tx) })
	if err == nil {
		s.changed()
	}
	return err
}

// begin refuses a machine that was removed: its removal looks for what is begun
// there in the transaction that marks it, so one of the two always sees the other.
func (in intent) begin(tx *sql.Tx) error {
	var gone bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workers WHERE id = ? AND gone = 1)`, in.worker).Scan(&gone); err != nil {
		return err
	} else if gone {
		return rpc.Errorf(rpc.Conflict, "the machine chosen for %s was removed meanwhile: try again", in.target)
	}
	_, err := tx.Exec(intentInsert, in.id, in.kind, in.target, in.worker, in.payload(), time.Now().UTC())
	return err
}

// putCreate records that a box is about to be made, and takes its name: it fails
// when a box or another create has it, or, for a box someone names (own), when
// an environment's templates do.
func (s *store) putCreate(in intent, own bool) error {
	err := s.onDisk(func(tx *sql.Tx) error { return putCreateIn(tx, in, own) })
	if err == nil {
		s.changed()
	}
	return err
}

func putCreateIn(tx *sql.Tx, in intent, own bool) error {
	var box, begun, environment, gone bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM boxes WHERE id = ?1),
		EXISTS (SELECT 1 FROM intents WHERE target = ?1 AND kind IN (?3, ?4)),
		EXISTS (SELECT 1 FROM environments WHERE slug = ?2), EXISTS (`+environmentGone+`?5)`,
		in.target, slugTaking(in.target), intentCreate, intentOnCreate, in.Environment).
		Scan(&box, &begun, &environment, &gone); err != nil {
		return err
	}
	switch {
	case box:
		return rpc.Errorf(rpc.Conflict, "box %q already exists", in.target)
	case begun:
		return rpc.Errorf(rpc.Conflict, "%q is left from a create that was cut off: it's cleared once its machine is back", in.target)
	case gone:
		return errEnvironmentGone
	case own && environment:
		return errNameReserved(in.target, slugTaking(in.target))
	}
	return in.begin(tx)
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

func (s *store) dropIntentOnDisk(id string) error {
	_, err := s.execOnDisk(`DELETE FROM intents WHERE id = ?`, id)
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

// recordMove records that box b is where in moved it, and leaves its old copy to
// be removed. One on a lost machine is kept if it returns, as it may hold newer work,
// unless it's of a snapshot, which never changes.
func (s *store) recordMove(in intent, b api.Box) error {
	_, err := s.decide(func(tx *sql.Tx) ([]intent, error) {
		var from, owner string
		var lost, snapshot bool
		if err := tx.QueryRow(`SELECT worker_id, COALESCE(owner, ''), gone, COALESCE(kind, '') = '`+string(api.BoxSnapshot)+`' FROM boxes JOIN workers ON workers.id = worker_id
			LEFT JOIN box_meta ON box_id = boxes.id WHERE boxes.id = ?`, in.target).Scan(&from, &owner, &lost, &snapshot); err != nil {
			return nil, err
		} else if in.Relocation && !lost {
			return nil, rpc.Errorf(rpc.Conflict, "the lost machine of %s is back with it: try again", in.target)
		}
		if _, err := tx.Exec(putBoxSQL, putBoxArgs(false, b, b.Worker, time.Now().UTC())...); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE box_meta SET owner = ? WHERE box_id = ?`, in.Owner, in.target); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM intents WHERE id = ?`, in.id); err != nil || from == b.Worker || from == unknownMachine || in.Relocation && !snapshot {
			return nil, err
		}
		return []intent{in.moved(from, owner)}, nil
	})
	return err
}

// moved is the removal of the copy that a move left on worker, unused since.
func (in intent) moved(worker, owner string) intent {
	return intent{kind: intentRemove, target: in.target, worker: worker,
		intentData: intentData{Environment: in.Environment, UID: path.Base(in.Prefix), Owner: owner, Gen: in.Gen}}
}

// publishOf is the publish of box build under way.
func publishOf(q querier, build string) (intent, bool, error) {
	in, err := scanIntent(q.QueryRow(intentSelect+` WHERE kind = ? AND target = ?`, intentPublish, build))
	if errors.Is(err, sql.ErrNoRows) {
		return intent{}, false, nil
	}
	return in, err == nil, err
}

// unpublish gives up publish in, unless the version was recorded. It removes what may
// be left: the build under its new name, and what was uploaded of it. A build that
// was renamed is no longer there under its own.
func (in intent) unpublish(tx *sql.Tx) ([]intent, error) {
	if b, err := boxIn(tx, in.Publish.Box); err == nil && b.UID == in.UID {
		return nil, nil
	}
	res, err := tx.Exec(`DELETE FROM intents WHERE id = ?`, in.id)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 && !in.Publish.renamed {
		return nil, err
	}
	if _, err := boxIn(tx, in.target); err == nil && in.Publish.renamed {
		if err := deleteBoxIn(tx, in.target, "removed: it couldn't be published as "+in.Publish.Box); err != nil {
			return nil, err
		}
	}
	return in.unpublished(), nil
}

func (in intent) unpublished() []intent {
	return []intent{
		{kind: intentRemove, target: in.Publish.Box, worker: in.worker, intentData: intentData{Environment: in.Environment, UID: in.UID}},
		{kind: intentPurge, target: in.Publish.Box, intentData: intentData{Environment: in.Environment, Prefix: in.Prefix}},
	}
}

// underWay is the work this process does, by the ID of its intent, or of its own
// before it has one and where it has none.
type underWay struct {
	mu       sync.Mutex
	work     map[string]*work
	deleting map[string]bool // the environments being deleted, where nothing starts
}

type work struct {
	what, environment string
	stop              context.CancelCauseFunc // nil once it goes on to its end
	stopped           bool
	ended             chan struct{}
}

var errEnvironmentGoing = rpc.Errorf(rpc.Conflict, "its environment is being deleted")

// begin records work until end. The context it returns also ends when a delete of
// environment ("" for none) stops the work, which stopped says.
func (u *underWay) begin(ctx context.Context, id, what, environment string) (context.Context, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.deleting[environment] {
		return ctx, errEnvironmentGoing
	} else if u.work[id] != nil {
		return ctx, rpc.Errorf(rpc.Conflict, "%s is under way already", what)
	}
	ctx, stop := context.WithCancelCause(ctx)
	u.work[id] = &work{what: what, environment: environment, stop: stop, ended: make(chan struct{})}
	return ctx, nil
}

func (u *underWay) end(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if w := u.work[id]; w != nil {
		close(w.ended)
		delete(u.work, id)
	}
}

func (u *underWay) has(id string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.work[id] != nil
}

// keep has work go on to its end, unless it was stopped.
func (u *underWay) keep(id string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if w := u.work[id]; w != nil {
		if w.stopped {
			return errEnvironmentGoing
		}
		w.stop = nil
	}
	return nil
}

// stop refuses new work in environment until release, stops what there is, and
// waits for its end.
func (u *underWay) stop(ctx context.Context, environment string) (release func(), err error) {
	u.mu.Lock()
	if u.deleting[environment] {
		u.mu.Unlock()
		return nil, errEnvironmentGoing
	}
	u.deleting[environment] = true
	var stopping []*work
	for _, w := range u.work {
		if w.environment == environment {
			stopping = append(stopping, w)
			if w.stop != nil {
				w.stopped = true
				w.stop(errEnvironmentGoing)
			}
		}
	}
	u.mu.Unlock()
	release = func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		delete(u.deleting, environment)
	}
	for _, w := range stopping {
		select {
		case <-w.ended:
		case <-ctx.Done():
			release()
			return nil, fmt.Errorf("%s hasn't stopped: %w", w.what, context.Cause(ctx))
		}
	}
	return release, nil
}

// stopped is err, or why ctx was ended where a delete of the environment did it.
func stopped(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), errEnvironmentGoing) {
		return errEnvironmentGoing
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

// askLimit is how long a round of questions to the bucket may take: those left are
// asked in the next one.
var askLimit = 30 * time.Second

// settleLost settles what was cut off or lost and couldn't be settled as a machine
// connected: it waited for another machine, or for the bucket. It runs after each
// connection, as a machine is lost, and every minute.
func (s *Server) settleLost(ctx context.Context) {
	left, err := s.store.intents(intentPublish, intentCreate, intentMove, intentBuild, intentMissing)
	if err != nil {
		log.Printf("intents: %v", err)
		return
	}
	var ask []intent
	for _, in := range left {
		lost, err := s.workerLost(in.worker)
		w, away := s.worker(in.worker)
		if err != nil || !lost && away != nil || s.live.has(in.id) {
			continue
		}
		undecided := func(o intent) bool { return o.id == in.id }
		switch {
		case in.kind == intentMissing, in.kind == intentCreate && (lost || slices.ContainsFunc(w.unsettled, undecided)):
			ask = append(ask, in)
		case in.kind == intentMove && lost:
			s.settleMove(ctx, in, &workerConn{id: in.worker}, nil, false)
		case in.kind == intentMove:
			s.settleMove(ctx, in, w, w.reported, false)
		case lost:
			s.undo(in)
		}
	}
	s.finishRemovals(ctx)
	if len(ask) == 0 {
		return
	}
	s.asking.Lock()
	defer s.asking.Unlock()
	actx, cancel := context.WithTimeout(ctx, askLimit)
	defer cancel()
	for _, in := range ask {
		// Another round may have settled it.
		if now, found, err := s.store.intent(in.id); err != nil || !found || now.kind != in.kind {
			continue
		}
		settle := s.settleMissing
		if in.kind == intentCreate {
			settle = s.keepEnded
		}
		if kept, err := settle(actx, in); err != nil {
			log.Printf("%s of %s: the bucket is asked again in a minute: %v", in.kind, in.target, err)
		} else if !kept {
			s.giveUp(ctx, in)
		}
	}
}

// keepEnded keeps the box of create in, whose machine is lost or doesn't have it, if
// the lead only lost its record of the end: the box is on another machine by now, or
// the bucket has a backup of it from after. It's then asleep there, as any box of a
// lost machine.
func (s *Server) keepEnded(ctx context.Context, in intent) (bool, error) {
	if in.UID == "" || in.kind != intentCreate {
		return false, nil
	}
	if b, err := boxIn(s.store.writeDB, in.target); err == nil && b.UID == in.UID && b.Worker != in.worker {
		return true, s.store.dropIntent(in.id)
	}
	m, owner, gen, err := s.newest(ctx, s.boxStore(in.Environment, in.UID, ""))
	if err != nil || m == nil {
		return false, err
	} else if m.Box == nil {
		return false, fmt.Errorf("its backup %d doesn't say what box it is of", gen)
	} else if m.Box.Creating {
		return false, nil
	}
	_, err = s.store.decide(func(tx *sql.Tx) ([]intent, error) {
		res, err := tx.Exec(`DELETE FROM intents WHERE id = ?`, in.id)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return nil, err
		}
		b, err := boxIn(tx, in.target)
		if rpc.KindOf(err) == rpc.NotFound {
			b = api.Box{ID: in.target, Image: m.Box.Image, Created: m.Created}
		} else if err != nil || b.UID == in.UID && b.Worker != in.worker {
			return nil, err // that machine connected meanwhile
		}
		b.State, b.VCPUs, b.MemMiB, b.Class, b.Generation, b.Uploaded = api.BoxAsleep, m.Box.VCPUs, m.Box.MemMiB, m.Box.Class, gen, gen
		// Its machine's reports, which outrank this, are over.
		if _, err := tx.Exec(`UPDATE boxes SET rev = 0 WHERE id = ?`, b.ID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(putBoxSQL, putBoxArgs(false, b, in.worker, time.Now().UTC())...); err != nil {
			return nil, err
		}
		if b.UID == "" {
			kind := api.BoxWork
			if m.Box.Snapshot {
				kind = api.BoxSnapshot
			}
			if err := putMetaIn(tx, b.ID, boxMeta{environment: in.Environment, uid: in.UID, shared: m.Shared, kind: kind}); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(`UPDATE box_meta SET owner = ? WHERE box_id = ?`, owner, b.ID); err != nil {
			return nil, err
		}
		if err := writeBoxNetwork(tx, "INSERT OR IGNORE", b.ID, cmp.Or(m.Box.Egress, keys.EgressOpen), m.Box.Domains, m.Box.Allow, api.InboundProxy); err != nil {
			return nil, err
		}
		return nil, loseBoxIn(tx, b.ID, in.worker)
	})
	if err == nil {
		s.warnBox(in.target, io.Discard, "the lead lost its record of the end of this box's create, so the box may lack its logins, and its branch may not be shown")
	}
	return err == nil, err
}

// loseMissing puts the boxes the lead has on w, which has just connected with only
// those named here, on no known machine until settleMissing has asked the bucket: a lead
// restored from a backup may have missed that they moved, or were deleted.
func (s *Server) loseMissing(w *workerConn, here []api.Box) error {
	boxes, err := s.store.boxes()
	if err != nil || s.vault.Load() == nil {
		return err
	}
	for _, b := range boxes {
		if _, err := s.storeOf(b); err != nil || b.Worker != w.id || !b.Kind.Yours() || b.Creating == api.CreatingSetup ||
			slices.ContainsFunc(here, func(h api.Box) bool { return h.ID == b.ID }) {
			continue
		}
		if _, err := s.store.decide(func(tx *sql.Tx) ([]intent, error) {
			return []intent{{kind: intentMissing, target: b.ID, worker: unknownMachine}}, loseBoxIn(tx, b.ID, w.id)
		}); err != nil {
			return err
		}
	}
	return nil
}

// settleMissing keeps the box of in, which its machine didn't have any more, if the
// bucket has it: it's restored when used, unless a machine connects with it first. One
// with nothing there was deleted.
func (s *Server) settleMissing(ctx context.Context, in intent) (bool, error) {
	_, release, busy := s.tryHold(ctx, in.target, holdOpen, "being looked for")
	if busy != "" {
		return false, fmt.Errorf("it's %s", busy)
	}
	defer release()
	b, err := s.store.box(in.target)
	if rpc.KindOf(err) == rpc.NotFound || err == nil && b.Worker != unknownMachine {
		return true, s.store.dropIntent(in.id) // found, or deleted, meanwhile
	} else if err != nil {
		return false, err
	}
	store, err := s.storeOf(b)
	if err != nil {
		return false, err
	}
	stored, err := s.listBackups(ctx, store)
	if err != nil {
		return false, err
	}
	// A machine being taken in may have it.
	if !s.taking.TryLock() {
		return false, errors.New("a machine is connecting")
	}
	defer s.taking.Unlock()
	if len(stored) > 0 {
		s.store.event(b.ID, "lost", "its machine doesn't have it any more: it's restored from the bucket when used")
	} else if _, err := s.store.exec(`DELETE FROM boxes WHERE id = ? AND worker_id = ?`, b.ID, unknownMachine); err != nil {
		return false, err
	}
	return true, s.store.dropIntent(in.id)
}

// unknownMachine stands for the lost one that has a box the lead can't place.
const unknownMachine = "unknown"

// loseBoxIn records that box id was lost with worker, or if that isn't lost, with
// another machine.
func loseBoxIn(tx *sql.Tx, id, worker string) error {
	now := time.Now().UTC()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO workers (id, name, created, last_seen, gone) VALUES (?1, ?1, ?2, ?2, 1)`, unknownMachine, now); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE boxes SET state = ?, rev = 0, updated = ?, worker_id = (SELECT CASE gone WHEN 1 THEN id ELSE ? END FROM workers WHERE id = worker_id)
		WHERE id = ? AND worker_id = ?`, api.BoxAsleep, now, unknownMachine, id, worker)
	return err
}

// settlePublishes finishes the publishes that were cut off on machine w, which has
// just connected with boxes, and returns what it has now. It asks w rather than go
// by boxes: a rename asked for over its last connection may still be running. That
// operation may be too, and records the version once with this.
func (s *Server) settlePublishes(ctx context.Context, w *workerConn, boxes []api.Box) []api.Box {
	left, err := s.store.intents(intentPublish)
	if err != nil {
		log.Printf("intents: %v", err)
	}
	for _, in := range left {
		if in.worker != w.id {
			continue
		}
		b, err := s.finishPublish(ctx, w, in)
		if err != nil {
			log.Printf("publish %s: %v", in.Publish.Box, err)
		}
		if _, pending, perr := s.store.intent(in.id); err != nil && perr == nil && !pending && !in.Publish.renamed {
			continue
		}
		boxes = slices.DeleteFunc(slices.Clone(boxes), func(b api.Box) bool {
			return b.ID == in.target || b.ID == in.Publish.Box && b.UID == in.UID
		})
		if err == nil {
			boxes = append(boxes, b)
		}
	}
	return boxes
}

// settleConnected settles what waits on machine w, which has just connected with
// boxes and isn't yet taken in: what was cut off is decided, and what's to be
// removed is. It returns the boxes to leave out of what w has, and keeps in w
// the creates that only the bucket can settle.
func (s *Server) settleConnected(ctx context.Context, w *workerConn, boxes []api.Box) map[string]bool {
	out := map[string]bool{}
	here := func(box string) bool {
		b, err := boxIn(s.store.writeDB, box)
		return err == nil && b.Worker == w.id
	}
	left, err := s.store.intents(intentCreate, intentMove, intentBuild)
	if err != nil {
		log.Printf("intents: %v", err)
	}
	for _, in := range left {
		if in.worker != w.id {
			continue
		}
		live := s.live.has(in.id)
		if in.kind == intentBuild {
			if !live {
				s.undo(in)
			}
		} else if in.kind == intentCreate && !live {
			if !s.settleCreate(in, boxes) {
				w.unsettled = append(w.unsettled, in)
			}
		} else if live || !s.settleMove(ctx, in, w, boxes, false) {
			// A live create gives itself up.
			out[in.target] = !here(in.target)
		}
	}
	for _, b := range boxes {
		in, found, err := s.store.removalOf(w.id, b)
		// What only Hutch makes, and can make again, and the lead doesn't have there: a
		// lost machine's default template, or a build it lost the record of.
		if err == nil && !found && (isDefaultTemplate(b) || b.UID == "" && b.Creating != "") && !here(b.ID) {
			in = intent{kind: intentRemove, target: b.ID, worker: w.id, intentData: intentData{Environment: b.Environment, UID: b.UID, Owner: b.Owner}}
			_, err = s.store.decide(func(*sql.Tx) ([]intent, error) { return []intent{in}, nil })
			found = err == nil
		}
		if err != nil {
			log.Printf("intents: %v", err)
		}
		if !found {
			continue
		}
		out[b.ID] = true
		// A lost machine added again has the old one's copies, under a new ID.
		if in.worker != w.id {
			in.worker = w.id
			if err := s.store.updateIntent(in); err != nil {
				log.Printf("intents: %v", err)
			}
		}
	}
	// Those it didn't report too: it may still be starting or restoring one.
	going, err := s.store.intents(intentRemove)
	if err != nil {
		log.Printf("intents: %v", err)
	}
	going = slices.DeleteFunc(going, func(in intent) bool { return in.worker != w.id })
	s.carryOut(ctx, going, w)
	return out
}

// settleLater settles what settleConnected couldn't, once w takes calls. It waits for
// what holds the box of a move to it.
func (s *Server) settleLater(ctx context.Context, w *workerConn) {
	moves, err := s.store.intents(intentMove)
	if err != nil {
		log.Printf("intents: %v", err)
	}
	for _, in := range moves {
		if in.worker == w.id && !s.live.has(in.id) {
			s.settleMove(ctx, in, w, w.reported, true)
		}
	}
	s.settleLost(ctx)
}

// settleCreate decides a create that hutchd stopped during, on its machine's word:
// that clears its mark only once the create is recorded as ended, so a lead that
// lost that record to a power cut keeps the box. Without it there, the bucket decides
// (keepEnded), unless another has its name: then it was deleted since.
func (s *Server) settleCreate(in intent, boxes []api.Box) bool {
	i := slices.IndexFunc(boxes, func(b api.Box) bool { return b.ID == in.target })
	if i < 0 && in.UID != "" {
		return false
	} else if i >= 0 && boxes[i].UID == in.UID && boxes[i].Creating == "" {
		s.dropIntent(in.id)
	} else {
		s.undo(in)
	}
	return true
}

// settleMove decides a move to w that hutchd stopped during. A copy used there since is
// the box. Else the box is still where it was if that machine is connected, as then it
// has it, or used it since. If that machine is lost, or lost the box, the move had ended:
// a lead restored from a backup missed that. While it's only away, nothing is decided.
// wait has it wait for whatever holds the box; it says whether it could be decided.
func (s *Server) settleMove(ctx context.Context, in intent, w *workerConn, boxes []api.Box, wait bool) bool {
	if !wait {
		_, release, busy := s.tryHold(ctx, in.target, holdOpen, "being cleared up")
		if busy != "" {
			return false
		}
		defer release()
	} else if _, release, err := s.hold(ctx, in.target, holdOpen, "being cleared up", nil); err != nil {
		return false
	} else {
		defer release()
	}
	// Whatever held the box may have settled it.
	if _, found, err := s.store.intent(in.id); err != nil || !found {
		return err == nil
	}
	b, err := s.store.box(in.target)
	gone, gerr := s.workerLost(w.id)
	if err != nil && rpc.KindOf(err) != rpc.NotFound || gerr != nil {
		return false
	}
	i := slices.IndexFunc(boxes, func(b api.Box) bool { return b.ID == in.target && b.Owner == in.Owner })
	if err == nil && b.Worker != w.id && (i >= 0 || gone) && durable.OwnerLess(b.Owner, in.Owner) {
		lost, err := s.workerLost(b.Worker)
		if err != nil {
			return false
		}
		since := func(b api.Box) bool { return !b.State.Sleeping() || b.Generation != in.Gen }
		there, used := b, false
		there.State = api.BoxAsleep
		if i >= 0 {
			there, used = boxes[i], since(boxes[i])
		}
		_, away := s.worker(b.Worker)
		// It may have connected since b was read, without the box.
		if now, err := s.store.box(in.target); err != nil || now.Worker != b.Worker {
			return false
		}
		stayed := away == nil || !in.Relocation && since(b)
		if lost && !stayed || used && !in.Relocation {
			there.Worker = w.id
			if err := s.store.recordMove(in, there); err != nil {
				log.Printf("intents: %v", err)
				return false
			}
			return true
		} else if !stayed {
			return false
		}
	}
	s.undo(in)
	return true
}

// giveUp undoes what in began and carries out what that leaves to do.
func (s *Server) giveUp(ctx context.Context, in intent) {
	s.carryOut(ctx, s.undo(in), nil)
	s.live.end(in.id)
}

// undo gives up a create or a move, unless it was settled meanwhile: in its place
// go the removals of what it may have left on its machine and in the bucket.
func (s *Server) undo(in intent) []intent {
	left, err := s.store.decide(func(tx *sql.Tx) ([]intent, error) { return s.undoIn(tx, in) })
	if err != nil {
		log.Printf("intents: %v", err)
	}
	return left
}

// beingMade is the creates begun in environment and not ended.
func beingMade(q querier, environment string) ([]intent, error) {
	return queryAll(q, intentSelect+` WHERE kind = ? AND json_extract(payload, '$.Environment') = ?`,
		func(rows *sql.Rows) (intent, error) { return scanIntent(rows) }, intentCreate, environment)
}

// undoBuilds undoes the builds in an environment being deleted that were cut off.
func (s *Server) undoBuilds(tx *sql.Tx, environment string) (left []intent, err error) {
	begun, err := beingMade(tx, environment)
	for _, in := range begun {
		if in.UID != "" {
			return nil, errBoxesChanged
		}
		undone, err := s.undoIn(tx, in)
		if err != nil {
			return nil, err
		}
		left = append(left, undone...)
	}
	return left, err
}

func (s *Server) undoIn(tx *sql.Tx, in intent) ([]intent, error) {
	if in.kind == intentPublish {
		return in.unpublish(tx)
	}
	// A build being published is what that says it is, once it's settled.
	if _, publishing, err := publishOf(tx, in.target); err != nil || publishing {
		return nil, err
	}
	res, err := tx.Exec(`DELETE FROM intents WHERE id = ?`, in.id)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, err
	}
	if in.kind == intentMove {
		// Its copy of the manifest would outrank the box's own newer backups.
		return []intent{in.moved(in.worker, in.Owner), {kind: intentPurge, target: in.target,
			intentData: intentData{Prefix: in.Prefix, Owner: in.Owner, Gen: in.Gen}}}, nil
	}
	if b, err := boxIn(tx, in.target); err == nil && b.Worker == in.worker {
		if err := deleteBoxIn(tx, in.target, "removed: its create was cut off"); err != nil {
			return nil, err
		}
	}
	if err := markRemoved(tx, removedKey(in.UID, in.target)); err != nil {
		return nil, err
	}
	copied := intent{kind: intentRemove, target: in.target, worker: in.worker, intentData: intentData{UID: in.UID, Creating: in.kind == intentCreate}}
	store := s.boxStore(in.Environment, in.UID, "")
	if in.UID == "" || store == nil {
		return []intent{copied}, nil
	}
	copied.Environment = store.Environment
	return []intent{copied, s.purgeOf(in.target, store)}, nil
}
