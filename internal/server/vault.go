package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/disk"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/link"
	"github.com/mouizahmed/hutch/internal/rpc"
)

var errNoBucket = errors.New("the machine has no bucket: hutch machine bucket")

var errNoBackup = errors.New("the bucket has no backup of it")

var errRolledBack = errors.New("newer backups of it were deleted from the bucket")

// It never leaves the server except wrapped by the recovery passphrase.
func loadMaster(dir string) (durable.Key, error) {
	path := filepath.Join(dir, "master.key")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		k := durable.NewKey()
		return k, disk.Write(path, k[:], 0o600)
	}
	if err != nil {
		return durable.Key{}, err
	}
	return durable.ParseKey(data)
}

func loadBucket(dir string) (bucket.Bucket, *bucket.Config, error) {
	data, err := os.ReadFile(filepath.Join(dir, "bucket.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var cfg bucket.Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, nil, fmt.Errorf("bucket.json: %w", err)
	}
	b, err := bucket.New(cfg)
	return b, &cfg, err
}

func writeBucket(dir string, cfg bucket.Config) error {
	data, _ := json.MarshalIndent(cfg, "", "  ")
	return disk.Write(filepath.Join(dir, "bucket.json"), data, 0o600)
}

type vault struct {
	bucket bucket.Bucket
	cfg    bucket.Config
	// Whether the bucket enforces presigned creates (vault.creates).
	createsMu                 sync.Mutex
	createsChecked, createsOK bool
	// Whether the bucket has Object Lock on (vault.locker).
	lockMu              sync.Mutex
	lockChecked, locked bool
}

func (s *Server) bucketStore() (*durable.Store, error) {
	v := s.vault.Load()
	if v == nil {
		return nil, errNoBucket
	}
	return s.storeOn(v.bucket)
}

func (s *Server) storeOn(b bucket.Bucket) (*durable.Store, error) {
	cfg, err := s.settings()
	if err != nil {
		return nil, err
	}
	return &durable.Store{Bucket: b, Refresh: cfg.Duration("gc.grace") / 2}, nil
}

func (s *Server) environmentPrefix(environment string) string {
	return s.master.EnvironmentPrefix(environment)
}

// boxNSPrefix starts the storage namespace of a box outside an environment. An environment
// ID never has it, so a namespace can't collide with an environment.
const boxNSPrefix = "box:"

// storageNS is the namespace a box's backups are sealed and stored under: its
// environment, or for a box outside an environment a namespace of its own, so a worker
// hosting it can't read other boxes' backups. It's empty for a box that has
// neither, which isn't stored yet.
func storageNS(environment, uid string) string {
	switch {
	case environment != "":
		return environment
	case uid != "":
		return boxNSPrefix + uid
	}
	return ""
}

// templateStore is where a default template with this bucket ID is stored: a
// namespace of its own, which the boxes made from it share chunks with. Every
// build is a new one.
func (s *Server) templateStore(uid string) *api.Store {
	ns := durable.SharedPrefix + uid
	return &api.Store{Environment: ns, Prefix: s.environmentPrefix(ns) + "/boxes/" + uid}
}

func boxNamespace(kind api.BoxKind, environment, uid string) string {
	if kind == api.BoxDefault && uid != "" {
		return durable.SharedPrefix + uid
	}
	return storageNS(environment, uid)
}

func (s *Server) sharedBy(id string) (string, error) {
	m, err := s.store.meta(id)
	if err == nil && m.kind == api.BoxDefault && m.uid != "" {
		return durable.SharedPrefix + m.uid, nil
	}
	return m.shared, err
}

func (s *Server) templateRecorded(ns string) bool {
	boxes, err := s.store.boxes()
	return err != nil || slices.ContainsFunc(boxes, func(b api.Box) bool {
		if boxNamespace(b.Kind, b.Environment, b.UID) != ns {
			return false
		}
		lost, err := s.workerLost(b.Worker)
		return err != nil || !lost
	})
}

// Empty for a box outside an environment.
func userEnvironment(ns string) string {
	if strings.HasPrefix(ns, boxNSPrefix) || strings.HasPrefix(ns, durable.SharedPrefix) {
		return ""
	}
	return ns
}

// nil for a box with neither an environment nor a bucket ID.
func (s *Server) boxStore(environment, uid, owner string) *api.Store {
	ns := storageNS(environment, uid)
	if ns == "" {
		return nil
	}
	return &api.Store{Environment: ns, Prefix: s.environmentPrefix(ns) + "/boxes/" + uid, Owner: owner}
}

// Its number isn't enough: a lead restored from an older backup uses it again.
func (s *Server) versionStore(environment, uid string) *api.Store {
	return &api.Store{Environment: environment, Prefix: s.environmentPrefix(environment) + "/templates/" + uid}
}

// environmentRecord writes an environment's ID, sealed, under its prefix, so garbage
// collection can find the key to its manifests from the bucket alone.
func (s *Server) environmentRecord(ctx context.Context, environment string) {
	if _, done := s.recorded.Load(environment); done {
		return
	}
	st, err := s.bucketStore()
	if err != nil {
		return
	}
	if err := st.PutObject(ctx, s.master.ServerKey(), s.environmentPrefix(environment)+"/id", []byte(environment)); err != nil {
		log.Printf("environment record %s: %v", environment, err)
		return
	}
	s.recorded.Store(environment, true)
}

func longEnough(passphrase string) error {
	if len(passphrase) < api.MinPassphrase {
		return rpc.Errorf(rpc.Invalid, "the recovery passphrase needs at least %d characters", api.MinPassphrase)
	}
	return nil
}

func (s *Server) setBucket(ctx context.Context, p api.BucketSetParams) error {
	if err := s.lockBucket(); err != nil {
		return err
	}
	defer s.bucketMu.Unlock()
	if v := s.vault.Load(); v != nil {
		if !p.Replace {
			return rpc.Errorf(rpc.Conflict, "the machine already has a bucket: to use another, change the bucket")
		}
		return s.switchBucket(ctx, v, &p)
	}
	b, st, cfg, err := s.newBucket(ctx, p)
	if err != nil {
		return err
	}
	if err := s.store.resetForBucket(cfg.ID, nil); err != nil {
		return err
	}
	s.backupMu.Lock()
	err = s.backupTo(ctx, st)
	s.backupMu.Unlock()
	if err != nil {
		return fmt.Errorf("first backup: %w", err)
	}
	if err := writeBucket(s.cfg.Dir, cfg); err != nil {
		return err
	}
	s.vault.Store(&vault{bucket: b, cfg: cfg})
	for _, w := range s.connectedWorkers() {
		s.sendWorkerSettings(context.WithoutCancel(ctx), w)
	}
	log.Printf("bucket %s initialized", p.Bucket.Name)
	return nil
}

// newBucket checks p's bucket and writes the machine's keys to it. The machine
// doesn't use it yet.
func (s *Server) newBucket(ctx context.Context, p api.BucketSetParams) (b bucket.Bucket, st *durable.Store, cfg bucket.Config, err error) {
	if err = longEnough(p.Passphrase); err != nil {
		return
	}
	if b, err = bucket.New(p.Bucket); err == nil {
		err = checkBucket(ctx, b)
	}
	if err != nil {
		err = rpc.Errorf(rpc.Invalid, "%w", err)
		return
	}
	haveKeys, err := s.checkUnused(ctx, b, p.Passphrase)
	if err != nil {
		err = rpc.Errorf(rpc.Invalid, "%w", err)
		return
	}
	// This machine changes only once the bucket holds a backup of it.
	// server/master is written first: a retry knows its own setup by it.
	if !haveKeys {
		if err = b.Put(ctx, "server/master", durable.Wrap(s.master, p.Passphrase).Marshal(), true); err != nil {
			err = fmt.Errorf("writing the machine's keys to the bucket: %w", err)
			return
		}
	}
	if st, err = s.storeOn(b); err != nil {
		return
	}
	if err = st.Init(ctx); err != nil {
		return
	}
	cfg = p.Bucket
	cfg.ID = randomHex(8)
	return
}

func (s *Server) bucketID() string {
	// Not after a change: the restart's reset has yet to note what the old bucket has.
	if next := s.switched.Load(); next != nil && next.Name == "" {
		return ""
	}
	if v := s.vault.Load(); v != nil {
		return v.cfg.ID
	}
	return ""
}

// fromWorker is applied to every box a machine sends: what it uploaded to another
// bucket isn't in this one.
func (s *Server) fromWorker(b *api.Box) {
	// A disconnected machine has nothing in a bucket, also when the one it left
	// had no ID.
	if id := s.bucketID(); b.Bucket != id || id == "" && s.store.hadBucket() {
		b.Uploaded = 0
	}
	b.Bucket = ""
}

func (s *Server) forBucket(db *store, id string) error {
	if have, err := db.bucketID(); err != nil || have == id {
		return err
	}
	purges, err := db.intents(intentPurge)
	if err != nil {
		return err
	}
	removals, err := db.intents(intentRemove)
	if err != nil {
		return err
	}
	var done []string
	for _, purge := range purges {
		// Kept while this machine has a copy to remove, which it could upload first.
		if err := s.purgeLocal(purge); err != nil {
			log.Printf("purge of %s: %v", purge.target, err)
		} else if !slices.ContainsFunc(removals, func(r intent) bool { return s.uploads(r, purge) }) {
			done = append(done, purge.id)
		}
	}
	return db.resetForBucket(id, done)
}

// checkBucket tries everything Hutch does to a bucket on one object, so that a
// missing permission or feature is named before anything depends on it.
func checkBucket(ctx context.Context, b bucket.Bucket) error {
	if _, err := b.List(ctx, "probe/"); err != nil {
		return fmt.Errorf("listing the bucket failed (check the access key and secret key, and that the key has permission to list): %w", err)
	}
	probe := "probe/" + randomHex(8)
	if err := b.Put(ctx, probe, []byte("probe"), true); err != nil {
		return fmt.Errorf("writing to the bucket failed (the key needs permission to write): %w", err)
	}
	defer b.Delete(ctx, probe)
	switch err := b.Put(ctx, probe, []byte("probe"), true); {
	case err == nil:
		return errors.New("the bucket doesn't support conditional writes (If-None-Match); Hutch needs them")
	case !errors.Is(err, bucket.ErrExists):
		return fmt.Errorf("the bucket doesn't support conditional writes (If-None-Match); Hutch needs them: %w", err)
	}
	_, obj, err := b.Fetch(ctx, probe)
	if err != nil {
		return fmt.Errorf("reading from the bucket failed (the key needs permission to read): %w", err)
	}
	const noDelete = "deleting from the bucket failed (the key needs permission to delete, and the bucket conditional deletes, If-Match): %w"
	switch err := b.DeleteIfMatch(ctx, probe, `"00000000000000000000000000000000"`); {
	case err == nil:
		return errors.New("the bucket doesn't support conditional deletes (If-Match); Hutch needs them")
	case !errors.Is(err, bucket.ErrChanged):
		return fmt.Errorf(noDelete, err)
	}
	if err := b.DeleteIfMatch(ctx, probe, obj.ETag); err != nil {
		return fmt.Errorf(noDelete, err)
	}
	return nil
}

// checkUnused refuses a bucket with anything in it, since clean-up deletes what
// this machine doesn't use. The one exception is a setup of this machine's that
// was cut off: haveKeys then says its server/master is there already.
func (s *Server) checkUnused(ctx context.Context, b bucket.Bucket, passphrase string) (haveKeys bool, err error) {
	if l := (&vault{bucket: b}).locker(ctx); l != nil {
		heads, err := l.Versions(ctx, headsPrefix)
		if err != nil {
			return false, fmt.Errorf("listing the locked bucket's versions failed (the key needs permission to list them): %w", err)
		}
		if len(heads) > 0 {
			return false, errors.New("this bucket holds locked records of earlier backups (heads/): use a new bucket")
		}
	}
	objs, err := b.List(ctx, "")
	if err != nil {
		return false, fmt.Errorf("listing the bucket failed (the key needs permission to list): %w", err)
	}
	var setup, other bool
	for _, o := range objs {
		switch {
		case o.Key == "server/master":
			haveKeys = true
		case o.Key == "format" || strings.HasPrefix(o.Key, "chunks/") || strings.HasPrefix(o.Key, "server/backups/"):
			setup = true
		case !strings.HasPrefix(o.Key, "probe/"):
			other = true
		}
	}
	if !haveKeys {
		if setup || other {
			return false, errors.New("this bucket isn't empty, and Hutch's clean-up could delete what's in it: empty it, or use another empty bucket")
		}
		return false, nil
	}
	data, err := b.Get(ctx, "server/master")
	if err != nil {
		return false, fmt.Errorf("reading the keys already in the bucket: %w", err)
	}
	var r durable.Recovery
	if err := json.Unmarshal(data, &r); err != nil {
		return false, fmt.Errorf("the keys already in the bucket can't be read: use an empty bucket: %w", err)
	}
	master, err := r.Unwrap(passphrase)
	switch {
	case err != nil:
		return false, fmt.Errorf("this bucket holds a Hutch machine's keys, and they don't open with this passphrase. If setting up this machine was cut off, try again with the passphrase you typed then; otherwise use an empty bucket: %w", err)
	case master != s.master:
		return false, errors.New("this bucket holds another Hutch machine's backups: to bring that machine back, run hutch machine restore <ssh-host> with a fresh machine; otherwise use an empty bucket")
	case other:
		return false, errors.New("this bucket holds more of this machine's backups than a cut-off setup leaves, or other things: use an empty bucket, so none of it is deleted")
	}
	return true, nil
}

func (s *Server) connectedWorkers() []*workerConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*workerConn, 0, len(s.workers))
	for _, w := range s.workers {
		out = append(out, w)
	}
	return out
}

