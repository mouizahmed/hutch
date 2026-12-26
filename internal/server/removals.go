package server

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A delete is decided in one transaction: the lead's rows go, and an intent is
// written for each machine that may have a copy and for what the bucket has.
// From then on it only has to happen: at once, when a machine connects, and
// every minute while anything is left.

// decide does write in one transaction, on disk when it returns, with the
// intents it leaves to be carried out.
func (s *store) decide(write func(tx *sql.Tx) ([]intent, error)) (left []intent, err error) {
	err = s.onDisk(func(tx *sql.Tx) (err error) {
		if left, err = write(tx); err != nil {
			return err
		}
		for i := range left {
			in := &left[i]
			in.id, in.created = in.kind+" "+randomHex(8), time.Now().UTC()
			if _, err := tx.Exec(intentInsert, in.id, in.kind, in.target, in.worker, in.payload(), in.created); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.maybePruneEvents()
	s.changed()
	return left, nil
}

// removal is what a machine is asked to remove.
func (in intent) removal() api.RemoveParams {
	return api.RemoveParams{ID: in.target, Environment: in.Environment, UID: in.UID, Owner: in.Owner, Gen: in.Gen, Creating: in.Creating}
}

// removalOf finds the removal that means b, as worker reports it, unless the lead
// has a box of that name there, made since. It's one of worker's own, or of a lost
// machine, which it may be under a new ID: then only the very copy meant, as others
// of the box may have been used since.
func (s *store) removalOf(worker string, b api.Box) (intent, bool, error) {
	left, err := queryAll(s.writeDB, intentSelect+` WHERE kind = ?1 AND target = ?2
		AND (worker_id = ?3 OR worker_id IN (SELECT id FROM workers WHERE gone = 1))
		AND NOT EXISTS (SELECT 1 FROM boxes WHERE id = ?2 AND worker_id = ?3)`,
		func(rows *sql.Rows) (intent, error) { return scanIntent(rows) }, intentRemove, b.ID, worker)
	i := slices.IndexFunc(left, func(in intent) bool {
		return in.removal().Means(b) && (in.worker == worker || in.UID != "" && in.UID == b.UID && in.Owner == b.Owner)
	})
	if err != nil || i < 0 {
		return intent{}, false, err
	}
	return left[i], true, nil
}

// copiesOf is a removal for each machine that may have a copy of box: its own, a
// version's other holders, and where it's being made, moved or copied to.
func copiesOf(tx *sql.Tx, box string, at *api.Store) ([]intent, error) {
	return queryAll(tx, `SELECT worker_id, '' FROM boxes WHERE id = ?1 UNION SELECT worker_id, '' FROM version_copies WHERE box_id = ?1
		UNION SELECT worker_id, COALESCE(json_extract(payload, '$.Owner'), '') FROM intents WHERE target = ?1 AND kind NOT IN (?2, ?3)`,
		func(rows *sql.Rows) (intent, error) {
			in := intent{kind: intentRemove, target: box}
			err := rows.Scan(&in.worker, &in.Owner)
			if at != nil {
				in.Environment, in.UID, in.Owner = at.Environment, path.Base(at.Prefix), cmp.Or(in.Owner, at.Owner)
			}
			return in, err
		}, box, intentRemove, intentPurge)
}

// names reports whether the object at key is what in, a purge or a move, is of.
func (in intent) names(key string) bool {
	if in.Gen > 0 {
		return key == durable.ManifestName(in.Prefix, in.Owner, in.Gen)
	}
	return strings.HasPrefix(key, in.Prefix+"/")
}

// purgeOf is the deletion of what the bucket has of box: its place there, or the
// whole of a namespace of its own.
func (s *Server) purgeOf(box string, at *api.Store) intent {
	prefix := at.Prefix
	if userEnvironment(at.Environment) == "" {
		prefix = s.environmentPrefix(at.Environment)
	}
	return intent{kind: intentPurge, target: box, intentData: intentData{Environment: at.Environment, Prefix: prefix}}
}

// purgeVersion leaves what the bucket has at a place of a version's build to be
// deleted, unless the lead has a box there.
func (s *store) purgeVersion(uid string, at *api.Store) error {
	_, err := s.decide(func(tx *sql.Tx) ([]intent, error) {
		var used bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM box_meta WHERE uid = ?)`, uid).Scan(&used); err != nil || used || uid == "" {
			return nil, err
		}
		return []intent{{kind: intentPurge, target: uid, intentData: intentData{Environment: at.Environment, Prefix: at.Prefix}}}, nil
	})
	return err
}

// removeBox deletes a box, for a caller with nobody to tell what's still to be freed.
func (s *Server) removeBox(ctx context.Context, id string) error {
	_, err := s.removeBoxes(ctx, []string{id}, nil)
	return err
}

// removeBoxes deletes boxes, with what else goes in the same transaction. It
// waits for their machines and the bucket, and says what is still to be freed.
func (s *Server) removeBoxes(ctx context.Context, ids []string, also func(*sql.Tx) ([]intent, error)) (still string, err error) {
	// In one order, so that two deletes never wait for each other.
	slices.Sort(ids)
	boxes := make([]api.Box, len(ids))
	stores := make([]*api.Store, len(ids))
	for i, id := range ids {
		var release func()
		if ctx, release, err = s.holdBox(ctx, id, errRemoved, holdRemove, "being deleted", nil); err != nil {
			return "", fmt.Errorf("what uses %s hasn't ended: %w", id, cmp.Or(context.Cause(ctx), err))
		}
		defer release()
		if boxes[i], err = s.store.box(id); err != nil {
			return "", err
		}
		stores[i], _ = s.storeOf(boxes[i])
	}
	// Once begun, it's decided, whether or not its caller waits.
	ctx = context.WithoutCancel(ctx)
	left, err := s.store.decide(func(tx *sql.Tx) (left []intent, err error) {
		for i, b := range boxes {
			copies, err := copiesOf(tx, b.ID, stores[i])
			if err != nil {
				return nil, err
			}
			left = append(left, copies...)
			if in, publishing, err := publishOf(tx, b.ID); err != nil {
				return nil, err
			} else if publishing {
				left = append(left, in.unpublished()...)
			}
			if stores[i] != nil {
				left = append(left, s.purgeOf(b.ID, stores[i]))
			}
			if err := deleteBoxIn(tx, b.ID, "removed"); err != nil {
				return nil, err
			}
		}
		if also == nil {
			return left, nil
		}
		more, err := also(tx)
		return append(left, more...), err
	})
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	for _, id := range ids {
		delete(s.threadStates, id)
		for k := range s.verifies {
			if strings.HasPrefix(k, id+"/") {
				delete(s.verifies, k)
			}
		}
	}
	s.mu.Unlock()
	return s.carryOut(ctx, left, nil), nil
}

// removeLimit is how long a machine, or the bucket, is waited for: what isn't done
// by then is tried again, and holds up nothing else.
var removeLimit = 20 * time.Second

// carryOut does removals and purges, over conn for a machine that isn't
// taken in yet, and says what is still to be done and when.
func (s *Server) carryOut(ctx context.Context, left []intent, conn *workerConn) string {
	// The bucket's have no worker.
	type lane struct {
		ctx  context.Context
		busy chan struct{}
	}
	lanes := map[string]lane{}
	done := make([]chan struct{}, len(left))
	for i, in := range left {
		done[i] = make(chan struct{})
		if _, ok := lanes[in.worker]; !ok {
			ctx, cancel := context.WithTimeout(ctx, removeLimit)
			defer cancel()
			lanes[in.worker] = lane{ctx, make(chan struct{}, 8)}
		}
	}
	still := make([]string, len(left))
	var wg sync.WaitGroup
	for i, in := range left {
		wg.Go(func() {
			defer close(done[i])
			for j, other := range left {
				if s.uploads(other, in) {
					<-done[j]
				}
			}
			l := lanes[in.worker]
			l.busy <- struct{}{}
			defer func() { <-l.busy }()
			if err := s.finishOne(l.ctx, in, conn); err != nil {
				log.Printf("%s of %s: %v", in.kind, in.target, err)
				if lost, lerr := s.workerLost(in.worker); in.kind == intentPurge || lerr != nil || !lost {
					still[i] = err.Error()
				}
			}
		})
	}
	wg.Wait()
	return strings.Join(slices.DeleteFunc(still, func(s string) bool { return s == "" }), "; ")
}

// uploads reports whether removal is of a copy that may still be written where
// purge deletes. Only the lead's own machine writes to the bucket itself, connected
// or not: for others the lead does, and no longer for a deleted box (writeGate).
func (s *Server) uploads(removal, purge intent) bool {
	return removal.kind == intentRemove && purge.kind == intentPurge && removal.worker == s.localID() &&
		purge.Environment != "" && removal.Environment == purge.Environment &&
		(purge.Prefix == s.environmentPrefix(purge.Environment) || removal.UID == path.Base(purge.Prefix))
}

// uploading is the machine that has yet to remove such a copy, or "".
func (s *Server) uploading(purge intent) (string, error) {
	left, err := s.store.intents(intentRemove)
	if i := slices.IndexFunc(left, func(in intent) bool { return s.uploads(in, purge) }); i >= 0 {
		return left[i].worker, err
	}
	return "", err
}

func (s *Server) notYet(in intent, err error) error {
	if in.kind == intentPurge {
		return fmt.Errorf("the bucket still has snapshots of %s (%w): deleting them is tried again every minute", in.target, err)
	}
	return fmt.Errorf("%s hasn't removed its copy of %s (%w): it's tried again every minute", s.workerName(in.worker), in.target, err)
}

func (s *Server) finishOne(ctx context.Context, in intent, conn *workerConn) error {
	// Whatever makes a box under this name there waits for this (clearName).
	unlock, err := s.finishing.lockContext(ctx, in.target+"@"+in.worker)
	if err != nil {
		return s.notYet(in, err)
	}
	defer unlock()
	if _, found, err := s.store.intent(in.id); err != nil || !found {
		return err
	}
	if in.kind == intentPublish {
		w, err := s.worker(in.worker)
		if err == nil {
			_, err = s.finishPublish(ctx, w, in)
		}
		return err
	}
	if in.kind == intentPurge {
		if in.Prefix == s.environmentPrefix(in.Environment) && userEnvironment(in.Environment) != "" {
			if err := os.RemoveAll(s.mirrorDir(in.Environment)); err != nil {
				return fmt.Errorf("the lead still has copies of the code of %s (%w): deleting them is tried again every minute", in.target, err)
			}
		}
		// A removed template's key stays with the machines: boxes made from it
		// still share its chunks.
		if in.Prefix == s.environmentPrefix(in.Environment) && !strings.HasPrefix(in.Environment, durable.SharedPrefix) {
			s.recorded.Delete(in.Environment)
			s.mu.Lock()
			for _, w := range s.workers {
				delete(w.environments, in.Environment)
			}
			s.mu.Unlock()
		}
		if first, err := s.uploading(in); err != nil {
			return err
		} else if first != "" {
			return fmt.Errorf("the bucket's snapshots of %s go once %s has removed its copy", in.target, s.workerName(first))
		}
		if err := s.purge(ctx, in); err != nil {
			return s.notYet(in, err)
		}
		return s.store.dropIntent(in.id)
	}
	w := conn
	if w == nil {
		if w, err = s.worker(in.worker); err != nil {
			return fmt.Errorf("%s is offline: its copy of %s is removed when it connects again", s.workerName(in.worker), in.target)
		}
	}
	// One the lead has there was made since.
	if b, err := boxIn(s.store.writeDB, in.target); err != nil || b.Worker != in.worker {
		if err := rpc.Call(ctx, w.sess, api.BoxRm, in.removal(), nil); err != nil {
			return s.notYet(in, err)
		}
	}
	return s.store.dropIntent(in.id)
}

// clearName finishes the removal of any earlier box called id on w, before
// another is put there.
func (s *Server) clearName(ctx context.Context, w *workerConn, id string) error {
	left, err := s.store.intents(intentRemove)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, removeLimit)
	defer cancel()
	for _, in := range left {
		if in.target == id && in.worker == w.id {
			if err := s.finishOne(ctx, in, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// finishRemovals tries again what is left of deletes, and of publishes, but for
// machines that are away.
func (s *Server) finishRemovals(ctx context.Context) {
	left, err := s.store.intents(intentRemove, intentPurge, intentPublish)
	if err != nil {
		log.Printf("intents: %v", err)
		return
	}
	left = slices.DeleteFunc(left, func(in intent) bool {
		_, err := s.worker(in.worker)
		return in.kind != intentPurge && err != nil
	})
	if len(left) == 0 || !s.gate.enter() {
		return
	}
	defer s.gate.leave()
	s.carryOut(ctx, left, nil)
}

func (s *Server) purge(ctx context.Context, in intent) error {
	if v := s.vault.Load(); in.Gen > 0 && v != nil {
		return v.bucket.Delete(ctx, durable.ManifestName(in.Prefix, in.Owner, in.Gen))
	} else if in.Gen > 0 {
		return nil
	}
	return s.deletePrefix(ctx, in.Prefix)
}

// deletePrefix deletes every object under prefix, an environment's ID last: the
// collection opens the others with it. Their chunks go at the next one.
func (s *Server) deletePrefix(ctx context.Context, prefix string) error {
	if err := s.store.dropAnchors(prefix); err != nil {
		return err
	}
	v := s.vault.Load()
	if v == nil {
		return nil
	}
	if err := s.writes.wait(ctx, prefix); err != nil {
		return err
	}
	objs, err := v.bucket.List(ctx, prefix+"/")
	if err != nil {
		return err
	}
	id := prefix + "/id"
	if i := slices.IndexFunc(objs, func(o bucket.Object) bool { return o.Key == id }); i >= 0 {
		objs = append(slices.Delete(objs, i, i+1), bucket.Object{Key: id})
	}
	for _, o := range objs {
		if err := v.bucket.Delete(ctx, o.Key); err != nil {
			return err
		}
	}
	return nil
}

// overdueRemovals describes what of a delete is still to be freed after a few
// minutes. A lost machine's copies are left out: they matter only if it returns.
func (s *Server) overdueRemovals(now time.Time) ([]string, error) {
	left, err := s.store.intents(intentRemove, intentPurge)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, in := range left {
		if now.Sub(in.created) < 5*time.Minute {
			continue
		}
		where := "the bucket"
		if in.kind == intentRemove {
			if lost, err := s.workerLost(in.worker); err == nil && lost {
				continue
			}
			where = s.workerName(in.worker)
		}
		out = append(out, fmt.Sprintf("%s on %s since %s", in.target, where, in.created.Format(time.DateTime)))
	}
	return out, nil
}
