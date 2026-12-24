//go:build linux

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
)

// fakeLead presigns with the bucket's key, as the lead does, and counts calls.
type fakeLead struct {
	s3      *bucket.S3
	creates bool // whether it signs creates, or has chunks sent to it
	mu      sync.Mutex
	calls   map[string]int
	puts    []string
}

func (f *fakeLead) call(ctx context.Context, method string, params, out any) error {
	f.mu.Lock()
	f.calls[method]++
	f.mu.Unlock()
	data, _ := json.Marshal(params)
	switch method {
	case api.WorkerBucketSign:
		var p api.BucketSignParams
		json.Unmarshal(data, &p)
		u := bucket.URLs{Gets: map[string]string{}, Heads: map[string]string{}, Puts: map[string]string{}, Expires: time.Now().Add(10 * time.Minute)}
		for _, k := range p.Get {
			u.Gets[k] = f.s3.Presign(http.MethodGet, k, nil, 10*time.Minute)
			u.Heads[k] = f.s3.Presign(http.MethodHead, k, nil, 10*time.Minute)
		}
		if f.creates {
			for _, id := range p.Put {
				k := durable.ChunkKey(id)
				u.Puts[k] = f.s3.Presign(http.MethodPut, k, http.Header{"If-None-Match": {"*"}}, 10*time.Minute)
			}
		}
		b, _ := json.Marshal(u)
		return json.Unmarshal(b, out)
	case api.WorkerBucketPut:
		var p api.BucketPutParams
		json.Unmarshal(data, &p)
		f.mu.Lock()
		f.puts = append(f.puts, p.Key)
		f.mu.Unlock()
		return f.s3.Put(ctx, p.Key, p.Data, true)
	}
	return fmt.Errorf("unexpected %s", method)
}

// A worker without the bucket's key uploads and restores a box's files through
// the lead: chunks on presigned creates (or through the lead), manifests
// through the lead, and reads presigned in batches.
func TestLeadBucket(t *testing.T) {
	for _, creates := range []bool{true, false} {
		t.Run(fmt.Sprintf("creates=%v", creates), func(t *testing.T) {
			fake := bucket.NewFakeS3()
			srv := httptest.NewServer(fake)
			defer srv.Close()
			fake.Config.Endpoint = srv.URL
			s3, err := bucket.New(fake.Config)
			if err != nil {
				t.Fatal(err)
			}
			lead := &fakeLead{s3: s3, creates: creates, calls: map[string]int{}}
			ctx := t.Context()
			k := durable.NewKey()
			store := &api.Store{Environment: "p", Prefix: "environments/x/boxes/web", Owner: "1.2"}
			up := &durable.Store{Bucket: newLeadBucket(lead.call, "web", store)}

			data := bytes.Repeat([]byte("hutch!!!"), (3*durable.ChunkSize+800)/8) // four chunks
			f, st, err := up.PutFile(ctx, k, bytes.NewReader(data), int64(len(data)), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if st.Uploaded != 2 { // three equal chunks and a short one
				t.Fatalf("uploaded %d chunks, want 2", st.Uploaded)
			}
			name := durable.ManifestName(store.Prefix, store.Owner, 1)
			if err := up.PutManifest(ctx, k, name, &durable.Manifest{Created: time.Now(), Files: map[string]*durable.File{"rootfs.ext4": f}}); err != nil {
				t.Fatal(err)
			}
			wantPuts := 1
			if !creates {
				wantPuts = 3
			}
			if len(lead.puts) != wantPuts || lead.puts[len(lead.puts)-1] != name {
				t.Fatalf("through the lead: %v", lead.puts)
			}

			// Uploading the same chunks again writes nothing: they're there.
			if _, st, err := up.PutFile(ctx, k, bytes.NewReader(data), int64(len(data)), nil, nil); err != nil || st.Uploaded != 0 {
				t.Fatalf("again: %+v %v", st, err)
			}
			if err := up.Bucket.Put(ctx, durable.ChunkKey(f.Chunks[0]), []byte("x"), false); err == nil {
				t.Fatal("a worker overwrote a chunk")
			}
			if err := up.Bucket.Delete(ctx, name); err == nil {
				t.Fatal("a worker deleted an object")
			}

			// A restore signs its reads in one call.
			lead.calls = map[string]int{}
			down := &durable.Store{Bucket: newLeadBucket(lead.call, "web", nil)}
			m, err := down.GetManifest(ctx, k, name)
			if err != nil {
				t.Fatal(err)
			}
			out, err := os.Create(filepath.Join(t.TempDir(), "rootfs.ext4"))
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			if err := down.GetFile(ctx, k, m.Files["rootfs.ext4"], out); err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(out.Name())
			if !bytes.Equal(got, data) {
				t.Fatal("restored file differs")
			}
			if lead.calls[api.WorkerBucketSign] != 2 { // the manifest, then the chunks
				t.Fatalf("restore signed %d times, want 2", lead.calls[api.WorkerBucketSign])
			}
			if err := down.Bucket.Put(ctx, durable.ChunkKey(strings.Repeat("ab", 32)), []byte("x"), true); err == nil {
				t.Fatal("a restore's bucket wrote")
			}
		})
	}
}
