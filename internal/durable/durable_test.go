package durable

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/bucket"
)

func testFile(t *testing.T, chunks ...byte) (*os.File, []byte) {
	t.Helper()
	var data []byte
	for _, c := range chunks {
		data = append(data, bytes.Repeat([]byte{c}, ChunkSize)...)
	}
	data = append(data, "tail"...)
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	f.Write(data)
	return f, data
}

func TestRoundTripDedupeAndCiphertext(t *testing.T) {
	ctx := context.Background()
	b := bucket.NewMem()
	s := &Store{Bucket: b, Cache: &Cache{Dir: t.TempDir(), Limit: 1 << 30}}
	k := NewKey().EnvironmentKey("github.com/me/app")
	f, data := testFile(t, 'a', 0, 'a', 'b')

	file, st, err := s.PutFile(ctx, k, f, int64(len(data)), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if file.Chunks[1] != "" || file.Chunks[0] != file.Chunks[2] || st.Uploaded != 3 {
		t.Fatalf("zero chunk or dedupe wrong: %+v %+v", file.Chunks, st)
	}
	objs, _ := b.List(ctx, "")
	for _, o := range objs {
		body, _ := b.Get(ctx, o.Key)
		if bytes.Contains(body, []byte("aaaa")) || bytes.Contains(body, []byte("tail")) {
			t.Fatalf("%s holds plaintext", o.Key)
		}
	}

	// A second put reusing every chunk but the last reads only that one.
	again, st, err := s.PutFile(ctx, k, f, int64(len(data)), file, func(i int) Change {
		if i == len(file.Chunks)-1 {
			return Changed
		}
		return Same
	})
	if err != nil || st.Read != 1 || st.Uploaded != 0 || again.Chunks[4] != file.Chunks[4] {
		t.Fatalf("reuse: %+v %+v %v", again.Chunks, st, err)
	}

	m := &Manifest{Files: map[string]*File{"f": file}}
	if err := s.PutManifest(ctx, k, "environments/x/boxes/b/1", m); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetManifest(ctx, k, "environments/x/boxes/b/1")
	if err != nil {
		t.Fatal(err)
	}
	out, _ := os.Create(filepath.Join(t.TempDir(), "out"))
	if err := s.GetFile(ctx, k, got.Files["f"], out); err != nil {
		t.Fatal(err)
	}
	back, _ := os.ReadFile(out.Name())
	if !bytes.Equal(back, data) {
		t.Fatal("restored file differs")
	}

	// A chunk swapped for another fails its check.
	body, _ := b.Get(ctx, ChunkKey(file.Chunks[3]))
	b.Put(ctx, ChunkKey(file.Chunks[0]), body, false)
	s.Cache = nil
	if _, err := s.GetChunk(ctx, k, file.Chunks[0]); err == nil {
		t.Fatal("swapped chunk accepted")
	}
}

func TestGC(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	b := bucket.NewMem()
	b.Now = func() time.Time { return now.Add(-48 * time.Hour) }
	s := &Store{Bucket: b, Refresh: 12 * time.Hour}
	k := NewKey()
	f, data := testFile(t, 'a', 'b')

	kept, _, _ := s.PutFile(ctx, k, f, int64(len(data)), nil, nil)
	s.PutManifest(ctx, k, "m/kept", &Manifest{Files: map[string]*File{"f": kept}})
	g, _ := testFile(t, 'c')
	gone, _, _ := s.PutFile(ctx, k, g, ChunkSize, nil, nil)
	b.Now = nil
	h, _ := testFile(t, 'd')
	young, _, _ := s.PutFile(ctx, k, h, ChunkSize, nil, nil)

	keyFor := func(_ context.Context, obj bucket.Object) (Key, bool, error) {
		return k, strings.HasPrefix(obj.Key, "m/"), nil
	}
	st, err := s.GCWith(ctx, keyFor, 24*time.Hour, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	exists := func(id string) bool { _, err := b.Head(ctx, ChunkKey(id)); return err == nil }
	for _, id := range kept.Chunks {
		if !exists(id) {
			t.Fatal("deleted a referenced chunk")
		}
	}
	if exists(gone.Chunks[0]) || !exists(young.Chunks[0]) || st.Deleted != 1 {
		t.Fatalf("sweep wrong: %+v", st)
	}

	// Reusing an old unreferenced chunk refreshes it, so a sweep spares it.
	b.Now = func() time.Time { return now.Add(-48 * time.Hour) }
	s.PutFile(ctx, k, g, ChunkSize, nil, nil)
	b.Now = nil
	s.PutFile(ctx, k, g, ChunkSize, nil, nil)
	s.GCWith(ctx, keyFor, 24*time.Hour, nil, false, nil)
	if !exists(gone.Chunks[0]) {
		t.Fatal("reused chunk swept before its manifest was written")
	}

	// A manifest that can't be opened stops the sweep.
	b.Put(ctx, "m/foreign", NewKey().Seal("m/foreign", []byte("x")), false)
	if _, err := s.GCWith(ctx, keyFor, 0, nil, false, nil); err == nil {
		t.Fatal("swept despite an unreadable manifest")
	}
}

func TestCacheConcurrentPuts(t *testing.T) {
	c := &Cache{Dir: t.TempDir(), Limit: 1 << 30}
	id := "deadbeef0123456789abcdef"
	payload := bytes.Repeat([]byte("chunk-body-"), 1024)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				c.put(id, payload)
			}
		}()
	}
	wg.Wait()
	got := c.get(id)
	if !bytes.Equal(got, payload) {
		t.Fatalf("cache entry corrupted after concurrent puts: len=%d, want=%d", len(got), len(payload))
	}
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file in cache: %s", e.Name())
		}
	}
}