func (s *Server) backupLoop(ctx context.Context) {
	last := int64(-1)
	interval := func() time.Duration {
		if cfg, err := s.settings(); err == nil {
			return cfg.Duration("backup.interval")
		}
		return time.Minute
	}
	s.recur(ctx, s.backupNow, interval(), func() time.Duration {
		if s.vault.Load() == nil {
			return interval()
		}
		n, err := s.store.changes()
		if err != nil || n == last {
			return interval()
		}
		if err := s.backup(ctx); err != nil {
			log.Printf("backup: %v", err)
			s.store.event("", "backup", "failed: "+err.Error())
		} else {
			last = n
		}
		return interval()
	})
}

func (s *Server) backup(ctx context.Context) error {
	s.backupMu.Lock()
	defer s.backupMu.Unlock()
	if err := s.checkLead(ctx); err != nil {
		return err
	}
	st, err := s.bucketStore()
	if err != nil {
		return err
	}
	return s.backupTo(ctx, st)
}

// backupTo is backup to st, which the machine may not use yet. The caller holds
// backupMu.
func (s *Server) backupTo(ctx context.Context, st *durable.Store) error {
	changes, _ := s.store.changes()
	tmp := filepath.Join(s.cfg.Dir, "backup.db")
	os.Remove(tmp)
	defer os.Remove(tmp)
	if err := s.store.copyTo(ctx, tmp); err != nil {
		return err
	}
	now := time.Now().UTC()
	if err := s.putState(ctx, st, tmp, now); err != nil {
		return err
	}
	s.lastBackup, s.backedUp = now, changes
	if now.After(s.lastUpload) {
		s.lastUpload = now
	}
	cfg, err := s.settings()
	if err != nil {
		return err
	}
	return pruneBackups(ctx, st.Bucket, now, cfg.Duration("retention.backups"))
}

