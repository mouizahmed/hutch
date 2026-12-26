package server

import (
	"bytes"
	"context"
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

var errNoSnapshot = errors.New("the bucket has no snapshot of it")

// errRolledBack is a box whose newest snapshots are missing from the bucket.
var errRolledBack = errors.New("newer snapshots of it were deleted from the bucket")

// loadMaster reads the master key, creating it on first start. It never leaves the
// server except wrapped by the recovery passphrase.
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

// bucketStore returns the store for the server's bucket, refreshing reused chunks
// older than half the GC grace period.
func (s *Server) bucketStore() (*durable.Store, error) {
	v := s.vault.Load()
	if v == nil {
		return nil, errNoBucket
	}
	cfg, err := s.settings()
	if err != nil {
		return nil, err
	}
	return &durable.Store{Bucket: v.bucket, Refresh: cfg.Duration("gc.grace") / 2}, nil
}

func (s *Server) environmentPrefix(environment string) string {
	return s.master.EnvironmentPrefix(environment)
}

// boxNSPrefix starts the storage namespace of a box outside an environment. An environment
// ID never has it, so a namespace can't collide with an environment.
const boxNSPrefix = "box:"

// storageNS is the namespace a box's snapshots are sealed and stored under: its
// environment, or for a box outside an environment a namespace of its own, so a worker
// hosting it can't read other boxes' snapshots. It's empty for a box that has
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

// boxNamespace is the storage namespace of the box with this kind, environment
// and bucket ID.
func boxNamespace(kind api.BoxKind, environment, uid string) string {
	if kind == api.BoxDefault && uid != "" {
		return durable.SharedPrefix + uid
	}
	return storageNS(environment, uid)
}

// sharedBy is the default template that a box made from box id shares chunks
// with: the template itself, or what id shares.
func (s *Server) sharedBy(id string) (string, error) {
	m, err := s.store.meta(id)
	if err == nil && m.kind == api.BoxDefault && m.uid != "" {
		return durable.SharedPrefix + m.uid, nil
	}
	return m.shared, err
}

// templateRecorded reports whether the lead still has the default template that
// namespace ns is, on a machine that isn't lost.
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

// dropTemplate deletes what the bucket holds of the default template that
// namespace ns is, once its machine rebuilt it or is lost: it's never used again,
// and the chunks boxes made from it share are listed by their own manifests.
func (s *Server) dropTemplate(ctx context.Context, ns string) {
	store := s.templateStore(strings.TrimPrefix(ns, durable.SharedPrefix))
	s.deletePrefix(ctx, store.Prefix)
	s.forgetNamespace(ctx, store)
}

// userEnvironment maps a worker-reported Environment, which is the box's storage
// namespace, back to its environment: empty for a box outside an environment.
func userEnvironment(ns string) string {
	if strings.HasPrefix(ns, boxNSPrefix) || strings.HasPrefix(ns, durable.SharedPrefix) {
		return ""
	}
	return ns
}

// boxStore is where a work box's snapshots go, by its environment (or, outside one,
// its own namespace), its bucket ID and its ownership number. It is nil for a box
// with neither an environment nor a bucket ID.
func (s *Server) boxStore(environment, uid, owner string) *api.Store {
	ns := storageNS(environment, uid)
	if ns == "" {
		return nil
	}
	return &api.Store{Environment: ns, Prefix: s.environmentPrefix(ns) + "/boxes/" + uid, Owner: owner}
}

func (s *Server) versionStore(environment, class string, version int) *api.Store {
	return &api.Store{Environment: environment, Prefix: fmt.Sprintf("%s/templates/%s/v%d", s.environmentPrefix(environment), class, version)}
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

func (s *Server) serverInit(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ServerInitParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	if s.vault.Load() != nil {
		return nil, errors.New("the machine already has a bucket")
	}
	if len(p.Passphrase) < api.MinPassphrase {
		return nil, fmt.Errorf("the recovery passphrase needs at least %d characters", api.MinPassphrase)
	}
	b, err := bucket.New(p.Bucket)
	if err != nil {
		return nil, err
	}
	if err := checkBucket(ctx, b); err != nil {
		return nil, err
	}
	if _, err := b.Head(ctx, "server/master"); err == nil {
		return nil, errors.New("this bucket already holds a Hutch machine's keys: restore from it with hutchd restore, or use an empty bucket")
	} else if !errors.Is(err, bucket.ErrNotFound) {
		return nil, err
	}
	st := &durable.Store{Bucket: b}
	if err := st.Init(ctx); err != nil {
		return nil, err
	}
	if err := b.Put(ctx, "server/master", durable.Wrap(s.master, p.Passphrase).Marshal(), true); err != nil {
		return nil, err
	}
	if err := writeBucket(s.cfg.Dir, p.Bucket); err != nil {
		return nil, err
	}
	s.vault.Store(&vault{bucket: b, cfg: p.Bucket})
	if err := s.backup(ctx); err != nil {
		return nil, fmt.Errorf("first backup: %w", err)
	}
	for _, w := range s.connectedWorkers() {
		s.sendWorkerSettings(ctx, w)
	}
	log.Printf("bucket %s initialized", p.Bucket.Name)
	return nil, nil
}

// checkBucket makes sure the bucket is reachable and supports conditional writes,
// which manifests rely on to never overwrite each other.
func checkBucket(ctx context.Context, b bucket.Bucket) error {
	probe := "probe/" + randomHex(8)
	if err := b.Put(ctx, probe, []byte("probe"), true); err != nil {
		return fmt.Errorf("bucket: %w", err)
	}
	defer b.Delete(ctx, probe)
	if err := b.Put(ctx, probe, []byte("probe"), true); !errors.Is(err, bucket.ErrExists) {
		return fmt.Errorf("the bucket doesn't support conditional writes (If-None-Match); Hutch needs them (%w)", err)
	}
	return nil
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

// backupLoop backs the server up to the bucket every backup.interval when the
// database changed.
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

// backup writes a consistent copy of the database and the server's CA to the bucket.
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
	changes, _ := s.store.changes()
	tmp := filepath.Join(s.cfg.Dir, "backup.db")
	os.Remove(tmp)
	defer os.Remove(tmp)
	if err := s.store.copyTo(ctx, tmp); err != nil {
		return err
	}
	now := time.Now().UTC()
	m := &durable.Manifest{Created: now, Files: map[string]*durable.File{}}
	k := s.master.ServerKey()
	f, err := os.Open(tmp)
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
	if err := st.PutManifest(ctx, k, backupName(s.store.term(), now), m); err != nil {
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

// pruneBackups keeps every backup from the last hour, the newest of each hour for a
// day, and the newest of each day up to keep; the newest backup always stays.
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
	if err := writeBucket(stage, cfg); err != nil {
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
	closeErr := db.close()
	if err != nil {
		return time.Time{}, err
	}
	if closeErr != nil {
		return time.Time{}, closeErr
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

func (s *Server) bucketGet(ctx context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	v := s.vault.Load()
	if v == nil {
		return api.BucketInfo{
			Configured: false,
			Healthy:    false,
			Warning:    "No backup bucket configured: losing this machine loses its boxes. Run hutch machine bucket.",
		}, nil
	}
	info := api.BucketInfo{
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

	switch {
	case listErr != nil:
		info.Healthy = false
		info.Warning = "Bucket unreachable: " + listErr.Error()
	case protErr != nil:
		if _, err := v.bucket.Head(probeCtx, "server/master"); err != nil && !errors.Is(err, bucket.ErrNotFound) {
			info.Healthy = false
			info.Warning = "Bucket unreachable: " + err.Error()
		} else {
			info.Warning = "Cannot read bucket versioning or Object Lock status: " + protErr.Error()
		}
	case bWarn != "":
		info.Warning = bWarn
	case !info.ObjectLock && info.Versioning != "" && info.Versioning != "enabled":
		info.Warning = "Versioning and Object Lock are off: objects replaced or deleted from the bucket cannot be recovered."
	}

	return info, nil
}

// bucketKey replaces the lead's access key for its bucket, once the new one
// reads the same machine keys there and can write, create and delete. Workers
// get new URLs, since those signed with the old key stop working when it's
// revoked.
func (s *Server) bucketKey(ctx context.Context, p api.BucketKeyParams, _ *rpc.Out) (any, error) {
	v := s.vault.Load()
	if v == nil {
		return nil, errNoBucket
	}
	cfg := v.cfg
	cfg.AccessKey, cfg.SecretKey = strings.TrimSpace(p.AccessKey), strings.TrimSpace(p.SecretKey)
	if cfg.AccessKey == v.cfg.AccessKey {
		return nil, errors.New("that's the key the machine already uses")
	}
	b, err := bucket.New(cfg)
	if err != nil {
		return nil, err
	}
	want, err := v.bucket.Get(ctx, "server/master")
	if err != nil {
		return nil, fmt.Errorf("reading the machine's keys with the current key: %w", err)
	}
	got, err := b.Get(ctx, "server/master")
	if err != nil {
		return nil, fmt.Errorf("reading the machine's keys with the new key: %w", err)
	}
	if !bytes.Equal(got, want) {
		return nil, errors.New("the new key reads a different server/master: is it for the same bucket?")
	}
	if err := checkBucket(ctx, b); err != nil {
		return nil, err
	}
	if err := bucket.CheckConditionalDelete(ctx, b); err != nil {
		return nil, err
	}
	if err := writeBucket(s.cfg.Dir, cfg); err != nil {
		return nil, err
	}
	s.vault.Store(&vault{bucket: b, cfg: cfg})
	for _, w := range s.connectedWorkers() {
		s.sendWorkerSettings(ctx, w)
	}
	s.store.event("", "bucket", "the machine uses a new access key for "+cfg.Name)
	log.Printf("bucket %s: new access key %s", cfg.Name, cfg.AccessKey)
	return nil, nil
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
	s.recur(ctx, nil, s.startWait, func() time.Duration { return s.gcIfDue(ctx) })
}

// gcIfDue cleans up if the last finished cleanup is gc.interval old, and returns
// when to look again.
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

// gc applies box snapshot retention, then deletes the chunks nothing uses.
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
	pruned, err := pruneBoxSnapshots(ctx, st.Bucket, int(cfg.Int("retention.box_checkpoints")), dryRun)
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
	unused, err := s.pruneTemplates(ctx, st, dryRun, keys)
	for _, obj := range unused {
		r.Pruned++
		r.PrunedBytes += obj.Size
		skipped[obj.Key] = true
	}
	if err != nil {
		return r, err
	}
	keyFor := func(ctx context.Context, obj bucket.Object) (durable.Key, bool, error) {
		if skipped[obj.Key] {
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

// namespaces lists the storage namespaces the lead has: its environments, and those
// its boxes are stored under, a box outside an environment's being its own.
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
func (s *Server) pruneTemplates(ctx context.Context, st *durable.Store, dryRun bool, keys map[string]durable.Key) ([]bucket.Object, error) {
	objs, err := st.Bucket.List(ctx, durable.EnvironmentsPrefix)
	if err != nil {
		return nil, err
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
		if ns := string(id); strings.HasPrefix(ns, durable.SharedPrefix) && !s.templateRecorded(ns) {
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
			s.dropTemplate(ctx, ns)
		}
	}
	return pruned, nil
}

// pruneBoxSnapshots keeps the newest keep snapshots of every box. A box's newest is
// the one it restores from, and earlier ones are fallbacks.
func pruneBoxSnapshots(ctx context.Context, b bucket.Bucket, keep int, dryRun bool) ([]bucket.Object, error) {
	objs, err := b.List(ctx, durable.EnvironmentsPrefix)
	if err != nil {
		return nil, err
	}
	type snapshot struct {
		object bucket.Object
		owner  string
		gen    int
	}
	byBox := map[string][]snapshot{}
	for _, o := range objs {
		if parts := strings.Split(o.Key, "/"); len(parts) == 5 && parts[2] == "boxes" {
			owner, gen, ok := durable.ParseManifestName(parts[4])
			if !ok {
				continue
			}
			dir := strings.Join(parts[:4], "/")
			byBox[dir] = append(byBox[dir], snapshot{o, owner, gen})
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

// deletePrefix removes every object under prefix: a removed box's or environment's manifests.
// Their chunks go at the next collection.
func (s *Server) deletePrefix(ctx context.Context, prefix string) {
	if err := s.store.dropAnchors(prefix); err != nil {
		log.Printf("delete %s: %v", prefix, err)
	}
	if err := s.store.dropClaims(prefix); err != nil {
		log.Printf("delete %s: %v", prefix, err)
	}
	v := s.vault.Load()
	if v == nil {
		return
	}
	objs, err := v.bucket.List(ctx, prefix+"/")
	if err != nil {
		log.Printf("delete %s: %v", prefix, err)
		return
	}
	for _, o := range objs {
		if err := v.bucket.Delete(ctx, o.Key); err != nil {
			log.Printf("delete %s: %v", o.Key, err)
		}
	}
}

// forgetNamespace drops what a removed or uncreated box's own namespace left behind: the keys
// workers were given, and its record in the bucket, unless a snapshot is still
// there for garbage collection to need it for.
func (s *Server) forgetNamespace(ctx context.Context, store *api.Store) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	// A removed template's key stays with the machines: boxes made from it still
	// share its chunks.
	if !strings.HasPrefix(store.Environment, durable.SharedPrefix) {
		s.mu.Lock()
		for _, w := range s.workers {
			delete(w.environments, store.Environment)
		}
		s.mu.Unlock()
	}
	s.recorded.Delete(store.Environment)
	v := s.vault.Load()
	if v == nil {
		return
	}
	if left, err := v.bucket.List(ctx, store.Prefix+"/"); err != nil || len(left) > 0 {
		return
	}
	if err := v.bucket.Delete(ctx, s.environmentPrefix(store.Environment)+"/id"); err != nil {
		log.Printf("delete the record of %s: %v", store.Environment, err)
	}
}

type snapshotEntry struct {
	owner string
	gen   int
}

func (s *Server) listSnapshots(ctx context.Context, store *api.Store) ([]snapshotEntry, error) {
	v := s.vault.Load()
	if v == nil {
		return nil, errNoBucket
	}
	prefix := store.Prefix + "/"
	objs, err := v.bucket.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	var snaps []snapshotEntry
	for _, o := range objs {
		if ow, n, ok := durable.ParseManifestName(strings.TrimPrefix(o.Key, prefix)); ok {
			snaps = append(snaps, snapshotEntry{owner: ow, gen: n})
		}
	}
	return snaps, nil
}

// latestSnapshot returns the newest snapshot of a store in the bucket: the newest
// generation of the highest ownership number. It refuses one older than the
// lead knows the bucket had: a newer manifest was deleted, and restoring would
// silently roll the box back (an older egress allow-list, an older guest token).
func (s *Server) latestSnapshot(ctx context.Context, store *api.Store) (owner string, gen int, err error) {
	snaps, err := s.listSnapshots(ctx, store)
	if err != nil {
		return "", 0, err
	}
	// A claim's copy isn't a snapshot of the box until its restore is recorded.
	claims, err := s.store.claims(store.Prefix)
	if err != nil {
		return "", 0, err
	}
	for _, sn := range snaps {
		if slices.ContainsFunc(claims, func(c claimRow) bool { return c.owner == sn.owner && c.gen == sn.gen }) {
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
		return "", 0, fmt.Errorf("%w: the bucket's newest snapshot is generation %d, but it had generation %d (owner %q); refusing to restore an older one", errRolledBack, gen, aGen, aOwner)
	}
	hOwner, hGen, ok, err := s.lockedHead(ctx, store)
	if err != nil {
		return "", 0, err
	}
	if ok && durable.Newer(hOwner, hGen, owner, gen) {
		return "", 0, fmt.Errorf("%w: the bucket's newest snapshot is generation %d, but its locked head names generation %d (owner %q); refusing to restore an older one", errRolledBack, gen, hGen, hOwner)
	}
	if gen == 0 {
		return "", 0, errNoSnapshot
	}
	if err := s.recordSnapshot(ctx, store, owner, gen); err != nil {
		return "", 0, err
	}
	return owner, gen, nil
}

// storedGeneration returns the newest generation in the bucket written by the
// store's own owner.
func (s *Server) storedGeneration(ctx context.Context, store *api.Store) (int, error) {
	snaps, err := s.listSnapshots(ctx, store)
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
// with its snapshot from (owner, gen) stored again under that number, so the new
// copy has it and the old copy's later writes never mix with its own. It returns
// the store the new copy writes to. The claim is recorded before the copy is
// made, and lasts until commitClaim or unclaim: a stop in between leaves it for
// resolveClaims.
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
	c := claimRow{prefix: store.Prefix, owner: next, box: box, gen: gen, worker: dest}
	s.claiming.Store(c.key(), true)
	if err := s.store.putClaim(c); err != nil {
		s.claiming.Delete(c.key())
		return nil, err
	}
	claimed := *store
	claimed.Owner = next
	if err := st.PutManifest(ctx, k, durable.ManifestName(store.Prefix, next, gen), m); err != nil && !errors.Is(err, bucket.ErrExists) {
		s.unclaim(context.WithoutCancel(ctx), &claimed, gen)
		return nil, err
	}
	return &claimed, nil
}

// commitClaim records a claim's owner as the box's once its restore succeeded,
// which ends the claim.
func (s *Server) commitClaim(box string, claimed *api.Store) error {
	defer s.claiming.Delete(claimRow{prefix: claimed.Prefix, owner: claimed.Owner}.key())
	return s.store.setOwner(box, claimed.Owner)
}

// unclaim takes back a claim whose restore failed: its copy of the manifest
// would outrank the box's own newer snapshots where it still is. The claim
// stays recorded while the copy can't be deleted, for resolveClaims to try again.
func (s *Server) unclaim(ctx context.Context, claimed *api.Store, gen int) {
	defer s.claiming.Delete(claimRow{prefix: claimed.Prefix, owner: claimed.Owner}.key())
	v := s.vault.Load()
	if v == nil {
		return
	}
	if err := v.bucket.Delete(ctx, durable.ManifestName(claimed.Prefix, claimed.Owner, gen)); err != nil {
		log.Printf("take back the claim %s of %s: %v", claimed.Owner, claimed.Prefix, err)
		return
	}
	if err := s.store.dropClaim(claimed.Prefix, claimed.Owner); err != nil {
		log.Printf("forget the claim %s of %s: %v", claimed.Owner, claimed.Prefix, err)
	}
}

// resolveClaims settles the claims a stop left behind (hutchd killed, crashed or
// restarted between a claim and its restore being recorded), once what became of
// each is known. It runs at startup and after each worker's reconcile, with the
// worker that reconnected (none at startup). A claim is
//   - recorded, when the box's owner is the claimed one: the restore happened and
//     reconcile adopted it from the worker; the copy is the box's own snapshot;
//   - taken back, when its box is gone or its destination is lost, or once its
//     destination reconnected and the copy there, if any, was removed;
//   - kept, while its destination is offline but not lost: the box may be there.
//
// A claim an operation of this process still runs is never touched.
func (s *Server) resolveClaims(ctx context.Context, reconnected string) {
	claims, err := s.store.claims("")
	if err != nil {
		log.Printf("claims: %v", err)
		return
	}
	for _, c := range claims {
		s.resolveClaim(ctx, c, reconnected)
	}
}

func (s *Server) resolveClaim(ctx context.Context, c claimRow, reconnected string) {
	if _, live := s.claiming.Load(c.key()); live {
		return
	}
	// Held, so that a new move doesn't put the box where its old copy goes.
	_, release, err := s.hold(ctx, c.box, holdOpen, "being restored", nil)
	if err != nil {
		return
	}
	defer release()
	b, err := s.store.box(c.box)
	switch {
	case err == nil && b.Owner == c.owner:
		if err := s.store.dropClaim(c.prefix, c.owner); err != nil {
			log.Printf("claims: %v", err)
		}
		return
	case err != nil && rpc.KindOf(err) != rpc.NotFound:
		return
	case c.worker == reconnected:
		if err == nil && b.Worker == c.worker {
			break
		}
		w, werr := s.worker(c.worker)
		if werr != nil {
			return
		}
		// What w reported may be another copy, which isn't the claim's to
		// remove, or the claim's awake, which its next report adopts. One
		// it didn't report may still be restoring, which removal waits for.
		i := slices.IndexFunc(w.reported, func(o api.Box) bool { return o.ID == c.box })
		if i >= 0 && w.reported[i].Owner != c.owner {
			break
		}
		if i >= 0 && !w.reported[i].State.Sleeping() || !s.removeCopy(ctx, w, c.box) {
			return
		}
	case err == nil:
		if lost, err := s.workerLost(c.worker); err != nil || !lost {
			return
		}
	}
	log.Printf("%s: taking back the claim %s that a stop left", c.box, c.owner)
	s.unclaim(ctx, &api.Store{Prefix: c.prefix, Owner: c.owner}, c.gen)
}

// restored makes a restored database this machine's: the old lead and machines
// that were never linked are lost, their awake boxes asleep (they come back
// here or elsewhere when used), and the term is claimed afresh. With address,
// other machines dial this one there.
func restored(ctx context.Context, db *store, b bucket.Bucket, address string) error {
	if _, err := db.writeDB.Exec(`UPDATE workers SET gone = 1 WHERE linked = 0; UPDATE link SET term = 0`); err != nil {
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
			if _, err := db.writeDB.Exec(`UPDATE workers SET gone = 1 WHERE id = ?`, r.WorkerID); err != nil {
				return err
			}
		}
	}
	_, err = db.writeDB.Exec(`UPDATE boxes SET state = 'asleep' WHERE state = 'running' AND worker_id IN (SELECT id FROM workers WHERE gone = 1)`)
	return err
}
