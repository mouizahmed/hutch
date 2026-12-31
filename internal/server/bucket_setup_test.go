package server

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
)

const setupPassphrase = "recovery passphrase"

// servedBucket is a fake S3 bucket whose requests go through before, which may
// answer one itself.
func servedBucket(t *testing.T, before func(http.ResponseWriter, *http.Request) bool) *bucket.FakeS3 {
	t.Helper()
	fake := bucket.NewFakeS3()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if before == nil || !before(w, r) {
			fake.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	fake.Config.Endpoint = srv.URL
	return fake
}

func setUpBucket(t *testing.T, s *Server, cfg bucket.Config, passphrase string) error {
	t.Helper()
	raw, err := json.Marshal(api.ServerInitParams{Bucket: cfg, Passphrase: passphrase})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.serverInit(t.Context(), raw, nil)
	return err
}

func startIn(t *testing.T, dir string) *Server {
	t.Helper()
	s, err := New(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.keyProxy.Shutdown()
		s.store.close()
	})
	return s
}

func wantNoBucket(t *testing.T, s *Server) {
	t.Helper()
	if s.vault.Load() != nil {
		t.Fatal("the machine uses the bucket after a failed setup")
	}
	if _, err := os.Stat(filepath.Join(s.cfg.Dir, "bucket.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed setup left bucket.json: %v", err)
	}
}

func wantRestorable(t *testing.T, fake *bucket.FakeS3) {
	t.Helper()
	b, err := bucket.New(fake.Config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restoreFromBucket(t.Context(), t.TempDir(), fake.Config, setupPassphrase, "", b); err != nil {
		t.Fatalf("restore from the bucket: %v", err)
	}
}

// Setup stopped after any request to the bucket leaves the machine without one,
// and a restart and a retry finish it.
func TestSetupCutOffAtEveryStep(t *testing.T) {
	for stop := 0; ; stop++ {
		var mu sync.Mutex
		left := stop
		fake := servedBucket(t, func(w http.ResponseWriter, _ *http.Request) bool {
			mu.Lock()
			defer mu.Unlock()
			if left == 0 {
				http.Error(w, "cut off", http.StatusForbidden)
				return true
			}
			left--
			return false
		})
		dir := t.TempDir()
		s := startIn(t, dir)
		err := setUpBucket(t, s, fake.Config, setupPassphrase)
		mu.Lock()
		left = -1
		mu.Unlock()
		if err == nil {
			// Only the clean-up of the probe and reads that may fail were left.
			wantRestorable(t, fake)
			if stop < 10 {
				t.Fatalf("setup succeeded with only %d requests", stop)
			}
			return
		}
		wantNoBucket(t, s)
		s = startIn(t, dir)
		if err := setUpBucket(t, s, fake.Config, setupPassphrase); err != nil {
			t.Fatalf("retry after a stop at request %d: %v", stop, err)
		}
		if s.vault.Load() == nil {
			t.Fatalf("retry after a stop at request %d set no bucket", stop)
		}
		wantRestorable(t, fake)
	}
}

// The last step is this machine's own: the bucket is complete by then.
func TestSetupCutOffBeforeBucketJSON(t *testing.T) {
	fake := servedBucket(t, nil)
	dir := t.TempDir()
	s := startIn(t, dir)
	path := filepath.Join(dir, "bucket.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := setUpBucket(t, s, fake.Config, setupPassphrase); err == nil {
		t.Fatal("setup succeeded without writing bucket.json")
	}
	if s.vault.Load() != nil {
		t.Fatal("the machine uses a bucket it didn't record")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	s = startIn(t, dir)
	if err := setUpBucket(t, s, fake.Config, setupPassphrase); err != nil {
		t.Fatalf("retry: %v", err)
	}
	wantRestorable(t, fake)
}

func TestSetupRefusesABucketInUse(t *testing.T) {
	ctx := t.Context()
	// ownKeys leaves what a setup of s cut off after server/master does.
	ownKeys := func(s *Server, fake *bucket.FakeS3) {
		fake.Put(ctx, "server/master", durable.Wrap(s.master, setupPassphrase).Marshal(), true)
	}
	for name, tc := range map[string]struct {
		fill func(*Server, *bucket.FakeS3)
		want string
	}{
		"other objects":  {func(_ *Server, f *bucket.FakeS3) { f.Put(ctx, "photos/1.jpg", []byte("x"), true) }, "isn't empty"},
		"chunks alone":   {func(_ *Server, f *bucket.FakeS3) { f.Put(ctx, "chunks/ab", []byte("x"), true) }, "isn't empty"},
		"a format alone": {func(_ *Server, f *bucket.FakeS3) { f.Put(ctx, "format", []byte("x"), true) }, "isn't empty"},
		"own keys and more": {func(s *Server, f *bucket.FakeS3) {
			ownKeys(s, f)
			f.Put(ctx, "environments/p/boxes/b/0000000001", []byte("x"), true)
		}, "more of this machine's backups"},
		"another passphrase": {func(s *Server, f *bucket.FakeS3) {
			f.Put(ctx, "server/master", durable.Wrap(s.master, "an older passphrase").Marshal(), true)
		}, "don't open with this passphrase"},
		"another machine": {func(_ *Server, f *bucket.FakeS3) {
			if err := setUpBucket(t, startIn(t, t.TempDir()), f.Config, setupPassphrase); err != nil {
				t.Fatal(err)
			}
		}, "another Hutch machine's backups"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := servedBucket(t, nil)
			s := startIn(t, t.TempDir())
			tc.fill(s, fake)
			before, _ := fake.List(ctx, "")
			err := setUpBucket(t, s, fake.Config, setupPassphrase)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("setup = %v, want %q", err, tc.want)
			}
			wantNoBucket(t, s)
			after, _ := fake.List(ctx, "")
			if len(after) != len(before) {
				t.Fatalf("a refused setup changed the bucket: %v, then %v", before, after)
			}
		})
	}
}