// putState writes the database copy at path to st as a state backup taken now.
func (s *Server) putState(ctx context.Context, st *durable.Store, path string, now time.Time) error {
	m := &durable.Manifest{Created: now, Files: map[string]*durable.File{}}
	k := s.master.ServerKey()
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err == nil {
		m.Files["hutch.db"], _, err = st.PutFile(ctx, k, f, fi.Size(), nil, nil)
	}
	f.Close()
	if err != nil {
		return err
	}
	return st.PutManifest(ctx, k, backupName(s.store.term(), now), m)
}

func pruneBackups(ctx context.Context, b bucket.Bucket, now time.Time, keep time.Duration) error {
	objs, err := b.List(ctx, "server/backups/")
	if err != nil {
		return err
	}
	sort.Slice(objs, func(i, j int) bool { return newerBackup(objs[i].Key, objs[j].Key) })
	seen := map[string]bool{}
	for i, o := range objs {
		_, t, ok := parseBackup(o.Key)
		if !ok {
			continue
		}
		age := now.Sub(t)
		var slot string
		switch {
		case i == 0 || age < time.Hour:
			continue
		case age < 24*time.Hour:
			slot = t.Format("2006-01-02T15")
		case age < keep:
			slot = t.Format("2006-01-02")
		}
		if slot != "" && !seen[slot] {
			seen[slot] = true
			continue
		}
		if err := b.Delete(ctx, o.Key); err != nil {
			return err
		}
	}
	return nil
}

// Restore recovers a server's data directory from its bucket: the master key with
// the recovery passphrase, then the newest backup. It returns when that backup was taken.
// With address, the machine it restores onto is a worker being promoted:
// other machines dial it at address.
func Restore(ctx context.Context, dir string, cfg bucket.Config, passphrase, address string) (time.Time, error) {
	if _, err := os.Stat(filepath.Join(dir, "hutch.db")); err == nil {
		return time.Time{}, fmt.Errorf("%s already holds a machine's state", dir)
	}
	b, err := bucket.New(cfg)
	if err != nil {
		return time.Time{}, err
	}
	return restoreFromBucket(ctx, dir, cfg, passphrase, address, b)
}

