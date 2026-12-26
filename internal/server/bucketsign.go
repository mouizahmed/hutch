package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/link"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Only the lead holds a key to the bucket that can write or delete. A linked
// worker reads through URLs the lead presigns, creates chunks of boxes it owns
// through presigned creates (or through the lead, when the bucket doesn't
// enforce them), and has the lead check and write its manifests.

const (
	// signTTL is how long presigned reads and chunk creates last.
	signTTL = 10 * time.Minute
	// accessTTL is how long a worker's heartbeat and lead record URLs last:
	// SigV4's longest. The lead sends new ones every accessRenew.
	accessTTL   = 7 * 24 * time.Hour
	accessRenew = 24 * time.Hour
	// leadTermsAhead is how many terms above the lead's a worker can read the
	// record of without the lead.
	leadTermsAhead = 16
	// maxSign bounds the requests one sign call asks for.
	maxSign = 2048
)

// presigner is a bucket that can presign requests: the real one, not a test's
// in-memory one.
type presigner interface {
	Presign(method, key string, header http.Header, expires time.Duration) string
	PresignList(prefix string, expires time.Duration) string
}

// creates reports whether the vault's bucket enforces presigned creates, probing
// it the first time it's asked.
func (v *vault) creates(ctx context.Context) bool {
	v.createsMu.Lock()
	defer v.createsMu.Unlock()
	if v.createsChecked {
		return v.createsOK
	}
	s3, ok := v.bucket.(*bucket.S3)
	if !ok {
		return false
	}
	err := bucket.CheckPresignedCreate(ctx, s3)
	if err != nil && ctx.Err() != nil {
		return false // try again next time
	}
	v.createsChecked, v.createsOK = true, err == nil
	if err != nil {
		log.Printf("bucket: workers' chunks go through this machine: %v", err)
	}
	return v.createsOK
}

// bucketURLs are a linked worker's heartbeat and lead record URLs, or nil when
// the bucket can't presign.
func (s *Server) bucketURLs(v *vault, workerID string) *bucket.URLs {
	ps, ok := v.bucket.(presigner)
	if !ok {
		return nil
	}
	var term int64
	if l, err := s.store.link(); err == nil && l != nil {
		term = l.term
	}
	u := &bucket.URLs{Gets: map[string]string{}, Puts: map[string]string{}, Lists: map[string]string{},
		Expires: time.Now().Add(accessTTL)}
	alive := link.AliveKey(workerID)
	u.Puts[alive] = ps.Presign(http.MethodPut, alive, nil, accessTTL)
	u.Lists[link.RecordPrefix] = ps.PresignList(link.RecordPrefix, accessTTL)
	for t := max(term, 1); t <= term+leadTermsAhead; t++ {
		k := link.RecordKey(t)
		u.Gets[k] = ps.Presign(http.MethodGet, k, nil, accessTTL)
	}
	return u
}

// renewBucketURLs sends linked workers new heartbeat and lead record URLs before
// theirs expire.
func (s *Server) renewBucketURLs(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(accessRenew):
		}
		s.mu.Lock()
		local := s.local
		s.mu.Unlock()
		for _, w := range s.connectedWorkers() {
			if w.id != local {
				s.sendWorkerSettings(ctx, w)
			}
		}
	}
}

// ownedStore checks that box is on the worker and stored at store, at the box's
// current ownership number, and returns that store.
func (s *Server) ownedStore(workerID, box string, store *api.Store) (*api.Store, error) {
	if store == nil {
		return nil, errors.New("no store given")
	}
	b, err := s.store.box(box)
	if err != nil {
		return nil, err
	}
	if b.Worker != workerID {
		return nil, fmt.Errorf("box %s isn't on this machine", box)
	}
	want, err := s.storeOf(b)
	if err != nil {
		return nil, err
	}
	if *want != *store {
		return nil, fmt.Errorf("box %s is stored at %s (owner %q) now, not %s (owner %q)", box, want.Prefix, want.Owner, store.Prefix, store.Owner)
	}
	return want, nil
}

// readable reports whether a worker hosting environments may read key: any chunk
// (useless without its environment's key), and the snapshots of those environments.
func (s *Server) readable(key string, environments map[string]bool) bool {
	if id, ok := strings.CutPrefix(key, "chunks/"); ok {
		return durable.ValidChunkID(id)
	}
	for p := range environments {
		prefix := s.environmentPrefix(p)
		if strings.HasPrefix(key, prefix+"/boxes/") || strings.HasPrefix(key, prefix+"/templates/") {
			return true
		}
	}
	return false
}

