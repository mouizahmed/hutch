package durable

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mouizahmed/hutch/internal/bucket"
)

type gcUploadBucket struct {
	bucket.Bucket
	afterList, beforeDelete func()
}

func (b gcUploadBucket) List(ctx context.Context, prefix string) ([]bucket.Object, error) {
	objects, err := b.Bucket.List(ctx, prefix)
	if err == nil && b.afterList != nil {
		b.afterList()
	}
	return objects, err
}

func (b gcUploadBucket) DeleteIfMatch(ctx context.Context, key, etag string) error {
	if strings.HasPrefix(key, "chunks/") && b.beforeDelete != nil {
		b.beforeDelete()
	}
	return b.Bucket.DeleteIfMatch(ctx, key, etag)
}

func TestGCConcurrentUpload(t *testing.T) {
	for _, when := range []string{"after list", "before delete"} {
		t.Run(when, func(t *testing.T) {
			ctx := t.Context()
			mem := bucket.NewMem()
			mem.Now = func() time.Time { return time.Now().Add(-48 * time.Hour) }
			writer := &Store{Bucket: mem, Refresh: 12 * time.Hour}
			key := NewKey()
			const content = "reused chunk"
			if _, _, err := writer.PutFile(ctx, key, strings.NewReader(content), int64(len(content)), nil, nil); err != nil {
				t.Fatal(err)
			}
			mem.Now = nil
			upload := func() {
				file, _, err := writer.PutFile(ctx, key, strings.NewReader(content), int64(len(content)), nil, nil)
				if err == nil {
					err = writer.PutManifest(ctx, key, "m/new", &Manifest{Files: map[string]*File{"file": file}})
				}
				if err != nil {
					t.Error(err)
				}
			}
			b := gcUploadBucket{Bucket: mem}
			if when == "after list" {
				b.afterList = upload
			} else {
				b.beforeDelete = upload
			}
			s := &Store{Bucket: b}
			stats, err := s.GCWith(ctx, func(_ context.Context, obj bucket.Object) (Key, bool, error) {
				name := obj.Key
				return key, strings.HasPrefix(name, "m/"), nil
			}, 24*time.Hour, nil, false, nil)
			if err != nil || stats.Deleted != 0 || stats.Bytes != 0 {
				t.Fatalf("sweep: %+v, %v", stats, err)
			}
			manifest, err := writer.GetManifest(ctx, key, "m/new")
			if err != nil {
				t.Fatal(err)
			}
			data, err := writer.GetChunk(ctx, key, manifest.Files["file"].Chunks[0])
			if err != nil || string(data) != content {
				t.Fatalf("new backup lost its chunk: %q, %v", data, err)
			}
		})
	}
}

type ignoresDeleteCondition struct{ bucket.Bucket }

func (b ignoresDeleteCondition) DeleteIfMatch(ctx context.Context, key, _ string) error {
	return b.Delete(ctx, key)
}

func TestGCRefusesUnconditionalEndpoint(t *testing.T) {
	mem := bucket.NewMem()
	mem.Now = func() time.Time { return time.Now().Add(-48 * time.Hour) }
	if err := mem.Put(t.Context(), "chunks/orphan", []byte("keep"), true); err != nil {
		t.Fatal(err)
	}
	s := &Store{Bucket: ignoresDeleteCondition{mem}}
	if _, err := s.GCWith(t.Context(), func(context.Context, bucket.Object) (Key, bool, error) {
		return Key{}, false, nil
	}, 24*time.Hour, nil, false, nil); err == nil {
		t.Fatal("swept with an endpoint that ignores If-Match")
	}
	if _, err := mem.Get(t.Context(), "chunks/orphan"); err != nil {
		t.Fatal("deleted a chunk before checking endpoint support")
	}
}

type blockingGetBucket struct {
	bucket.Bucket
	started chan struct{}
	exited  chan struct{}
}

func (b blockingGetBucket) Get(ctx context.Context, key string) ([]byte, error) {
	close(b.started)
	<-ctx.Done()
	close(b.exited)
	return nil, ctx.Err()
}