func restoreFromBucket(ctx context.Context, dir string, cfg bucket.Config, passphrase, address string, b bucket.Bucket) (time.Time, error) {
	st := &durable.Store{Bucket: b}
	if err := st.CheckFormat(ctx); err != nil {
		return time.Time{}, err
	}
	data, err := b.Get(ctx, "server/master")
	if err != nil {
		return time.Time{}, fmt.Errorf("no Hutch machine in this bucket: %w", err)
	}
	var r durable.Recovery
	if err := json.Unmarshal(data, &r); err != nil {
		return time.Time{}, err
	}
	master, err := r.Unwrap(passphrase)
	if err != nil {
		return time.Time{}, err
	}
	objs, err := b.List(ctx, "server/backups/")
	if err != nil {
		return time.Time{}, err
	}
	if len(objs) == 0 {
		return time.Time{}, errors.New("the bucket has no backups")
	}
	// The newest backup of the highest term: a stale lead's later ones lose.
	sort.Slice(objs, func(i, j int) bool { return newerBackup(objs[i].Key, objs[j].Key) })
	m, err := st.GetManifest(ctx, master.ServerKey(), objs[0].Key)
	if err != nil {
		return time.Time{}, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return time.Time{}, err
	}
	stage, err := os.MkdirTemp(dir, ".hutch-restore-")
	if err != nil {
		return time.Time{}, err
	}
	defer os.RemoveAll(stage)
	for name, file := range m.Files {
		f, err := os.OpenFile(filepath.Join(stage, filepath.Base(name)), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return time.Time{}, err
		}
		err = st.GetFile(ctx, master.ServerKey(), file, f)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("restore %s: %w", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(stage, "master.key"), master[:], 0o600); err != nil {
		return time.Time{}, err
	}
	// This is a new machine: the old one's boxes restore here from the bucket.
	// Linked workers keep theirs. It leads at a term of its own, above the
	// highest in the bucket, which it claims when it starts.
	dbPath := filepath.Join(stage, "hutch.db")
	db, err := openStore(dbPath, master.Derive("user-layer"))
	if err != nil {
		return time.Time{}, err
	}
	err = restored(ctx, db, b, address)
	if err == nil {
		// Another ID would drop the rollback records and upload every box again.
		cfg.ID, err = db.bucketID()
	}
	closeErr := db.close()
	if err != nil {
		return time.Time{}, err
	}
	if closeErr != nil {
		return time.Time{}, closeErr
	}
	if err := writeBucket(stage, cfg); err != nil {
		return time.Time{}, err
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		return time.Time{}, err
	}
	if err := disk.SyncOne(dbPath); err != nil {
		return time.Time{}, err
	}
	for _, name := range []string{"master.key", "bucket.json"} {
		if err := disk.Rename(filepath.Join(stage, name), filepath.Join(dir, name)); err != nil {
			return time.Time{}, err
		}
	}
	// Publish the database last: its presence makes a retry refuse the directory.
	// A hard link publishes it atomically without replacing a database created meanwhile.
	if err := os.Link(dbPath, filepath.Join(dir, "hutch.db")); err != nil {
		return time.Time{}, err
	}
	return m.Created, disk.SyncOne(dir)
}

func (s *Server) recordUpload(at time.Time) {
	if at.IsZero() {
		return
	}
	s.backupMu.Lock()
	if at.After(s.lastUpload) {
		s.lastUpload = at
	}
	s.backupMu.Unlock()
}

func bucketProvider(endpoint string) string {
	if strings.TrimSpace(endpoint) == "" {
		return "AWS S3"
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "S3-compatible"
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case strings.HasSuffix(host, ".r2.cloudflarestorage.com"):
		return "Cloudflare R2"
	case strings.HasSuffix(host, ".backblazeb2.com"):
		return "Backblaze B2"
	case strings.HasSuffix(host, ".your-objectstorage.com"):
		return "Hetzner Object Storage"
	case host == "s3.amazonaws.com" || strings.HasSuffix(host, ".amazonaws.com"):
		return "AWS S3"
	default:
		return "S3-compatible"
	}
}

const cantSeeVersions = "This key can't see whether the bucket keeps old versions."

func (s *Server) bucketGet(ctx context.Context) api.BucketInfo {
	v := s.vault.Load()
	// A switch that waits for the restart answers for what it switched to.
	next := s.switched.Load()
	if next != nil {
		v = nil
		if next.Name != "" {
			return api.BucketInfo{Restarting: true, Configured: true, Healthy: true, Name: next.Name, Provider: bucketProvider(next.Endpoint), Endpoint: next.Endpoint, Region: next.Region, Warning: "Waiting for hutchd to restart: if it doesn't, restart it."}
		}
	}
	if v == nil {
		return api.BucketInfo{
			Restarting: next != nil,
			Configured: false,
			Healthy:    false,
			Warning:    "No backup bucket configured: losing this machine loses its boxes. Run hutch machine bucket.",
		}
	}
	backups, err := s.store.backups()
	if err != nil {
		log.Printf("count backups: %v", err)
	}
	info := api.BucketInfo{
		Backups:    backups,
		Configured: true,
		Name:       v.cfg.Name,
		Provider:   bucketProvider(v.cfg.Endpoint),
		Endpoint:   v.cfg.Endpoint,
		Region:     v.cfg.Region,
		Healthy:    true,
	}

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	s.backupMu.Lock()
	lastUpload := s.lastUpload
	backedUp, lastBackup := s.backedUp, s.lastBackup
	s.backupMu.Unlock()

	var listErr error
	if lastUpload.IsZero() {
		var objs []bucket.Object
		objs, listErr = v.bucket.List(probeCtx, "server/backups/")
		if listErr == nil && len(objs) > 0 {
			sort.Slice(objs, func(i, j int) bool { return newerBackup(objs[i].Key, objs[j].Key) })
			if _, at, ok := parseBackup(objs[0].Key); ok {
				lastUpload = at.UTC()
			} else if !objs[0].Modified.IsZero() {
				lastUpload = objs[0].Modified.UTC()
			}
			s.recordUpload(lastUpload)
		}
	}
	if !lastUpload.IsZero() {
		t := lastUpload.UTC()
		info.LastUpload = &t
	}

	var protErr error
	if p, ok := v.bucket.(interface {
		Protection(context.Context) (bucket.Protection, error)
	}); ok {
		var prot bucket.Protection
		prot, protErr = p.Protection(probeCtx)
		if protErr == nil {
			info.ObjectLock = prot.ObjectLock
			switch prot.Versioning {
			case "Enabled":
				info.Versioning = "enabled"
			case "Suspended":
				info.Versioning = "suspended"
			default:
				info.Versioning = "off"
			}
		} else {
			info.Versioning = "unknown"
		}
	}

	var bWarn string
	if n, err := s.store.changes(); err == nil {
		warnAfter := 5 * time.Minute
		if cfg, err := s.settings(); err == nil {
			warnAfter = cfg.Duration("backup.warn_after")
		}
		bWarn = backupWarning(n, backedUp, lastBackup, s.started, time.Now(), warnAfter)
	}
	if info.KeepOld, err = s.store.stillInOld(); err != nil {
		log.Printf("count what's to upload: %v", err)
	}
	if bWarn == "" && info.KeepOld > 0 {
		bWarn = keepOld(info.KeepOld)
	}

	switch {
	case listErr != nil:
		info.Healthy = false
		info.Warning = "Bucket unreachable: " + listErr.Error()
	case protErr != nil:
		if _, err := v.bucket.Head(probeCtx, "server/master"); err != nil && !errors.Is(err, bucket.ErrNotFound) {
			info.Healthy = false
			info.Warning = "Bucket unreachable: " + err.Error()
		} else if bWarn != "" {
			info.Warning = bWarn
		} else if errors.Is(protErr, bucket.ErrRefused) {
			info.Warning = cantSeeVersions + " Backups work."
		} else {
			info.Warning = "Cannot read bucket versioning or Object Lock status: " + protErr.Error()
		}
	case bWarn != "":
		info.Warning = bWarn
	case !info.ObjectLock && info.Versioning != "" && info.Versioning != "enabled":
		info.Warning = "Versioning and Object Lock are off: objects replaced or deleted from the bucket cannot be recovered."
	}

	return info
}

// bucketKey replaces the lead's access key for its bucket, once the new one
// passes setup's checks and opens this machine's newest backup there. The old
// key isn't used: it may be revoked already. Workers get new URLs, since those
// signed with the old key stop working when it is.
func (s *Server) bucketKey(ctx context.Context, p api.BucketKeyParams) error {
	if err := s.lockBucket(); err != nil {
		return err
	}
	defer s.bucketMu.Unlock()
	v := s.vault.Load()
	if v == nil {
		return rpc.Errorf(rpc.Conflict, "%w", errNoBucket)
	}
	cfg := v.cfg
	cfg.AccessKey, cfg.SecretKey = strings.TrimSpace(p.AccessKey), strings.TrimSpace(p.SecretKey)
	if cfg == v.cfg {
		return rpc.Errorf(rpc.Invalid, "that's the key the machine already uses")
	}
	b, err := bucket.New(cfg)
	if err != nil {
		return rpc.Errorf(rpc.Invalid, "%w", err)
	}
	if _, err := b.Get(ctx, "server/master"); err != nil {
		return rpc.Errorf(rpc.Invalid, "reading the machine's keys with the new key (it needs permission to read, on the same bucket): %w", err)
	}
	if err := checkBucket(ctx, b); err != nil {
		return rpc.Errorf(rpc.Invalid, "%w", err)
	}
	if err := s.checkOurs(ctx, b); err != nil {
		return rpc.Errorf(rpc.Invalid, "with the new key, %w", err)
	}
	if err := writeBucket(s.cfg.Dir, cfg); err != nil {
		return err
	}
	s.vault.Store(&vault{bucket: b, cfg: cfg})
	for _, w := range s.connectedWorkers() {
		s.sendWorkerSettings(context.WithoutCancel(ctx), w)
	}
	s.store.event("", "bucket", "the machine uses a new access key for "+cfg.Name)
	log.Printf("bucket %s: new access key", cfg.Name)
	return nil
}

// checkOurs opens this machine's newest backup on b, so that a bucket that
// isn't this machine's is never used or written to.
func (s *Server) checkOurs(ctx context.Context, b bucket.Bucket) error {
	objs, err := b.List(ctx, "server/backups/")
	if err != nil {
		return fmt.Errorf("listing this machine's backups failed: %w", err)
	}
	if len(objs) == 0 {
		return errors.New("the bucket has no backup of this machine: is it the same bucket?")
	}
	sort.Slice(objs, func(i, j int) bool { return newerBackup(objs[i].Key, objs[j].Key) })
	if _, err := (&durable.Store{Bucket: b}).GetManifest(ctx, s.master.ServerKey(), objs[0].Key); err != nil {
		return fmt.Errorf("this machine's newest backup can't be opened: is it the same bucket? %w", err)
	}
	return nil
}

// setPassphrase wraps the master key with a new passphrase. The old one isn't
// needed: the lead has the key.
func (s *Server) setPassphrase(ctx context.Context, p api.BucketPassphraseParams) error {
	if err := s.lockBucket(); err != nil {
		return err
	}
	defer s.bucketMu.Unlock()
	v := s.vault.Load()
	if v == nil {
		return rpc.Errorf(rpc.Conflict, "%w", errNoBucket)
	}
	if err := longEnough(p.Passphrase); err != nil {
		return err
	}
	if err := s.checkOurs(ctx, v.bucket); err != nil {
		return rpc.Errorf(rpc.Conflict, "the passphrase was not changed: %w", err)
	}
	if err := v.bucket.Put(ctx, "server/master", durable.Wrap(s.master, p.Passphrase).Marshal(), false); err != nil {
		return fmt.Errorf("writing the keys to the bucket failed, so either passphrase may work now: change it again: %w", err)
	}
	s.store.event("", "bucket", "the recovery passphrase was changed")
	log.Printf("bucket %s: new recovery passphrase", v.cfg.Name)
	return nil
}

// A bucket that can't be read is an error, not a wrong passphrase.
func (s *Server) passphraseOpens(ctx context.Context, passphrase string) (bool, error) {
	v := s.vault.Load()
	if v == nil {
		return false, rpc.Errorf(rpc.Conflict, "%w", errNoBucket)
	}
	data, err := v.bucket.Get(ctx, "server/master")
	if err != nil {
		return false, fmt.Errorf("reading the machine's keys from the bucket: %w", err)
	}
	var r durable.Recovery
	if err := json.Unmarshal(data, &r); err != nil {
		return false, fmt.Errorf("the machine's keys in the bucket can't be read: %w", err)
	}
	master, err := r.Unwrap(passphrase)
	if errors.Is(err, durable.ErrPassphrase) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("the machine's keys in the bucket can't be read: %w", err)
	}
	return subtle.ConstantTimeCompare(master[:], s.master[:]) == 1, nil
}