func (s *Server) bucketSign(ctx context.Context, workerID string, p api.BucketSignParams) (*bucket.URLs, error) {
	v := s.vault.Load()
	if v == nil {
		return nil, errNoBucket
	}
	ps, ok := v.bucket.(presigner)
	if !ok {
		return nil, errors.New("the bucket can't presign requests")
	}
	if len(p.Get)+len(p.Put) > maxSign {
		return nil, fmt.Errorf("at most %d requests per call", maxSign)
	}
	w, err := s.worker(workerID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	environments := make(map[string]bool, len(w.environments))
	for p := range w.environments {
		environments[p] = true
	}
	s.mu.Unlock()
	out := &bucket.URLs{Gets: map[string]string{}, Heads: map[string]string{}, Puts: map[string]string{}, Expires: time.Now().Add(signTTL)}
	for _, key := range p.Get {
		if !s.readable(key, environments) {
			return nil, rpc.Errorf(rpc.Forbidden, "%s isn't readable from this machine", key)
		}
		out.Gets[key] = ps.Presign(http.MethodGet, key, nil, signTTL)
		out.Heads[key] = ps.Presign(http.MethodHead, key, nil, signTTL)
	}
	if len(p.Put) == 0 {
		return out, nil
	}
	if _, err := s.ownedStore(workerID, p.Box, p.Store); err != nil {
		return nil, err
	}
	for _, id := range p.Put {
		if !durable.ValidChunkID(id) {
			return nil, fmt.Errorf("%q isn't a chunk id", id)
		}
	}
	if !v.creates(ctx) {
		return out, nil // the worker sends its chunks through bucketPut
	}
	create := http.Header{"If-None-Match": {"*"}}
	for _, id := range p.Put {
		key := durable.ChunkKey(id)
		out.Puts[key] = ps.Presign(http.MethodPut, key, create, signTTL)
	}
	return out, nil
}

// bucketPut writes a chunk or manifest of a box a worker owns.
func (s *Server) bucketPut(ctx context.Context, workerID string, p api.BucketPutParams) error {
	v := s.vault.Load()
	if v == nil {
		return errNoBucket
	}
	st, err := s.ownedStore(workerID, p.Box, &p.Store)
	if err != nil {
		return err
	}
	if !s.removals.enter(st.Prefix) {
		return fmt.Errorf("box %s is being removed", p.Box)
	}
	defer s.removals.leave(st.Prefix)
	k := s.master.EnvironmentKey(st.Environment)
	if id, ok := strings.CutPrefix(p.Key, "chunks/"); ok {
		if !durable.ValidChunkID(id) {
			return fmt.Errorf("%q isn't a chunk id", id)
		}
		if _, err := durable.OpenChunk(k, id, p.Data); err != nil {
			return fmt.Errorf("refused chunk %s: %w", id, err)
		}
		if err := v.bucket.Put(ctx, p.Key, p.Data, true); err != nil && !errors.Is(err, bucket.ErrExists) {
			return err
		}
		return nil
	}
	rest, ok := strings.CutPrefix(p.Key, st.Prefix+"/")
	owner, gen, valid := durable.ParseManifestName(rest)
	if !ok || !valid || owner != st.Owner || strings.Contains(rest, "/") {
		return fmt.Errorf("%s isn't a manifest of box %s at owner %q", p.Key, p.Box, st.Owner)
	}
	m, err := durable.OpenManifest(k, p.Key, p.Data)
	if err != nil {
		return fmt.Errorf("refused manifest %s: %w", p.Key, err)
	}
	// Which template a box shares is the lead's record, not the worker's word.
	if m.Shared != "" {
		if meta, err := s.store.meta(p.Box); err != nil || meta.shared != m.Shared {
			return fmt.Errorf("refused manifest %s: box %s doesn't share that template", p.Key, p.Box)
		}
	}
	ids := m.Chunks()
	if err := s.chunks.use(ids); err != nil {
		return err
	}
	defer s.chunks.release(ids)
	if err := s.chunks.check(ctx, v.bucket, st.Prefix, ids); err != nil {
		return fmt.Errorf("refused manifest %s: %w", p.Key, err)
	}
	err = v.bucket.Put(ctx, p.Key, p.Data, true)
	if errors.Is(err, bucket.ErrExists) && strings.HasPrefix(st.Prefix, s.environmentPrefix(st.Environment)+"/templates/") {
		// Other machines run a template version: it never changes. One stored by a
		// try the machine didn't record is as good as this.
		var have *durable.Manifest
		if have, err = (&durable.Store{Bucket: v.bucket}).GetManifest(ctx, k, p.Key); err != nil {
			return err
		}
		if !reflect.DeepEqual(have.Files, m.Files) {
			return fmt.Errorf("refused manifest %s: the template version is stored already, with other contents", p.Key)
		}
	} else if errors.Is(err, bucket.ErrExists) {
		// Left by a try the machine didn't record, so this one replaces it (see
		// worker.Upload). Only the newest: a machine can't undo older backups.
		if aOwner, aGen, ok, aerr := s.store.anchor(st.Prefix); aerr != nil || ok && durable.Newer(aOwner, aGen, owner, gen) {
			return errors.Join(fmt.Errorf("refused manifest %s: it's stored already, and so is a newer one", p.Key), aerr)
		}
		err = v.bucket.Put(ctx, p.Key, p.Data, false)
	}
	if err != nil {
		return err
	}
	s.recordUpload(time.Now().UTC())
	s.chunks.written(st.Prefix, ids)
	return s.recordSnapshot(ctx, st, owner, gen)
}

// removalGate keeps the lead from writing a box's manifests for its worker while
// the box is being removed: one written after the box's place in the bucket is
// deleted would be left there, under a namespace whose record may be gone too.
type removalGate struct {
	mu       sync.Mutex
	idle     *sync.Cond
	removing map[string]int // prefixes of boxes being removed
	writing  map[string]int // writes in flight, by prefix
}

// enter begins a write under prefix, unless its box is being removed.
func (g *removalGate) enter(prefix string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.removing[prefix] > 0 {
		return false
	}
	if g.writing == nil {
		g.writing = map[string]int{}
	}
	g.writing[prefix]++
	return true
}

func (g *removalGate) leave(prefix string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.writing[prefix]--; g.writing[prefix] <= 0 {
		delete(g.writing, prefix)
		if g.idle != nil {
			g.idle.Broadcast()
		}
	}
}

// close refuses writes under prefix from now on and waits for those in flight.
// The returned func lets them begin again.
func (g *removalGate) close(prefix string) func() {
	g.mu.Lock()
	if g.idle == nil {
		g.idle = sync.NewCond(&g.mu)
	}
	if g.removing == nil {
		g.removing = map[string]int{}
	}
	g.removing[prefix]++
	for g.writing[prefix] > 0 {
		g.idle.Wait()
	}
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		if g.removing[prefix]--; g.removing[prefix] <= 0 {
			delete(g.removing, prefix)
		}
		g.mu.Unlock()
	}
}

