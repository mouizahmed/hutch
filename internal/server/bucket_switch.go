package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/disk"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// How long after a switch changes stay paused for a restart that doesn't come.
var restartWait = time.Minute

// blockedError is why the bucket can't be changed or disconnected yet.
type blockedError []api.BucketBlocker

func (b blockedError) Error() string {
	lines := []string{"nothing was changed. First:"}
	for _, x := range b {
		lines = append(lines, fmt.Sprintf("  %s: %s", x.Name, x.Reason))
	}
	return strings.Join(lines, "\n")
}

// lockBucket takes bucketMu. After a switch this process still has the old
// bucket until the restart, and writing its details again would undo it.
func (s *Server) lockBucket() error {
	s.bucketMu.Lock()
	if s.switched.Load() != nil {
		s.bucketMu.Unlock()
		return rpc.Errorf(rpc.Conflict, "the bucket was just changed and hutchd is restarting: try again in a minute (if it didn't restart, restart it)")
	}
	return nil
}

func (s *Server) disconnectBucket(ctx context.Context) error {
	if err := s.lockBucket(); err != nil {
		return err
	}
	defer s.bucketMu.Unlock()
	v := s.vault.Load()
	if v == nil {
		return rpc.Errorf(rpc.Conflict, "%w", errNoBucket)
	}
	return s.switchBucket(ctx, v, nil)
}

// switchBucket points the machine at p's bucket, or with nil at none, under
// bucketMu. The restart drops what memory holds of the old one (forBucket).
func (s *Server) switchBucket(ctx context.Context, v *vault, p *api.BucketSetParams) error {
	if !s.gate.beginHandover() {
		return blockedError{{Kind: "handover", Name: "handover", Reason: "the lead is being handed to another machine: wait for it"}}
	}
	done := false
	defer func() {
		if !done {
			s.gate.endHandover()
		}
	}()
	if err := s.checkSwitch(ctx, p == nil); err != nil {
		return err
	}
	var next bucket.Config
	if p != nil {
		if p.Bucket.Name == v.cfg.Name && strings.TrimRight(p.Bucket.Endpoint, "/") == strings.TrimRight(v.cfg.Endpoint, "/") {
			return rpc.Errorf(rpc.Invalid, "that's the bucket the machine already uses")
		}
		_, st, cfg, err := s.newBucket(ctx, *p)
		if err != nil {
			return err
		}
		if err := s.resetBackup(ctx, st, cfg.ID); err != nil {
			return fmt.Errorf("first backup: %w", err)
		}
		next = cfg
	}
	cfg, err := s.settings()
	if err != nil {
		return err
	}
	if err := s.pause(cfg.Duration("machines.handover_timeout")); err != nil {
		return rpc.Errorf(rpc.Unavailable, "nothing was changed: %w", err)
	}
	defer func() {
		if !done {
			s.gate.setClosed(false)
		}
	}()
	// Again: something may have started since the first check.
	if err := s.checkSwitch(ctx, p == nil); err != nil {
		return err
	}
	s.retire(ctx, v.bucket, next.Name)
	// From here, what a machine says it uploaded was to the bucket left.
	s.switched.Store(&next)
	if p != nil {
		err = writeBucket(s.cfg.Dir, next)
	} else if err = s.store.resetForBucket("", nil); err == nil {
		// Reset now: a bucket from before IDs has the same one as none.
		err = disk.Remove(filepath.Join(s.cfg.Dir, "bucket.json"))
	}
	if err != nil {
		s.switched.Store(nil)
		if derr := v.bucket.Delete(ctx, api.RetiredKey); derr != nil {
			log.Printf("bucket %s: %s: %v", v.cfg.Name, api.RetiredKey, derr)
		}
		return err
	}
	done = true
	msg := "disconnected the bucket " + v.cfg.Name
	if p != nil {
		msg = fmt.Sprintf("changed the bucket from %s to %s", v.cfg.Name, next.Name)
	}
	s.store.event("", "bucket", msg)
	if s.cfg.Restart != nil {
		time.AfterFunc(time.Second, s.cfg.Restart) // after the answer
	}
	time.AfterFunc(restartWait, func() { s.gate.setClosed(false) })
	return nil
}

// retire leaves word in the old bucket, sealed so a leaked access key can't forge it.
func (s *Server) retire(ctx context.Context, b bucket.Bucket, next string) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	data, _ := json.Marshal(api.RetiredBucket{At: time.Now().UTC(), Bucket: next})
	if err := (&durable.Store{Bucket: b}).PutObject(ctx, s.master.ServerKey(), api.RetiredKey, data); err != nil {
		log.Printf("the old bucket doesn't say it was left: %v", err)
	}
}