// recur runs run again after the wait it returns. The first wait is at most
// s.startWait, after the boxes a start wakes: a longer one would start over at
// every restart, and on a machine restarted often never end.
func (s *Server) recur(ctx context.Context, wake <-chan struct{}, wait time.Duration, run func() time.Duration) {
	wait = min(wait, s.startWait)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-wake:
		}
		wait = run()
	}
}

func (s *Server) gcLoop(ctx context.Context) {
	wait := s.startWait
	cfg, err := s.settings()
	last, lerr := s.store.lastGC()
	if err == nil && lerr == nil {
		ran := last.finished
		if ran.IsZero() {
			ran = last.since
		}
		if time.Since(ran) > cfg.Duration("gc.interval")+s.startWait {
			wait = 0
		}
	}
	s.recur(ctx, nil, wait, func() time.Duration { return s.gcIfDue(ctx) })
}

func (s *Server) gcIfDue(ctx context.Context) time.Duration {
	cfg, err := s.settings()
	if err != nil || s.vault.Load() == nil {
		return s.startWait
	}
	last, err := s.store.lastGC()
	if err != nil || time.Since(last.finished) < cfg.Duration("gc.interval") {
		return s.startWait
	}
	r, err := s.gc(ctx)
	if err != nil {
		log.Printf("gc: %v", err)
		s.store.event("", "gc", "failed: "+err.Error())
		return time.Hour
	}
	log.Printf("gc: %d manifests (%d pruned), deleted %d of %d chunks (%d MB)", r.Manifests, r.Pruned, r.Deleted, r.Chunks, r.Bytes>>20)
	return s.startWait
}

