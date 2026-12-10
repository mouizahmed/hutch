package durable

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/mouizahmed/hutch/internal/bucket"
)

type GCStats struct {
	Manifests int
	Chunks    int
	Deleted   int
	Bytes     int64
}

// ManifestKey says whether a bucket object is a manifest and returns the key that
// opens it.
type ManifestKey func(ctx context.Context, name string) (Key, bool, error)

// GC deletes every chunk that no manifest uses and that is older than grace. Chunks
// are listed before manifests are read, so a chunk written for a manifest that isn't
// there yet is young and spared. A manifest that can't be opened stops the sweep:
// its chunks can't be told apart. Deletes match the listed ETag so a concurrent
// upload that refreshes an old chunk protects it from this sweep.
func (s *Store) GC(ctx context.Context, keyFor ManifestKey, grace time.Duration) (GCStats, error) {
	return s.GCWith(ctx, keyFor, grace, nil)
}

// GCWith is GC that, before deleting, passes the chunks it would delete to
// condemn and deletes only those it returns: the lead spares the chunks of
// manifests it wrote for workers while the sweep ran, which the sweep didn't read.
func (s *Store) GCWith(ctx context.Context, keyFor ManifestKey, grace time.Duration, condemn func(ids []string) []string) (GCStats, error) {
	var st GCStats
	if err := bucket.CheckConditionalDelete(ctx, s.Bucket); err != nil {
		return st, err
	}
	cutoff := time.Now().Add(-grace)
	objs, err := s.Bucket.List(ctx, "")
	if err != nil {
		return st, err
	}
	used := map[string]bool{}
	var mu sync.Mutex
	mctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g, gctx := errgroup.WithContext(mctx)
	g.SetLimit(parallel)
	for _, o := range objs {
		if strings.HasPrefix(o.Key, "chunks/") {
			st.Chunks++
			continue
		}
		k, ok, err := keyFor(ctx, o.Key)
		if err != nil {
			cancel()
			_ = g.Wait()
			return st, fmt.Errorf("gc: %s: %w", o.Key, err)
		}
		if !ok {
			continue
		}
		st.Manifests++
		g.Go(func() error {
			m, err := s.GetManifest(gctx, k, o.Key)
			if err != nil {
				return fmt.Errorf("gc: %w", err)
			}
			mu.Lock()
			for _, id := range m.Chunks() {
				used[id] = true
			}
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return st, err
	}
	var doomed []bucket.Object
	var ids []string
	for _, o := range objs {
		id, ok := strings.CutPrefix(o.Key, "chunks/")
		if ok && !used[id] && o.Modified.Before(cutoff) {
			doomed = append(doomed, o)
			ids = append(ids, id)
		}
	}
	if condemn != nil {
		allowed := map[string]bool{}
		for _, id := range condemn(ids) {
			allowed[id] = true
		}
		doomed = slices.DeleteFunc(doomed, func(o bucket.Object) bool { return !allowed[strings.TrimPrefix(o.Key, "chunks/")] })
	}
	g, gctx = errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	for _, o := range doomed {
		g.Go(func() error {
			err := s.Bucket.DeleteIfMatch(gctx, o.Key, o.ETag)
			if errors.Is(err, bucket.ErrChanged) || errors.Is(err, bucket.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			mu.Lock()
			st.Deleted++
			st.Bytes += o.Size
			mu.Unlock()
			return nil
		})
	}
	return st, g.Wait()
}