// resetBackup backs up to st the database as it will be once reset for bucket id.
func (s *Server) resetBackup(ctx context.Context, st *durable.Store, id string) error {
	s.backupMu.Lock()
	defer s.backupMu.Unlock()
	tmp := filepath.Join(s.cfg.Dir, "switch.db")
	clean := func() {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			os.Remove(tmp + suffix)
		}
	}
	clean()
	defer clean()
	if err := s.store.copyTo(ctx, tmp); err != nil {
		return err
	}
	db, err := openStore(tmp, s.master.Derive("user-layer"))
	if err != nil {
		return err
	}
	if err := errors.Join(s.forBucket(db, id), db.close()); err != nil {
		return err
	}
	return s.putState(ctx, st, tmp, time.Now().UTC())
}

// versionOf names the template version that box is a build of.
func (s *store) versionOf(box string) (environment string, version int, err error) {
	err = s.readDB.QueryRow(`SELECT e.slug, v.version FROM (SELECT environment_id, version, box_id FROM templates
		UNION ALL SELECT environment_id, version, box_id FROM template_builds) v
		JOIN environments e ON e.id = v.environment_id WHERE v.box_id = ?`, box).Scan(&environment, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return box, 0, nil
	}
	return environment, version, err
}

// checkSwitch refuses, naming everything in the way of leaving this bucket.
func (s *Server) checkSwitch(ctx context.Context, disconnect bool) error {
	var found blockedError
	add := func(kind, name, reason string, args ...any) {
		found = append(found, api.BucketBlocker{Kind: kind, Name: name, Reason: fmt.Sprintf(reason, args...)})
	}
	// A version copied to a machine since its own was lost is that one's now.
	s.adoptVersions(context.WithoutCancel(ctx))
	ws, err := s.store.workers()
	if err != nil {
		return err
	}
	local := s.localID()
	lost := map[string]bool{unknownMachine: true}
	for _, w := range ws {
		if w.Gone {
			lost[w.ID] = true
			continue
		}
		if _, err := s.worker(w.ID); err != nil {
			add("machine", w.Name, "is offline: wait for it, or if it's gone for good, run hutch machine rm --lost %s", w.Name)
		} else if disconnect && w.ID != local {
			add("machine", w.Name, "a disconnected machine works alone: run hutch machine rm %s", w.Name)
		}
	}
	if disconnect {
		var until time.Time
		switch err := s.store.writeDB.QueryRow(`SELECT expires FROM link_tokens WHERE used IS NULL AND expires > ? ORDER BY expires DESC`, time.Now().UTC()).Scan(&until); {
		case err == nil:
			add("join_token", "join token", "an unused one could still add a machine: wait until %s", until.Local().Format(time.DateTime))
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	ops, err := s.store.ops(false, "")
	if err != nil {
		return err
	}
	for _, o := range ops {
		add("operation", o.ID, "a %s of %s is running: wait for it, or cancel it", o.Kind, o.Box)
	}
	s.movesMu.Lock()
	for id := range s.moves {
		add("move", id, "is moving: wait for it")
	}
	s.movesMu.Unlock()
	if s.gcMu.TryLock() {
		s.gcMu.Unlock()
	} else {
		add("cleanup", "bucket clean-up", "is running: wait for it")
	}
	only := map[string]bool{}
	boxes, err := s.store.boxes()
	if err != nil {
		return err
	}
	const gone = "is only in this bucket, as its machine was lost: "
	for _, b := range boxes {
		if !lost[b.Worker] || b.Kind == api.BoxDefault {
			continue
		}
		only[b.ID] = true
		switch b.Kind {
		case api.BoxVersion:
			env, version, err := s.store.versionOf(b.ID)
			if err != nil {
				return err
			}
			add("template_version", fmt.Sprintf("%s v%d", env, version), gone+"make a box from it to bring it back, or run hutch template rm %d --env %s", version, env)
		case api.BoxSnapshot:
			add("snapshot", b.ID, gone+"make a box from it to bring it back, or run hutch snapshot rm %s", b.ID)
		default:
			add("box", b.ID, gone+"use it once to bring it back, or run hutch rm %s", b.ID)
		}
	}
	left, err := s.store.intents()
	if err != nil {
		return err
	}
	for _, in := range left {
		// A purge is finished or dropped by the switch. A lost machine's copies
		// wait for it to come back, in either bucket.
		if in.kind == intentPurge || only[in.target] || (in.kind == intentRemove || in.kind == intentCopy) && lost[in.worker] {
			continue
		}
		add("pending", in.target, "its %s isn't finished: wait a minute and try again", strings.ReplaceAll(in.kind, "_", "-"))
	}
	if len(found) > 0 {
		return found
	}
	return nil
}