func (s *Server) serverGC(ctx context.Context, _ json.RawMessage, out *rpc.Out) (any, error) {
	w, _ := out.Writers()
	return s.collectGarbage(ctx, false, w)
}

func (s *Server) gc(ctx context.Context) (api.GCResult, error) {
	return s.collectGarbage(ctx, false, io.Discard)
}

func (s *Server) collectGarbage(ctx context.Context, dryRun bool, out io.Writer) (r api.GCResult, err error) {
	s.gcMu.Lock()
	defer s.gcMu.Unlock()
	// A canceled run is left unrecorded: it's still due.
	defer func() {
		if !dryRun && ctx.Err() == nil {
			s.store.gcEnded(err)
		}
	}()
	if dryRun {
		if lead := s.superseded.Load(); lead != nil {
			return r, notLead(lead)
		}
	} else if err := s.checkLead(ctx); err != nil {
		return r, err
	}
	st, err := s.bucketStore()
	if err != nil {
		return r, err
	}
	cfg, err := s.settings()
	if err != nil {
		return r, err
	}
	fmt.Fprintln(out, "Reading the bucket...")
	// What's left of deleted boxes keeps no chunks, however long it takes to go.
	going, err := s.store.intents(intentPurge, intentMove)
	if err != nil {
		return r, err
	}
	pruned, err := pruneBoxBackups(ctx, st.Bucket, int(cfg.Int("retention.box_checkpoints")), dryRun, going)
	skipped := make(map[string]bool, len(pruned))
	for _, obj := range pruned {
		r.Pruned++
		r.PrunedBytes += obj.Size
		if dryRun {
			skipped[obj.Key] = true
		}
	}
	if err != nil {
		return r, err
	}
	if !dryRun {
		s.pruneHeads(ctx)
	}
	keys := map[string]durable.Key{}
	unused, err := s.pruneTemplates(ctx, st, dryRun, cfg.Duration("gc.grace"), keys)
	for _, obj := range unused {
		r.Pruned++
		r.PrunedBytes += obj.Size
		skipped[obj.Key] = true
	}
	if err != nil {
		return r, err
	}
	keyFor := func(ctx context.Context, obj bucket.Object) (durable.Key, bool, error) {
		if skipped[obj.Key] || slices.ContainsFunc(going, func(in intent) bool { return in.kind == intentPurge && in.names(obj.Key) }) {
			return durable.Key{}, false, nil
		}
		parts := strings.Split(obj.Key, "/")
		switch {
		case len(parts) == 3 && parts[0] == "server" && parts[1] == "backups":
			return s.master.ServerKey(), true, nil
		case !strings.HasPrefix(obj.Key, durable.EnvironmentsPrefix):
			return durable.Key{}, false, nil
		case len(parts) < 4 || (parts[2] != "boxes" && parts[2] != "templates"):
			if len(parts) == 3 && parts[2] == "id" {
				return durable.Key{}, false, nil
			}
			return durable.Key{}, false, fmt.Errorf("unexpected object")
		}
		if k, ok := keys[parts[1]]; ok {
			return k, true, nil
		}
		id, err := st.GetObject(ctx, s.master.ServerKey(), durable.EnvironmentsPrefix+parts[1]+"/id")
		if errors.Is(err, bucket.ErrNotFound) {
			return s.unrecorded(ctx, st, obj, parts[1], keys, dryRun, &r)
		}
		if err != nil {
			return durable.Key{}, false, fmt.Errorf("environment record: %w", err)
		}
		k := s.master.EnvironmentKey(string(id))
		keys[parts[1]] = k
		return k, true, nil
	}
	if !dryRun {
		s.chunks.start()
		defer s.chunks.stop()
	}
	gs, err := st.GCWith(ctx, keyFor, cfg.Duration("gc.grace"), s.chunks.condemn, dryRun, func(st durable.GCStats, unused int) {
		fmt.Fprintf(out, "Deleted %d of %d unused chunks (%d MB)\n", st.Deleted, unused, st.Bytes>>20)
	})
	r.Manifests, r.Chunks, r.Deleted, r.Bytes = gs.Manifests, gs.Chunks, gs.Deleted, gs.Bytes
	return r, err
}

// unrecorded handles a manifest under a prefix with no environment record. If a
// namespace the lead still has is stored there, the manifest is opened with its
// key and the record is written again. Otherwise nothing can open it, nor
// restore from it: a write that landed after its box or environment was removed. It
// is deleted, and its chunks are collected with the rest.
func (s *Server) unrecorded(ctx context.Context, st *durable.Store, obj bucket.Object, hash string, keys map[string]durable.Key, dryRun bool, result *api.GCResult) (durable.Key, bool, error) {
	nss, err := s.namespaces()
	if err != nil {
		return durable.Key{}, false, err
	}
	for _, ns := range nss {
		if strings.TrimPrefix(s.environmentPrefix(ns), durable.EnvironmentsPrefix) != hash {
			continue
		}
		if !dryRun {
			log.Printf("gc: %s has no record of %s: writing it again", s.environmentPrefix(ns), ns)
			if err := st.PutObject(ctx, s.master.ServerKey(), s.environmentPrefix(ns)+"/id", []byte(ns)); err != nil {
				log.Printf("environment record %s: %v", ns, err)
			}
		}
		k := s.master.EnvironmentKey(ns)
		keys[hash] = k
		return k, true, nil
	}
	if !dryRun {
		log.Printf("gc: deleting %s: its environment's record is gone, and no environment or box is stored there", obj.Key)
		if err := st.Bucket.Delete(ctx, obj.Key); err != nil {
			return durable.Key{}, false, fmt.Errorf("deleting %s, whose environment's record is gone: %w", obj.Key, err)
		}
	}
	result.Pruned++
	result.PrunedBytes += obj.Size
	return durable.Key{}, false, nil
}