func TestCacheCorruptSelfHealing(t *testing.T) {
	ctx := t.Context()
	b := bucket.NewMem()
	cacheDir := t.TempDir()
	s := &Store{Bucket: b, Cache: &Cache{Dir: cacheDir, Limit: 1 << 30}}
	k := NewKey().EnvironmentKey("github.com/me/app")
	want := []byte("valid chunk plaintext")

	id := k.ChunkID(want)
	if _, err := s.putChunkByID(ctx, k, id, want); err != nil {
		t.Fatal(err)
	}
	// Populate cache with valid data, then corrupt the cached file.
	if _, err := s.GetChunk(ctx, k, id); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(cacheDir, id)
	if err := os.WriteFile(cachePath, []byte("corrupt-garbage"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetChunk(ctx, k, id)
	if err != nil {
		t.Fatalf("GetChunk did not self-heal corrupt cache: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	// Verify cache now holds the healed valid ciphertext (second GetChunk works without bucket).
	s.Bucket = bucket.NewMem()
	got2, err := s.GetChunk(ctx, k, id)
	if err != nil || !bytes.Equal(got2, want) {
		t.Fatalf("healed cache entry failed: %q, %v", got2, err)
	}
}

func TestCachePathTraversalRejected(t *testing.T) {
	parent := t.TempDir()
	cacheDir := filepath.Join(parent, "cache")
	c := &Cache{Dir: cacheDir, Limit: 1 << 30}
	secretPath := filepath.Join(parent, "outside")
	if err := os.WriteFile(secretPath, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "../outside", "..", "a/b", `a\b`, ".hidden", "abc.tmp"} {
		if got := c.get(bad); got != nil {
			t.Fatalf("cache.get(%q) returned %q, want nil", bad, got)
		}
		c.put(bad, []byte("evil"))
	}
	// Ensure outside file was not overwritten.
	data, err := os.ReadFile(secretPath)
	if err != nil || string(data) != "secret" {
		t.Fatalf("outside file modified: %q, %v", data, err)
	}
}

func TestPutFileGrowthReuse(t *testing.T) {
	ctx := t.Context()
	b := bucket.NewMem()
	s := &Store{Bucket: b}
	k := NewKey().EnvironmentKey("github.com/me/app")

	// Initial file: 2 full chunks + 4-byte tail.
	f1, data1 := testFile(t, 'a', 'b')
	ref, st1, err := s.PutFile(ctx, k, f1, int64(len(data1)), nil, nil)
	if err != nil || st1.Uploaded != 3 {
		t.Fatalf("initial put: %+v %v", st1, err)
	}

	// Grow file: keep chunks 0 and 1 identical, expand chunk 2 to full 'c' + new tail.
	grownData := append(bytes.Repeat([]byte{'a'}, ChunkSize), bytes.Repeat([]byte{'b'}, ChunkSize)...)
	grownData = append(grownData, bytes.Repeat([]byte{'c'}, ChunkSize)...)
	grownData = append(grownData, "newtail"...)

	grown, st2, err := s.PutFile(ctx, k, bytes.NewReader(grownData), int64(len(grownData)), ref, func(i int) Change {
		if i < len(ref.Chunks) {
			return Same
		}
		return Changed
	})
	if err != nil {
		t.Fatal(err)
	}
	// Chunks 0 and 1 are full in ref and reused without reading; chunk 2 was partial in ref
	// so it must be re-read; chunk 3 is new so it must be read. Total Read == 2.
	if st2.Read != 2 || grown.Chunks[0] != ref.Chunks[0] || grown.Chunks[1] != ref.Chunks[1] {
		t.Fatalf("growth reuse wrong: st=%+v chunks=%v ref=%v", st2, grown.Chunks, ref.Chunks)
	}
	out, err := os.Create(filepath.Join(t.TempDir(), "restored"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.GetFile(ctx, k, grown, out); err != nil {
		t.Fatal(err)
	}
	back, _ := os.ReadFile(out.Name())
	if !bytes.Equal(back, grownData) {
		t.Fatal("restored grown file differs")
	}
}

func TestPutFileShortRead(t *testing.T) {
	ctx := context.Background()
	s := &Store{Bucket: bucket.NewMem()}
	k := NewKey()
	// Reader only has 4 bytes, but caller claims size is 16.
	_, _, err := s.PutFile(ctx, k, bytes.NewReader([]byte("abcd")), 16, nil, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestGetFileClearsPreExistingHoles(t *testing.T) {
	ctx := context.Background()
	s := &Store{Bucket: bucket.NewMem()}
	k := NewKey()
	f, data := testFile(t, 'a', 0, 'b')
	file, _, err := s.PutFile(ctx, k, f, int64(len(data)), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Pre-populate destination with non-zero bytes in the hole region.
	dst, err := os.Create(filepath.Join(t.TempDir(), "dst"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Write(bytes.Repeat([]byte{'Z'}, len(data))); err != nil {
		t.Fatal(err)
	}
	if err := s.GetFile(ctx, k, file, dst); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("GetFile left stale bytes in hole region")
	}
}

func TestCheckFormatRejectsUnsupportedBucket(t *testing.T) {
	const marker = `{"format":1}`
	ctx := t.Context()
	b := bucket.NewMem()
	if err := b.Put(ctx, "format", []byte(marker), true); err != nil {
		t.Fatal(err)
	}
	s := &Store{Bucket: b}
	if err := s.CheckFormat(ctx); err == nil {
		t.Error("accepted an unsupported bucket format")
	}
	data, err := b.Get(ctx, "format")
	if err != nil || string(data) != marker {
		t.Fatalf("bucket format marker changed: %q, %v", data, err)
	}
}