// With Object Lock, what was deleted is still there, hidden.
func TestSetupRefusesHiddenHeads(t *testing.T) {
	ctx := t.Context()
	s := startIn(t, t.TempDir())
	lm := bucket.NewLockMem()
	if _, err := s.checkUnused(ctx, lm, setupPassphrase); err != nil {
		t.Fatalf("an empty locked bucket: %v", err)
	}
	const head = "heads/environments/p/boxes/b/0000000001"
	if err := lm.PutLocked(ctx, head, []byte("head"), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := lm.Delete(ctx, head); err != nil {
		t.Fatal(err)
	}
	if _, err := s.checkUnused(ctx, lm, setupPassphrase); err == nil || !strings.Contains(err.Error(), "use a new bucket") {
		t.Fatalf("a bucket with a hidden head: %v", err)
	}
}

func TestTwoSetupsAtOnce(t *testing.T) {
	// Each bucket's first request waits for the other setup's, for a moment:
	// two setups that don't exclude each other both get through.
	var arrived sync.WaitGroup
	arrived.Add(2)
	both := make(chan struct{})
	go func() { arrived.Wait(); close(both) }()
	s := startIn(t, t.TempDir())
	fakes := make([]*bucket.FakeS3, 2)
	for i := range fakes {
		var once sync.Once
		fakes[i] = servedBucket(t, func(http.ResponseWriter, *http.Request) bool {
			once.Do(func() {
				arrived.Done()
				select {
				case <-both:
				case <-time.After(time.Second):
				}
			})
			return false
		})
	}
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range fakes {
		wg.Go(func() { errs[i] = setUpBucket(t, s, fakes[i].Config, setupPassphrase) })
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("two setups at once: %v and %v", errs[0], errs[1])
	}
	for i, err := range errs {
		objs, _ := fakes[i].List(t.Context(), "")
		if err != nil && len(objs) != 0 {
			t.Fatalf("the refused setup wrote %v", objs)
		}
	}
}

// deniedBucket refuses one kind of call, as a key without the permission does.
type deniedBucket struct {
	bucket.Bucket
	deny string
}

var errDenied = errors.New("AccessDenied")

func (b deniedBucket) List(ctx context.Context, prefix string) ([]bucket.Object, error) {
	if b.deny == "list" {
		return nil, errDenied
	}
	return b.Bucket.List(ctx, prefix)
}

func (b deniedBucket) Put(ctx context.Context, key string, data []byte, ifAbsent bool) error {
	switch b.deny {
	case "write":
		return errDenied
	case "conditional writes":
		ifAbsent = false
	}
	return b.Bucket.Put(ctx, key, data, ifAbsent)
}

func (b deniedBucket) Fetch(ctx context.Context, key string) ([]byte, bucket.Object, error) {
	if b.deny == "read" {
		return nil, bucket.Object{}, errDenied
	}
	return b.Bucket.Fetch(ctx, key)
}

func (b deniedBucket) DeleteIfMatch(ctx context.Context, key, etag string) error {
	switch b.deny {
	case "delete":
		return errDenied
	case "conditional deletes":
		return b.Delete(ctx, key)
	}
	return b.Bucket.DeleteIfMatch(ctx, key, etag)
}

func TestCheckBucketNamesWhatIsMissing(t *testing.T) {
	for deny, want := range map[string]string{
		"list": "permission to list", "write": "permission to write", "read": "permission to read",
		"delete": "permission to delete", "conditional writes": "(If-None-Match)", "conditional deletes": "(If-Match)",
	} {
		err := checkBucket(t.Context(), deniedBucket{bucket.NewMem(), deny})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("without %s: %v, want %q", deny, err, want)
		}
	}
	mem := bucket.NewMem()
	if err := checkBucket(t.Context(), mem); err != nil {
		t.Fatal(err)
	}
	if objs, _ := mem.List(t.Context(), ""); len(objs) != 0 {
		t.Fatalf("the check left %v", objs)
	}
}

