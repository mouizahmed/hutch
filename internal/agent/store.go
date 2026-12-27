//go:build linux

package agent

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/worker"
)

// vault is what hutchd needs to reach the bucket: the bucket itself (on the
// lead's machine) or a way to the lead, and the keys of the environments it hosts,
// from the server, in memory only.
type vault struct {
	// direct is the bucket, reached with its key; nil on a worker without it,
	// which goes through the lead.
	direct  bucket.Bucket
	refresh time.Duration
	cache   *durable.Cache
	keys    map[string]durable.Key
}

// uploader stores boxes' new generations in the bucket, one box at a time, so
// checkpoints don't compete with each other for the worker's bandwidth.
type uploader struct {
	w     *worker.Worker
	vault atomic.Pointer[vault]
	kicks chan struct{}
	// lead calls the lead, for a worker without the bucket's key.
	lead     func(ctx context.Context, method string, params, out any) error
	onUpload func()
}

func newUploader(w *worker.Worker) *uploader {
	return &uploader{w: w, kicks: make(chan struct{}, 1)}
}

func (u *uploader) kick() {
	select {
	case u.kicks <- struct{}{}:
	default:
	}
}

// configure applies the bucket settings from the server.
func (u *uploader) configure(p *api.WorkerSettingsParams) {
	v := &vault{cache: &durable.Cache{Dir: filepath.Join(u.w.Root, "cache", "chunks"), Limit: cacheLimit(u.w.Root, p.ChunkCache)},
		keys: map[string]durable.Key{}}
	switch {
	case p.Bucket != nil:
		b, err := bucket.New(*p.Bucket)
		if err != nil {
			log.Printf("bucket: %v", err)
			return
		}
		v.direct, v.refresh = b, p.Refresh
	case p.BucketURLs != nil && u.lead != nil:
		// Workers never rewrite a chunk: the lead keeps GC from the chunks of
		// the manifests it writes for them instead.
	default:
		u.vault.Store(nil)
		return
	}
	for environment, raw := range p.Keys {
		if k, err := durable.ParseKey(raw); err == nil {
			v.keys[environment] = k
		}
	}
	u.vault.Store(v)
	u.kick()
}

func cacheLimit(root string, percent float64) int64 {
	return int64(float64(diskUsage(root).Total) * percent / 100)
}

// store returns the store box (stored at st) reads and writes through, and its
// environment's key, or false without them.
func (u *uploader) store(box string, st *worker.Store) (*durable.Store, durable.Key, bool) {
	v := u.vault.Load()
	if v == nil || st == nil {
		return nil, durable.Key{}, false
	}
	k, ok := v.keys[st.Environment]
	if !ok {
		return nil, durable.Key{}, false
	}
	b := v.direct
	if b == nil {
		b = newLeadBucket(u.lead, box, &api.Store{Environment: st.Environment, Prefix: st.Prefix, Owner: st.Owner})
	}
	keyOf := func(namespace string) (durable.Key, bool) {
		k, ok := v.keys[namespace]
		return k, ok
	}
	return &durable.Store{Bucket: b, Refresh: v.refresh, Cache: v.cache, KeyOf: keyOf}, k, true
}

func (u *uploader) run(ctx context.Context) {
	failed := map[string]failure{} // by place in the bucket: a rebuilt template has its old one's name
	for {
		select {
		case <-ctx.Done():
			return
		case <-u.kicks:
		case <-time.After(time.Minute):
		}
		boxes, err := u.w.List()
		if err != nil {
			continue
		}
		for _, b := range due(boxes, failed, time.Now()) {
			s, k, ok := u.store(b.ID, b.Store)
			if !ok {
				continue
			}
			start := time.Now()
			st, err := u.w.Upload(ctx, b.ID, s, k)
			if err != nil {
				log.Printf("upload %s: %v", b.ID, err)
				failed[b.Store.Prefix] = failure{time.Now(), failed[b.Store.Prefix].tries + 1}
				if strings.HasPrefix(b.Store.Environment, durable.SharedPrefix) {
					u.kick() // which boxes are due has changed
					break
				}
				continue
			}
			delete(failed, b.Store.Prefix)
			if u.onUpload != nil {
				u.onUpload()
			}
			var parts []string
			for _, name := range []string{"rootfs.ext4", "mem", "vmstate", "checkpoint.img", "pages.img", "pages_meta.img"} {
				if f, ok := st[name]; ok {
					parts = append(parts, fmt.Sprintf("%s read %d of %d chunks, wrote %d (%d MB)", name, f.Read, f.Chunks, f.Uploaded, f.Bytes>>20))
				}
			}
			log.Printf("uploaded %s gen %d in %s: %s", b.ID, b.Generation, time.Since(start).Round(time.Millisecond), strings.Join(parts, "; "))
		}
	}
}

// failure is when a box last failed to upload, and how many times in a row.
type failure struct {
	at    time.Time
	tries int
}

// templateTries is how often a default template may fail to upload before the
// boxes made from it stop waiting for it, and upload everything themselves.
const templateTries = 3

// due is the boxes to upload now, in order: those that failed in the last minute
// wait. A default template is uploaded once a box made from it has something to
// upload, ahead of it, so a machine building its template isn't also uploading
// it, and one nobody saves a box of stays put.
func due(boxes []*worker.Box, failed map[string]failure, now time.Time) []*worker.Box {
	wanted := map[string]bool{}
	for _, b := range boxes {
		if b.Pending() && b.Store.Shared != "" {
			wanted[b.Store.Shared] = true
		}
	}
	var templates, rest []*worker.Box
	waiting := map[string]bool{} // templates whose boxes wait for them
	for _, b := range boxes {
		// A snapshot is uploaded once, and its backup says whether it was finished.
		if !b.Pending() || b.Snapshot && b.Creating {
			continue
		}
		f := failed[b.Store.Prefix]
		recent := now.Sub(f.at) < time.Minute
		switch {
		case recent && strings.HasPrefix(b.Store.Environment, durable.SharedPrefix):
			waiting[b.Store.Environment] = f.tries < templateTries
		case recent:
		case !strings.HasPrefix(b.Store.Environment, durable.SharedPrefix):
			rest = append(rest, b)
		case wanted[b.Store.Environment]:
			templates = append(templates, b)
		}
	}
	rest = slices.DeleteFunc(rest, func(b *worker.Box) bool { return waiting[b.Store.Shared] })
	return append(templates, rest...)
}
