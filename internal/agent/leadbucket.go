//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
)

// leadBucket is the bucket as a worker without its key reaches it: reads and
// chunk creates through URLs the lead presigns, and manifests (and chunks, when
// the bucket doesn't enforce presigned creates) written by the lead, which
// checks them. It never overwrites or deletes. box and store, set for an
// upload, are the box whose objects it writes.
type leadBucket struct {
	call  func(ctx context.Context, method string, params, out any) error
	box   string
	store *api.Store

	mu   sync.Mutex
	urls map[string]signed // "GET key", "HEAD key", "PUT key"
	// proxy: the lead signs no creates, so chunks go through it.
	proxy bool
}

type signed struct {
	url     string
	expires time.Time
}

// signMargin is how long before it expires a presigned URL is no longer used.
const signMargin = time.Minute

// signBatch is the most requests asked for in one call.
const signBatch = 1024

func newLeadBucket(call func(ctx context.Context, method string, params, out any) error, box string, store *api.Store) *leadBucket {
	return &leadBucket{call: call, box: box, store: store, urls: map[string]signed{}}
}

func (l *leadBucket) cached(op, key string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s, ok := l.urls[op+" "+key]
	if !ok || time.Until(s.expires) < signMargin {
		return "", false
	}
	return s.url, true
}

// sign asks the lead to presign reads of gets and creates of the chunks puts,
// and keeps the URLs. It reports whether the lead signed the creates: it
// doesn't when the bucket can't enforce them.
func (l *leadBucket) sign(ctx context.Context, gets, puts []string) (bool, error) {
	p := api.BucketSignParams{Get: gets}
	if len(puts) > 0 {
		if l.store == nil {
			return false, errors.New("this machine writes to the bucket only for a box's upload")
		}
		p.Box, p.Store, p.Put = l.box, l.store, puts
	}
	var u bucket.URLs
	if err := l.call(ctx, api.WorkerBucketSign, p, &u); err != nil {
		return false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(puts) > 0 && len(u.Puts) == 0 {
		l.proxy = true
	}
	for op, m := range map[string]map[string]string{"GET": u.Gets, "HEAD": u.Heads, "PUT": u.Puts} {
		for k, v := range m {
			l.urls[op+" "+k] = signed{v, u.Expires}
		}
	}
	return len(u.Puts) > 0, nil
}

// Prepare presigns reads of keys in batches, ahead of reading them.
func (l *leadBucket) Prepare(ctx context.Context, keys []string) error {
	var need []string
	seen := map[string]bool{}
	for _, k := range keys {
		if _, ok := l.cached("GET", k); !ok && !seen[k] {
			seen[k] = true
			need = append(need, k)
		}
	}
	for len(need) > 0 {
		n := min(len(need), signBatch)
		if _, err := l.sign(ctx, need[:n], nil); err != nil {
			return err
		}
		need = need[n:]
	}
	return nil
}

func (l *leadBucket) signedURL(ctx context.Context, op, key string) (string, error) {
	if u, ok := l.cached(op, key); ok {
		return u, nil
	}
	gets := []string{key}
	var puts []string
	// An upload reads a chunk to see whether it's there before creating it:
	// one call signs both.
	l.mu.Lock()
	proxy := l.proxy
	l.mu.Unlock()
	if id, ok := strings.CutPrefix(key, "chunks/"); ok && op == "HEAD" && l.store != nil && !proxy {
		puts = []string{id}
	}
	if _, err := l.sign(ctx, gets, puts); err != nil {
		return "", err
	}
	if u, ok := l.cached(op, key); ok {
		return u, nil
	}
	return "", fmt.Errorf("%s %s: %w", op, key, bucket.ErrNoURL)
}

func (l *leadBucket) Get(ctx context.Context, key string) ([]byte, error) {
	data, _, err := l.Fetch(ctx, key)
	return data, err
}

func (l *leadBucket) Fetch(ctx context.Context, key string) ([]byte, bucket.Object, error) {
	u, err := l.signedURL(ctx, "GET", key)
	if err != nil {
		return nil, bucket.Object{}, err
	}
	return bucket.FetchURL(ctx, u, key)
}

func (l *leadBucket) Head(ctx context.Context, key string) (bucket.Object, error) {
	u, err := l.signedURL(ctx, "HEAD", key)
	if err != nil {
		return bucket.Object{}, err
	}
	return bucket.HeadURL(ctx, u, key)
}

// Put creates a chunk through a presigned create, or has the lead write a
// manifest or, when the bucket can't take presigned creates, a chunk.
func (l *leadBucket) Put(ctx context.Context, key string, data []byte, ifAbsent bool) error {
	if !ifAbsent {
		return fmt.Errorf("%s: this machine only creates objects in the bucket", key)
	}
	if l.store == nil {
		return errors.New("this machine writes to the bucket only for a box's upload")
	}
	if id, ok := strings.CutPrefix(key, "chunks/"); ok {
		u, cached := l.cached("PUT", key)
		l.mu.Lock()
		proxy := l.proxy
		l.mu.Unlock()
		if !cached && !proxy {
			signedPut, err := l.sign(ctx, nil, []string{id})
			if err != nil {
				return err
			}
			if signedPut {
				u, cached = l.cached("PUT", key)
			}
		}
		if cached {
			resp, err := bucket.SendURL(ctx, http.MethodPut, u, key, http.Header{"If-None-Match": {"*"}}, data)
			if err != nil {
				return err
			}
			resp.Body.Close()
			return nil
		}
	}
	return l.call(ctx, api.WorkerBucketPut, api.BucketPutParams{Box: l.box, Store: *l.store, Key: key, Data: data}, nil)
}

func (l *leadBucket) Delete(_ context.Context, key string) error {
	return fmt.Errorf("%s: this machine doesn't delete from the bucket: %w", key, errors.ErrUnsupported)
}

func (l *leadBucket) DeleteIfMatch(_ context.Context, key, _ string) error {
	return fmt.Errorf("%s: this machine doesn't delete from the bucket: %w", key, errors.ErrUnsupported)
}

func (l *leadBucket) List(_ context.Context, prefix string) ([]bucket.Object, error) {
	return nil, fmt.Errorf("%s: this machine doesn't list the bucket", prefix)
}
