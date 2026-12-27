package durable

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/keys"
)

// ChunkSize is part of the bucket format: files are cut into chunks of this size.
const ChunkSize = 4 << 20

// Format is the bucket format version this build writes; it reads every older one.
// 2: box manifests carry an ownership number in their names (owner.go).
const Format = 2

const parallel = 8

var (
	encoder, _      = zstd.NewWriter(nil)
	decoder, _      = zstd.NewReader(nil)
	chunkDecoder, _ = zstd.NewReader(nil, zstd.WithDecoderMaxMemory(64<<20))
	chunkBufPool    = sync.Pool{
		New: func() any {
			b := make([]byte, ChunkSize)
			return &b
		},
	}
)

// Store reads and writes chunks and manifests in a bucket.
type Store struct {
	Bucket bucket.Bucket
	// Cache, when set, keeps downloaded chunks on local disk.
	Cache *Cache
	// Refresh: a chunk that already exists but is older than this is written again,
	// so garbage collection (which spares chunks younger than its grace period, at
	// least twice this) can't delete it while a manifest that uses it is in flight.
	// Each refresh seals with a fresh nonce, changing the ETag checked by GC.
	Refresh time.Duration
	// Shared is the key of the default template a box's files share chunks with
	// (File.Shared), and KeyOf gives it by its namespace.
	Shared *Key
	KeyOf  func(namespace string) (Key, bool)
}

// ErrNewerFormat is data a newer Hutch wrote, which this one can't read.
var ErrNewerFormat = errors.New("upgrade Hutch")

func ChunkKey(id string) string { return "chunks/" + id }

// ValidChunkID reports whether id has the form of a chunk id: a hex HMAC-SHA256.
func ValidChunkID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// Manifest lists every chunk of a set of files: complete, never a diff.
type Manifest struct {
	Format  int              `json:"format"`
	Created time.Time        `json:"created"`
	Box     *BoxInfo         `json:"box,omitempty"`
	Files   map[string]*File `json:"files"`
	// Shared names the default template whose key opens the chunks File.Shared
	// lists; every other chunk is under the manifest's own.
	Shared string `json:"shared,omitempty"`
}

// BoxInfo describes the VM a box manifest restores.
type BoxInfo struct {
	Image          string   `json:"image"`
	VCPUs          int      `json:"vcpus"`
	MemMiB         int      `json:"mem_mib"`
	FCVersion      string   `json:"fc_version"`
	GVisor         string   `json:"gvisor,omitempty"`
	GVisorFeatures []string `json:"gvisor_features,omitempty"`
	// GuestToken is a gVisor box's hutch-guest token, held in its saved memory.
	GuestToken string `json:"guest_token,omitempty"`
	// GuestProto is the guest protocol of the hutch-guest in the saved memory.
	GuestProto int    `json:"guest_proto,omitempty"`
	Class      string `json:"machine_class"`
	// Creating: it was saved before its create had ended, so nobody has it yet.
	Creating bool `json:"creating,omitempty"`
	Snapshot bool `json:"snapshot,omitempty"` // it's of a snapshot, never started
	// Archived boxes keep only their disk; waking them is a cold boot.
	Archived bool `json:"archived,omitempty"`
	// The box's policies, so it restores anywhere as it was.
	IdleTimeout  time.Duration   `json:"idle_timeout,omitempty"`
	CPUThreshold float64         `json:"cpu_threshold,omitempty"`
	Allow        []string        `json:"allow,omitempty"`
	Egress       keys.EgressMode `json:"egress,omitempty"`
	Domains      []string        `json:"domains,omitempty"`
}

// File is one file's size and chunk ids; "" is a chunk of zeros, never stored.
type File struct {
	Size   int64    `json:"size"`
	Chunks []string `json:"chunks"`
	// Shared lists, in order, the indices of the chunks that are a default
	// template's.
	Shared []int `json:"shared,omitempty"`
}

// unusable is a chunk of a reference that a copy can't use: one of its source's
// own, under a key that isn't the copy's.
const unusable = "-"

// Reference turns m, the manifest of a box's source, into what the box compares
// its first upload with: only the template's chunks are the box's to use. A
// template's own manifest (all) has only those.
func (m *Manifest) Reference(all bool) {
	for _, f := range m.Files {
		if all {
			f.Shared = f.Shared[:0]
		}
		for i, id := range f.Chunks {
			_, shared := slices.BinarySearch(f.Shared, i)
			switch {
			case id == "":
			case all:
				f.Shared = append(f.Shared, i)
			case !shared:
				f.Chunks[i] = unusable
			}
		}
	}
}