// A key replaced while a handover waits for it is the one the new lead gets.
func TestKeyReplacedDuringHandover(t *testing.T) {
	var held sync.Once
	hold := make(chan struct{})
	reached := make(chan struct{})
	fake := servedBucket(t, func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.Header.Get("Authorization"), "new-access") {
			held.Do(func() {
				close(reached)
				<-hold
			})
		}
		return false
	})
	fake.Keys = map[string]string{"new-access": "new-secret"}
	s, err := New(Config{Dir: filepath.Join(t.TempDir(), "state"), Local: "w0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := setUpBucket(t, s, fake.Config, setupPassphrase); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.ensureLink("203.0.113.7"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w0", "lead"); err != nil {
		t.Fatal(err)
	}
	var taken api.TakeLeadParams
	serveWorker(t, s, "w1", api.Worker{ID: "w1", Name: "next", Online: true, Version: version.String()}, rpc.Mux{
		api.WorkerTakeLead: func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			return nil, rpc.Decode(params, &taken)
		},
	})
	mux := s.apiMux()

	replaced := make(chan error, 1)
	go func() {
		raw, _ := json.Marshal(api.BucketKeyParams{AccessKey: "new-access", SecretKey: "new-secret"})
		_, err := mux[api.BucketKey](context.Background(), raw, nil)
		replaced <- err
	}()
	<-reached
	handed := make(chan error, 1)
	go func() {
		handed <- s.handOver(context.Background(), api.MachineLeadParams{ID: "w1", Address: "203.0.113.8"}, nil, nil)
	}()
	waitFor(t, "the handover to stop changes", func() bool { closed, _ := s.gate.state(); return closed })
	close(hold)
	if err := <-replaced; err != nil {
		t.Fatal(err)
	}
	if err := <-handed; err != nil {
		t.Fatal(err)
	}
	if taken.Bucket.AccessKey != "new-access" {
		t.Fatalf("the new lead got the key %s", taken.Bucket.AccessKey)
	}
}

// A revoked or expired key is replaced without ever being used again, also when
// the provider keeps the access key and only the secret changes.
func TestReplaceRevokedBucketKey(t *testing.T) {
	for _, access := range []string{"new-access", "fake-access"} {
		fake := servedBucket(t, nil)
		s := startIn(t, t.TempDir())
		if err := setUpBucket(t, s, fake.Config, setupPassphrase); err != nil {
			t.Fatal(err)
		}
		fake.Config.AccessKey, fake.Config.SecretKey = access, "new-secret"
		if _, err := s.bucketKey(t.Context(), api.BucketKeyParams{AccessKey: access, SecretKey: "new-secret"}, nil); err != nil {
			t.Fatalf("replace the revoked key with %s: %v", access, err)
		}
		if got := s.vault.Load().cfg.SecretKey; got != "new-secret" {
			t.Fatal("the machine kept the old secret")
		}
	}
}