func (s *Server) namespaces() ([]string, error) {
	nss, err := s.store.environments()
	if err != nil {
		return nil, err
	}
	boxes, err := s.store.boxes()
	if err != nil {
		return nil, err
	}
	for _, b := range boxes {
		if ns := boxNamespace(b.Kind, b.Environment, b.UID); ns != "" {
			nss = append(nss, ns)
		}
	}
	return nss, nil
}

// pruneTemplates deletes the default templates that were rebuilt or lost where
// that didn't get to the bucket: a lead killed meanwhile, or restored from
// before. It comes before the sweep lists the bucket: a box's first upload that
// finishes after that finds its template gone, and stores every chunk itself. It
// puts the key of each namespace kept in keys, by its place in the bucket.
func (s *Server) pruneTemplates(ctx context.Context, st *durable.Store, dryRun bool, grace time.Duration, keys map[string]durable.Key) ([]bucket.Object, error) {
	objs, err := st.Bucket.List(ctx, durable.EnvironmentsPrefix)
	if err != nil {
		return nil, err
	}
	nss, err := s.namespaces()
	if err != nil {
		return nil, err
	}
	stored := map[string]int{}
	for _, o := range objs {
		stored[strings.Split(o.Key, "/")[1]]++
	}
	unused := map[string]string{}
	for _, o := range objs {
		parts := strings.Split(o.Key, "/")
		if len(parts) != 3 || parts[2] != "id" {
			continue
		}
		id, err := st.GetObject(ctx, s.master.ServerKey(), o.Key)
		if errors.Is(err, bucket.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("environment record %s: %w", o.Key, err)
		}
		// What a power cut made the lead forget, or was recorded as it was deleted,
		// has its record alone there.
		forgotten := func(ns string) bool {
			return stored[parts[1]] == 1 && time.Since(o.Modified) > grace && !slices.Contains(nss, ns)
		}
		if ns := string(id); strings.HasPrefix(ns, durable.SharedPrefix) && !s.templateRecorded(ns) || forgotten(ns) {
			unused[parts[1]] = ns
		} else {
			keys[parts[1]] = s.master.EnvironmentKey(ns)
		}
	}
	var pruned []bucket.Object
	for _, o := range objs {
		parts := strings.Split(o.Key, "/")
		if unused[parts[1]] == "" || parts[2] == "id" {
			continue
		}
		if !dryRun {
			if err := st.Bucket.Delete(ctx, o.Key); err != nil {
				return pruned, err
			}
		}
		pruned = append(pruned, o)
	}
	if !dryRun {
		for _, ns := range unused {
			if err := s.deletePrefix(ctx, s.environmentPrefix(ns)); err != nil {
				return pruned, err
			}
		}
	}
	return pruned, nil
}

// pruneBoxBackups keeps the newest keep backups of every box. A box's newest is
// the one it restores from, and earlier ones are fallbacks.
// A move's copy isn't one until its restore is recorded.
func pruneBoxBackups(ctx context.Context, b bucket.Bucket, keep int, dryRun bool, going []intent) ([]bucket.Object, error) {
	objs, err := b.List(ctx, durable.EnvironmentsPrefix)
	if err != nil {
		return nil, err
	}
	type backup struct {
		object bucket.Object
		owner  string
		gen    int
	}
	byBox := map[string][]backup{}
	for _, o := range objs {
		if parts := strings.Split(o.Key, "/"); len(parts) == 5 && parts[2] == "boxes" {
			owner, gen, ok := durable.ParseManifestName(parts[4])
			if !ok || slices.ContainsFunc(going, func(in intent) bool { return in.names(o.Key) }) {
				continue
			}
			dir := strings.Join(parts[:4], "/")
			byBox[dir] = append(byBox[dir], backup{o, owner, gen})
		}
	}
	var pruned []bucket.Object
	for _, snaps := range byBox {
		sort.Slice(snaps, func(i, j int) bool {
			return durable.Newer(snaps[i].owner, snaps[i].gen, snaps[j].owner, snaps[j].gen)
		})
		for _, sn := range snaps[min(keep, len(snaps)):] {
			if !dryRun {
				if err := b.Delete(ctx, sn.object.Key); err != nil {
					return pruned, err
				}
			}
			pruned = append(pruned, sn.object)
		}
	}
	return pruned, nil
}

type backupEntry struct {
	owner string
	gen   int
}

func (s *Server) listBackups(ctx context.Context, store *api.Store) ([]backupEntry, error) {
	v := s.vault.Load()
	if v == nil {
		return nil, errNoBucket
	}
	prefix := store.Prefix + "/"
	objs, err := v.bucket.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	var snaps []backupEntry
	for _, o := range objs {
		if ow, n, ok := durable.ParseManifestName(strings.TrimPrefix(o.Key, prefix)); ok {
			snaps = append(snaps, backupEntry{owner: ow, gen: n})
		}
	}
	return snaps, nil
}