// Chunks returns every chunk id the manifest uses.
func (m *Manifest) Chunks() []string {
	var ids []string
	for _, f := range m.Files {
		for _, id := range f.Chunks {
			if id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// Init writes the bucket's format file, or checks that this build can read it.
func (s *Store) Init(ctx context.Context) error {
	data, _ := json.Marshal(map[string]int{"format": Format})
	err := s.Bucket.Put(ctx, "format", data, true)
	if !errors.Is(err, bucket.ErrExists) {
		return err
	}
	return s.CheckFormat(ctx)
}

// CheckFormat checks that this build can read the bucket, and raises an older
// format to this build's.
func (s *Store) CheckFormat(ctx context.Context) error {
	data, err := s.Bucket.Get(ctx, "format")
	if err != nil {
		return err
	}
	var f struct{ Format int }
	if err := json.Unmarshal(data, &f); err != nil {
		return fmt.Errorf("bucket format file: %w", err)
	}
	if f.Format > Format {
		return fmt.Errorf("the bucket has format %d; this Hutch reads up to %d: %w", f.Format, Format, ErrNewerFormat)
	}
	if f.Format < Format {
		// Older builds can't read what this one writes, so they're told to upgrade.
		data, _ := json.Marshal(map[string]int{"format": Format})
		return s.Bucket.Put(ctx, "format", data, false)
	}
	return nil
}

// PutManifest stores m as name, where nothing is yet.
func (s *Store) PutManifest(ctx context.Context, k Key, name string, m *Manifest) error {
	return s.putManifest(ctx, k, name, m, true)
}

// ReplaceManifest stores m as name, in place of what's there.
func (s *Store) ReplaceManifest(ctx context.Context, k Key, name string, m *Manifest) error {
	return s.putManifest(ctx, k, name, m, false)
}

func (s *Store) putManifest(ctx context.Context, k Key, name string, m *Manifest, ifAbsent bool) error {
	m.Format = Format
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return s.Bucket.Put(ctx, name, k.Seal(name, encoder.EncodeAll(data, nil)), ifAbsent)
}

func (s *Store) GetManifest(ctx context.Context, k Key, name string) (*Manifest, error) {
	sealed, err := s.Bucket.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	return OpenManifest(k, name, sealed)
}

func OpenManifest(k Key, name string, sealed []byte) (*Manifest, error) {
	z, err := k.Open(name, sealed)
	if err != nil {
		return nil, err
	}
	data, err := decoder.DecodeAll(z, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if m.Format > Format {
		return nil, fmt.Errorf("%s has format %d; this Hutch reads up to %d: %w", name, m.Format, Format, ErrNewerFormat)
	}
	return &m, nil
}

// PutObject and GetObject store one small sealed object, like an environment's name record.
func (s *Store) PutObject(ctx context.Context, k Key, name string, data []byte) error {
	return s.Bucket.Put(ctx, name, k.Seal(name, data), false)
}

func (s *Store) GetObject(ctx context.Context, k Key, name string) ([]byte, error) {
	sealed, err := s.Bucket.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	return k.Open(name, sealed)
}

// Change is what a caller knows about one chunk of a file before reading it.
type Change int

const (
	Changed Change = iota // read it and store it if new
	Same                  // the reference file's chunk is still right
	Hole                  // all zeros, without reading
)

// Stats counts what a PutFile did.
type Stats struct {
	Chunks   int   // chunks in the file
	Read     int   // chunks read and hashed
	Uploaded int   // chunks written to the bucket
	Bytes    int64 // bytes written to the bucket
}

// PutFile stores a file's chunks under k and returns its manifest entry. change
// (nil: everything changed) says which chunks to reuse from ref.
func (s *Store) PutFile(ctx context.Context, k Key, f io.ReaderAt, size int64, ref *File, change func(i int) Change) (*File, Stats, error) {
	n := int((size + ChunkSize - 1) / ChunkSize)
	out := &File{Size: size, Chunks: make([]string, n)}
	st := Stats{Chunks: n}
	var mu sync.Mutex
	var sf singleflight.Group
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	for i := 0; i < n; i++ {
		c := Changed
		if change != nil {
			c = change(i)
		}
		if c == Same {
			canReuse := ref != nil && i < len(ref.Chunks) &&
				(ref.Size == size || (int64(i+1)*ChunkSize <= ref.Size && int64(i+1)*ChunkSize <= size))
			if !canReuse || ref.Chunks[i] == unusable {
				c = Changed
			}
		}
		switch c {
		case Hole:
			continue
		case Same:
			out.Chunks[i] = ref.Chunks[i]
			if _, shared := slices.BinarySearch(ref.Shared, i); shared {
				mu.Lock()
				out.Shared = append(out.Shared, i)
				mu.Unlock()
			}
			continue
		case Changed:
			// Nothing to do for these.
		}
		g.Go(func() error {
			bp := chunkBufPool.Get().(*[]byte)
			defer chunkBufPool.Put(bp)
			buf := (*bp)[:min(ChunkSize, size-int64(i)*ChunkSize)]
			nr, err := f.ReadAt(buf, int64(i)*ChunkSize)
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if nr < len(buf) {
				return io.ErrUnexpectedEOF
			}
			if allZero(buf) {
				mu.Lock()
				st.Read++
				mu.Unlock()
				return nil
			}
			// Written again, but still what the template has there.
			if s.Shared != nil && ref != nil {
				if _, shared := slices.BinarySearch(ref.Shared, i); shared && s.Shared.ChunkID(buf) == ref.Chunks[i] {
					mu.Lock()
					out.Chunks[i] = ref.Chunks[i]
					out.Shared = append(out.Shared, i)
					st.Read++
					mu.Unlock()
					return nil
				}
			}
			id := k.ChunkID(buf)
			_, err, _ = sf.Do(id, func() (any, error) {
				wrote, err := s.putChunkByID(gctx, k, id, buf)
				if err != nil {
					return nil, err
				}
				if wrote > 0 {
					mu.Lock()
					st.Uploaded++
					st.Bytes += int64(wrote)
					mu.Unlock()
				}
				return nil, nil
			})
			if err != nil {
				return err
			}
			mu.Lock()
			out.Chunks[i] = id
			st.Read++
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, st, err
	}
	slices.Sort(out.Shared)
	return out, st, nil
}

// putChunk stores a chunk unless it is already there (and fresh), returning its id
// and the bytes written.
func (s *Store) putChunk(ctx context.Context, k Key, plain []byte) (string, int, error) {
	id := k.ChunkID(plain)
	wrote, err := s.putChunkByID(ctx, k, id, plain)
	if err != nil {
		return "", 0, err
	}
	return id, wrote, nil
}

func (s *Store) putChunkByID(ctx context.Context, k Key, id string, plain []byte) (int, error) {
	key := ChunkKey(id)
	obj, err := s.Bucket.Head(ctx, key)
	if err == nil {
		if s.Refresh == 0 || time.Since(obj.Modified) < s.Refresh {
			return 0, nil
		}
		body := k.Seal(id, encoder.EncodeAll(plain, make([]byte, 0, len(plain)/2)))
		if err := s.Bucket.Put(ctx, key, body, false); err != nil {
			return 0, err
		}
		return len(body), nil
	}
	if !errors.Is(err, bucket.ErrNotFound) {
		return 0, err
	}
	body := k.Seal(id, encoder.EncodeAll(plain, make([]byte, 0, len(plain)/2)))
	err = s.Bucket.Put(ctx, key, body, true)
	if errors.Is(err, bucket.ErrExists) {
		obj, herr := s.Bucket.Head(ctx, key)
		if herr != nil {
			return 0, herr
		}
		if s.Refresh == 0 || time.Since(obj.Modified) < s.Refresh {
			return 0, nil
		}
		err = s.Bucket.Put(ctx, key, body, false)
	}
	if err != nil {
		return 0, err
	}
	return len(body), nil
}

// Preparer is a bucket that reads faster when told ahead which objects it will
// read: one a worker reaches through URLs the lead presigns, in batches.
type Preparer interface {
	Prepare(ctx context.Context, keys []string) error
}

// GetFile writes a file from its manifest entry into dst, leaving zero chunks as holes.
func (s *Store) GetFile(ctx context.Context, k Key, f *File, dst *os.File) error {
	if p, ok := s.Bucket.(Preparer); ok {
		var keys []string
		for _, id := range f.Chunks {
			if id != "" && (s.Cache == nil || !s.Cache.has(id)) {
				keys = append(keys, ChunkKey(id))
			}
		}
		if err := p.Prepare(ctx, keys); err != nil {
			return err
		}
	}
	if err := dst.Truncate(0); err != nil {
		return err
	}
	if err := dst.Truncate(f.Size); err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	if len(f.Shared) > 0 && s.Shared == nil {
		return errors.New("no key for the default template this box shares")
	}
	for i, id := range f.Chunks {
		if id == "" {
			continue
		}
		key := k
		if _, shared := slices.BinarySearch(f.Shared, i); shared {
			key = *s.Shared
		}
		g.Go(func() error {
			plain, err := s.GetChunk(gctx, key, id)
			if err != nil {
				return err
			}
			_, err = dst.WriteAt(plain, int64(i)*ChunkSize)
			return err
		})
	}
	return g.Wait()
}

// GetChunk reads a chunk, from the cache when it has it, and checks it against its id.
func (s *Store) GetChunk(ctx context.Context, k Key, id string) ([]byte, error) {
	if s.Cache != nil {
		if body := s.Cache.get(id); body != nil {
			if plain, err := OpenChunk(k, id, body); err == nil {
				return plain, nil
			}
			s.Cache.remove(id)
		}
	}
	body, err := s.Bucket.Get(ctx, ChunkKey(id))
	if err != nil {
		return nil, err
	}
	plain, err := OpenChunk(k, id, body)
	if err != nil {
		return nil, err
	}
	if s.Cache != nil {
		s.Cache.put(id, body)
	}
	return plain, nil
}

// OpenChunk opens a sealed chunk and checks its contents against its id.
func OpenChunk(k Key, id string, body []byte) ([]byte, error) {
	z, err := k.Open(id, body)
	if err != nil {
		return nil, err
	}
	plain, err := chunkDecoder.DecodeAll(z, make([]byte, 0, ChunkSize))
	if err != nil {
		return nil, fmt.Errorf("chunk %s: %w", id, err)
	}
	if len(plain) > ChunkSize {
		return nil, fmt.Errorf("chunk %s: decoded size %d exceeds %d", id, len(plain), ChunkSize)
	}
	if k.ChunkID(plain) != id {
		return nil, fmt.Errorf("chunk %s: contents don't match its id", id)
	}
	return plain, nil
}

func allZero(b []byte) bool {
	for len(b) >= 64 {
		v := binary.NativeEndian.Uint64(b[0:8]) |
			binary.NativeEndian.Uint64(b[8:16]) |
			binary.NativeEndian.Uint64(b[16:24]) |
			binary.NativeEndian.Uint64(b[24:32]) |
			binary.NativeEndian.Uint64(b[32:40]) |
			binary.NativeEndian.Uint64(b[40:48]) |
			binary.NativeEndian.Uint64(b[48:56]) |
			binary.NativeEndian.Uint64(b[56:64])
		if v != 0 {
			return false
		}
		b = b[64:]
	}
	for len(b) >= 8 {
		if binary.NativeEndian.Uint64(b[0:8]) != 0 {
			return false
		}
		b = b[8:]
	}
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// Cache keeps sealed chunks in a directory, evicting the least recently used
// beyond Limit bytes.
type Cache struct {
	Dir   string
	Limit int64
	mu    sync.Mutex
}

func validCacheID(id string) bool {
	if id == "" {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z') {
			return false
		}
	}
	return true
}

func (c *Cache) path(id string) (string, bool) {
	if !validCacheID(id) {
		return "", false
	}
	return filepath.Join(c.Dir, id), true
}

func (c *Cache) get(id string) []byte {
	p, ok := c.path(id)
	if !ok {
		return nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	now := time.Now()
	os.Chtimes(p, now, now)
	return data
}

func (c *Cache) has(id string) bool {
	p, ok := c.path(id)
	if !ok {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

func (c *Cache) remove(id string) {
	if p, ok := c.path(id); ok {
		_ = os.Remove(p)
	}
}

func (c *Cache) put(id string, body []byte) {
	p, ok := c.path(id)
	if !ok {
		return
	}
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return
	}
	f, err := os.CreateTemp(c.Dir, id+".*.tmp")
	if err != nil {
		return
	}
	tmp := f.Name()
	if _, err := f.Write(body); err != nil {
		f.Close()
		os.Remove(tmp)
		return
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
	}
}

// Evict removes the least recently used chunks until the cache fits its limit.
func (c *Cache) Evict() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := os.ReadDir(c.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	type entry struct {
		path string
		size int64
		used time.Time
	}
	var all []entry
	var total int64
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		all = append(all, entry{filepath.Join(c.Dir, e.Name()), info.Size(), info.ModTime()})
		total += info.Size()
	}
	sort.Slice(all, func(i, j int) bool { return all[i].used.Before(all[j].used) })
	for _, e := range all {
		if total <= c.Limit {
			break
		}
		if os.Remove(e.path) == nil {
			total -= e.size
		}
	}
	return nil
}
