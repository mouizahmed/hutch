package durable

import (
	"bytes"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/budget"
)

// What a save of a box asks of the bucket when one chunk of its disk changed
// since the last.
func TestSaveRequestBudget(t *testing.T) {
	var requests atomic.Int64
	fake := bucket.NewFakeS3()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fake.ServeHTTP(w, r)
	}))
	defer ts.Close()
	cfg := fake.Config
	cfg.Endpoint = ts.URL
	bk, err := bucket.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s, k := &Store{Bucket: bk}, NewKey()
	disk := make([]byte, 4*ChunkSize)
	rand.Read(disk)
	save := func(name string, ref *File, change func(int) Change) *File {
		f, _, err := s.PutFile(t.Context(), k, bytes.NewReader(disk), int64(len(disk)), ref, change)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.PutManifest(t.Context(), k, name, &Manifest{Files: map[string]*File{"rootfs.ext4": f}}); err != nil {
			t.Fatal(err)
		}
		return f
	}
	first := save("manifests/1", nil, nil)
	disk[ChunkSize]++
	requests.Store(0)
	save("manifests/2", first, func(i int) Change {
		if i == 1 {
			return Changed
		}
		return Same
	})
	budget.Check(t, "save_bucket_requests", int(requests.Load()))
}