// It refuses one older than the lead knows the bucket had: a newer manifest was deleted, and restoring would
// silently roll the box back (an older egress allow-list, an older guest token).
func (s *Server) latestBackup(ctx context.Context, store *api.Store) (owner string, gen int, err error) {
	snaps, err := s.listBackups(ctx, store)
	if err != nil {
		return "", 0, err
	}
	// A move's copy isn't a backup of the box until its restore is recorded.
	moves, err := s.store.intents(intentMove, intentPurge)
	if err != nil {
		return "", 0, err
	}
	for _, sn := range snaps {
		if slices.ContainsFunc(moves, func(in intent) bool { return in.Prefix == store.Prefix && in.Owner == sn.owner && in.Gen == sn.gen }) {
			continue
		}
		if durable.Newer(sn.owner, sn.gen, owner, gen) {
			owner, gen = sn.owner, sn.gen
		}
	}
	aOwner, aGen, ok, err := s.store.anchor(store.Prefix)
	if err != nil {
		return "", 0, err
	}
	if ok && durable.Newer(aOwner, aGen, owner, gen) {
		return "", 0, fmt.Errorf("%w: the bucket's newest backup is generation %d, but it had generation %d (owner %q); refusing to restore an older one", errRolledBack, gen, aGen, aOwner)
	}
	hOwner, hGen, ok, err := s.lockedHead(ctx, store)
	if err != nil {
		return "", 0, err
	}
	if ok && durable.Newer(hOwner, hGen, owner, gen) {
		return "", 0, fmt.Errorf("%w: the bucket's newest backup is generation %d, but its locked head names generation %d (owner %q); refusing to restore an older one", errRolledBack, gen, hGen, hOwner)
	}
	if gen == 0 {
		return "", 0, errNoBackup
	}
	if err := s.recordBackup(ctx, store, owner, gen); err != nil {
		return "", 0, err
	}
	return owner, gen, nil
}

func (s *Server) storedGeneration(ctx context.Context, store *api.Store) (int, error) {
	snaps, err := s.listBackups(ctx, store)
	if err != nil {
		return 0, err
	}
	gen := 0
	for _, sn := range snaps {
		if sn.owner == store.Owner {
			gen = max(gen, sn.gen)
		}
	}
	return gen, nil
}

// claim gives a box a new ownership number before it is placed on worker dest,
// with its backup from (owner, gen) stored again under that number, so the new
// copy has it and the old copy's later writes never mix with its own. It returns
// the store the new copy writes to. The move's intent is written before the copy
// is made, and is this process's until restoreClaimed or abandonMove.
func (s *Server) claim(ctx context.Context, box string, store *api.Store, owner string, gen int, dest string) (*api.Store, error) {
	st, err := s.bucketStore()
	if err != nil {
		return nil, err
	}
	// A lead restored or handed over claims its term first: a number at term
	// 0 would be below every number the boxes already have.
	if l, err := s.store.link(); err == nil && l != nil && l.term == 0 {
		if err := s.checkLead(ctx); err != nil {
			return nil, err
		}
		if s.store.term() == 0 {
			return nil, errors.New("this lead hasn't claimed its term yet: try again in a few seconds")
		}
	}
	next, err := s.store.nextOwner(s.store.term())
	if err != nil {
		return nil, err
	}
	k := s.master.EnvironmentKey(store.Environment)
	m, err := st.GetManifest(ctx, k, durable.ManifestName(store.Prefix, owner, gen))
	if err != nil {
		return nil, err
	}
	if m.Shared != "" {
		w, err := s.worker(dest)
		if err != nil {
			return nil, err
		}
		s.hostEnvironment(ctx, w, m.Shared)
	}
	claimed := *store
	claimed.Owner = next
	in := intent{id: moveID(&claimed), kind: intentMove, target: box, worker: dest,
		intentData: intentData{Environment: store.Environment, Prefix: store.Prefix, Owner: next, Gen: gen}}
	if b, err := s.store.box(box); err == nil {
		if in.Relocation, err = s.workerLost(b.Worker); err != nil {
			return nil, err
		}
	}
	if _, err := s.live.begin(ctx, in.id, "the move of "+box, ""); err != nil {
		return nil, err
	}
	if err := s.store.putIntent(in); err != nil {
		s.live.end(in.id)
		return nil, err
	}
	if err := st.PutManifest(ctx, k, durable.ManifestName(store.Prefix, next, gen), m); err != nil && !errors.Is(err, bucket.ErrExists) {
		s.giveUp(context.WithoutCancel(ctx), in)
		return nil, err
	}
	return &claimed, nil
}

func (s *Server) restoreClaimed(ctx context.Context, w *workerConn, box string, claimed *api.Store, gen int) (api.Box, error) {
	var b api.Box
	err := s.clearName(ctx, w, box)
	if err == nil {
		err = rpc.Call(ctx, w.sess, api.BoxRestore, api.RestoreParams{ID: box, Store: *claimed, Generation: gen}, &b)
	}
	if err != nil {
		// Its machine may have the box all the same: the answer was lost.
		s.abandonMove(ctx, claimed)
		return b, err
	}
	defer s.live.end(moveID(claimed))
	s.fromWorker(&b)
	b.Worker, b.Environment, b.Creating = w.id, userEnvironment(b.Environment), ""
	in, found, err := s.store.intent(moveID(claimed))
	if err == nil && !found {
		err = fmt.Errorf("%s was removed while it was moving", box)
	}
	if err == nil {
		err = s.store.recordMove(in, b)
	}
	if err != nil {
		s.abandonMove(ctx, claimed)
		return b, err
	}
	s.store.event(box, api.BoxRestore, string(b.State))
	b.Rev = 0
	return b, nil
}

func (s *Server) abandonMove(ctx context.Context, claimed *api.Store) {
	in, found, err := s.store.intent(moveID(claimed))
	if err != nil {
		log.Printf("intents: %v", err)
	}
	if found {
		s.giveUp(context.WithoutCancel(ctx), in)
	}
}

// With address, other machines dial this one there.
func restored(ctx context.Context, db *store, b bucket.Bucket, address string) error {
	if _, err := db.setWorkersGone("linked = 0"); err != nil {
		return err
	}
	if _, err := db.writeDB.Exec(`UPDATE link SET term = 0`); err != nil {
		return err
	}
	if address != "" {
		if _, err := db.writeDB.Exec(`UPDATE link SET address = ? WHERE id = 1`, address); err != nil {
			return err
		}
	}
	// The dead lead, which the highest lead record names, was fenced or is
	// down. It rejoins with hutch machine add.
	l, err := db.link()
	if err != nil {
		return err
	}
	if l != nil {
		r, ok, err := link.HighestRecord(ctx, b, l.ca.Cert)
		if err != nil {
			return err
		}
		if ok {
			if err := db.setWorkerGone(r.WorkerID); err != nil {
				return err
			}
		}
	}
	_, err = db.writeDB.Exec(`UPDATE boxes SET state = 'asleep' WHERE state = 'running' AND worker_id IN (SELECT id FROM workers WHERE gone = 1)`)
	return err
}
