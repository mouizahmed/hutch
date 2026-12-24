package server

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
)

// On a bucket with Object Lock, the lead also writes a head for each box
// snapshot it records: a small object, sealed with the environment's key and locked
// for retention.box_heads, named for the snapshot. A key holder can hide it but
// not delete it, so a restore still finds the box's newest snapshot when the
// lead's own record is older, as after it's restored from an old backup.

const headsPrefix = "heads/"

func headDir(boxPrefix string) string { return headsPrefix + boxPrefix }

// locker is the vault's bucket when it has Object Lock on, checked once.
func (v *vault) locker(ctx context.Context) bucket.Locker {
	v.lockMu.Lock()
	defer v.lockMu.Unlock()
	if !v.lockChecked {
		p, ok := v.bucket.(interface {
			Protection(context.Context) (bucket.Protection, error)
		})
		if !ok {
			v.lockChecked = true
		} else if prot, err := p.Protection(ctx); err == nil {
			v.lockChecked, v.locked = true, prot.ObjectLock
		} else if ctx.Err() == nil {
			v.lockChecked = true
		}
	}
	if !v.locked {
		return nil
	}
	l, _ := v.bucket.(bucket.Locker)
	return l
}

// recordSnapshot notes that the bucket has (owner, gen) of a box store: in the
// lead's database, and in a locked head when the bucket has Object Lock.
func (s *Server) recordSnapshot(ctx context.Context, st *api.Store, owner string, gen int) error {
	raised, err := s.store.raiseAnchor(st.Prefix, owner, gen)
	if err != nil || !raised {
		return err
	}
	s.recordUpload(time.Now().UTC())
	if st.Environment == "" {
		return nil
	}
	v := s.vault.Load()
	if v == nil {
		return nil
	}
	l := v.locker(ctx)
	if l == nil {
		return nil
	}
	cfg, err := s.settings()
	if err != nil {
		return err
	}
	name := durable.ManifestName(headDir(st.Prefix), owner, gen)
	sealed := s.master.EnvironmentKey(st.Environment).Seal(name, []byte("head"))
	// The snapshot is stored either way: a head that fails is logged, and the
	// next snapshot's head covers it.
	if err := l.PutLocked(ctx, name, sealed, time.Now().Add(cfg.Duration("retention.box_heads"))); err != nil {
		log.Printf("lock the head of %s: %v", st.Prefix, err)
	}
	return nil
}

// lockedHead is the newest snapshot a box store's locked heads name, hidden
// ones included, counting only heads sealed with its environment's key.
func (s *Server) lockedHead(ctx context.Context, st *api.Store) (owner string, gen int, ok bool, err error) {
	v := s.vault.Load()
	if v == nil || st.Environment == "" {
		return "", 0, false, nil
	}
	l := v.locker(ctx)
	if l == nil {
		return "", 0, false, nil
	}
	dir := headDir(st.Prefix) + "/"
	vs, err := l.Versions(ctx, dir)
	if err != nil {
		return "", 0, false, err
	}
	k := s.master.EnvironmentKey(st.Environment)
	for _, ver := range vs {
		if ver.Marker {
			continue
		}
		o, g, valid := durable.ParseManifestName(strings.TrimPrefix(ver.Key, dir))
		if !valid || !durable.Newer(o, g, owner, gen) {
			continue
		}
		data, err := l.GetVersion(ctx, ver.Key, ver.ID)
		if err != nil {
			return "", 0, false, err
		}
		if _, err := k.Open(ver.Key, data); err != nil {
			continue // not the lead's: written by someone else with the bucket's key
		}
		owner, gen, ok = o, g, true
	}
	return owner, gen, ok, nil
}

// pruneHeads deletes the heads no restore needs, once their retention has
// passed: a box's older than the lead's record of its newest, any not sealed with
// its environment's key, and all of a removed box's. Those still locked are left for
// a later collection.
func (s *Server) pruneHeads(ctx context.Context) {
	v := s.vault.Load()
	if v == nil {
		return
	}
	l := v.locker(ctx)
	if l == nil {
		return
	}
	st, err := s.bucketStore()
	if err != nil {
		return
	}
	vs, err := l.Versions(ctx, headsPrefix)
	if err != nil {
		log.Printf("gc: heads: %v", err)
		return
	}
	keys := map[string]*durable.Key{} // by environment prefix; nil: unknown
	keyOf := func(boxPrefix string) *durable.Key {
		parts := strings.Split(boxPrefix, "/")
		if len(parts) < 2 {
			return nil
		}
		k, seen := keys[parts[1]]
		if !seen {
			if id, err := st.GetObject(ctx, s.master.ServerKey(), durable.EnvironmentsPrefix+parts[1]+"/id"); err == nil {
				pk := s.master.EnvironmentKey(string(id))
				k = &pk
			}
			keys[parts[1]] = k
		}
		return k
	}
	for _, ver := range vs {
		i := strings.LastIndex(ver.Key, "/")
		if i < 0 {
			continue
		}
		boxPrefix := strings.TrimPrefix(ver.Key[:i], headsPrefix)
		aOwner, aGen, live, err := s.store.anchor(boxPrefix)
		if err != nil {
			return
		}
		keep := false
		if o, g, ok := durable.ParseManifestName(ver.Key[i+1:]); live && ok && !ver.Marker && !durable.Newer(aOwner, aGen, o, g) {
			// The record's own head, or a newer one: kept if it's the lead's.
			keep = true // unless it's shown not to be
			if k := keyOf(boxPrefix); k != nil {
				if data, err := l.GetVersion(ctx, ver.Key, ver.ID); err == nil {
					_, err := k.Open(ver.Key, data)
					keep = err == nil
				}
			}
		}
		if !keep {
			_ = l.DeleteVersion(ctx, ver.Key, ver.ID) // refused while locked
		}
	}
}