// chunkGuard keeps garbage collection from deleting a chunk a manifest the lead
// writes for a worker uses. Workers never rewrite a chunk, so the refresh that
// protects the lead's own uploads (durable.Store.Refresh) doesn't protect
// theirs. Instead the lead checks every chunk exists before writing a manifest,
// refuses one that uses a chunk a sweep is deleting, and a sweep spares the
// chunks of manifests being written, or written since it began, which it may
// not have read.
type chunkGuard struct {
	mu        sync.Mutex
	sweeping  bool
	inflight  map[string]int  // chunks of manifests being written
	recent    map[string]bool // chunks of manifests written during the sweep
	condemned map[string]bool // chunks the sweep is deleting
	// checked is, per box store prefix, the chunks of the last manifest written
	// for it: they exist and its manifest keeps them from GC, so the next
	// manifest's check skips them.
	checked map[string]map[string]bool
}

// start begins a sweep; call it before the sweep lists the bucket.
func (g *chunkGuard) start() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sweeping, g.recent, g.condemned = true, map[string]bool{}, nil
}

// condemn returns the chunks of ids the sweep may delete, and holds them as
// being deleted until stop.
func (g *chunkGuard) condemn(ids []string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.condemned = map[string]bool{}
	var out []string
	for _, id := range ids {
		if !g.recent[id] && g.inflight[id] == 0 {
			g.condemned[id] = true
			out = append(out, id)
		}
	}
	return out
}

func (g *chunkGuard) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sweeping, g.recent, g.condemned = false, nil, nil
	// A sweep may have deleted chunks of a manifest a later one would skip.
	g.checked = nil
}

// use claims ids for a manifest about to be written, until release: it fails
// when a sweep is deleting one, and otherwise keeps a sweep from starting to.
func (g *chunkGuard) use(ids []string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, id := range ids {
		if g.condemned[id] {
			return fmt.Errorf("chunk %s is being collected; upload it again", id)
		}
	}
	if g.inflight == nil {
		g.inflight = map[string]int{}
	}
	for _, id := range ids {
		g.inflight[id]++
		if g.sweeping {
			g.recent[id] = true
		}
	}
	return nil
}

// release ends use. A sweep that began meanwhile may have listed the bucket
// before the manifest was written, so it keeps sparing them.
func (g *chunkGuard) release(ids []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, id := range ids {
		if g.inflight[id]--; g.inflight[id] <= 0 {
			delete(g.inflight, id)
		}
		if g.sweeping {
			g.recent[id] = true
		}
	}
}

// check fails unless every chunk in ids is in the bucket.
func (g *chunkGuard) check(ctx context.Context, b bucket.Bucket, prefix string, ids []string) error {
	g.mu.Lock()
	known := g.checked[prefix]
	g.mu.Unlock()
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(16)
	seen := map[string]bool{}
	for _, id := range ids {
		if known[id] || seen[id] {
			continue
		}
		seen[id] = true
		eg.Go(func() error {
			if _, err := b.Head(ectx, durable.ChunkKey(id)); err != nil {
				return fmt.Errorf("chunk %s: %w", id, err)
			}
			return nil
		})
	}
	return eg.Wait()
}

// written records the chunks of a manifest the lead wrote under prefix.
func (g *chunkGuard) written(prefix string, ids []string) {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.checked == nil {
		g.checked = map[string]map[string]bool{}
	}
	g.checked[prefix] = set
}