func TestGCKeyForErrorCancelsInFlight(t *testing.T) {
	mem := bucket.NewMem()
	if err := mem.Put(t.Context(), "m/1", []byte("x"), true); err != nil {
		t.Fatal(err)
	}
	if err := mem.Put(t.Context(), "m/2", []byte("y"), true); err != nil {
		t.Fatal(err)
	}
	bb := blockingGetBucket{
		Bucket:  mem,
		started: make(chan struct{}),
		exited:  make(chan struct{}),
	}
	s := &Store{Bucket: bb}
	calls := 0
	_, err := s.GCWith(t.Context(), func(_ context.Context, obj bucket.Object) (Key, bool, error) {
		name := obj.Key
		if !strings.HasPrefix(name, "m/") {
			return Key{}, false, nil
		}
		calls++
		if calls == 1 {
			return NewKey(), true, nil
		}
		<-bb.started
		return Key{}, false, context.Canceled
	}, 24*time.Hour, nil, false, nil)
	if err == nil {
		t.Fatal("expected keyFor error")
	}
	select {
	case <-bb.exited:
	default:
		t.Fatal("GC returned while manifest-read goroutine was still running")
	}
}

type slowDeletes struct {
	bucket.Bucket
	mu        sync.Mutex
	now, most int
	ok        int // deletes that succeed before the rest fail
	onDelete  func()
}

func (b *slowDeletes) DeleteIfMatch(ctx context.Context, key, etag string) error {
	b.mu.Lock()
	b.now++
	b.most = max(b.most, b.now)
	fail := b.ok <= 0
	b.ok--
	if b.onDelete != nil {
		b.onDelete()
		b.onDelete = nil
	}
	b.mu.Unlock()
	time.Sleep(time.Second)
	b.mu.Lock()
	b.now--
	b.mu.Unlock()
	if fail {
		return errors.New("slow down")
	}
	return b.Bucket.DeleteIfMatch(ctx, key, etag)
}

func orphans(t *testing.T, n int) *bucket.Mem {
	t.Helper()
	mem := bucket.NewMem()
	mem.Now = func() time.Time { return time.Now().Add(-48 * time.Hour) }
	for i := range n {
		if err := mem.Put(t.Context(), fmt.Sprintf("chunks/%04d", i), []byte("x"), true); err != nil {
			t.Fatal(err)
		}
	}
	mem.Now = nil
	return mem
}

func noManifests(context.Context, bucket.Object) (Key, bool, error) { return Key{}, false, nil }

func TestGCDeletesManyAtOnceAndSparesARewrittenChunk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := orphans(t, 100)
		b := &slowDeletes{Bucket: mem, ok: 1000, onDelete: func() {
			if err := mem.Put(context.Background(), "chunks/0099", []byte("again"), false); err != nil {
				t.Error(err)
			}
		}}
		st, err := (&Store{Bucket: b}).GCWith(t.Context(), noManifests, time.Hour, nil, false, nil)
		if err != nil || st.Deleted != 99 || b.most != deletes {
			t.Fatalf("deleted %d, %d at once, %v", st.Deleted, b.most, err)
		}
		if _, err := mem.Get(t.Context(), "chunks/0099"); err != nil {
			t.Fatalf("a chunk rewritten since it was listed: %v", err)
		}
	})
}

func TestGCSaysWhatItDeleted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &slowDeletes{Bucket: orphans(t, 1500), ok: 1201} // one more for the probe of the endpoint
		var seen []int
		_, err := (&Store{Bucket: b}).GCWith(t.Context(), noManifests, time.Hour, nil, false, func(st GCStats, unused int) {
			seen = append(seen, st.Deleted, unused)
		})
		if err == nil || !strings.Contains(err.Error(), "after deleting 1200 of 1500 unused chunks") {
			t.Fatal(err)
		}
		if !slices.Equal(seen, []int{0, 1500, 1000, 1500}) {
			t.Fatalf("progress: %v", seen)
		}
	})
}
