package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
)

const changedPassphrase = "a different passphrase"

func opensWith(t *testing.T, fake *bucket.FakeS3, passphrase string) error {
	t.Helper()
	b, err := bucket.New(fake.Config)
	if err != nil {
		t.Fatal(err)
	}
	_, err = restoreFromBucket(t.Context(), t.TempDir(), fake.Config, passphrase, "", b)
	return err
}

func TestBucketRoutes(t *testing.T) {
	fake := servedBucket(t, nil)
	s := startIn(t, t.TempDir())
	v1 := adminAPI(t, s)
	body := func(v any) string {
		b, _ := json.Marshal(v)
		return string(b)
	}
	info := func(answer []byte) {
		var got api.BucketInfo
		if err := json.Unmarshal(answer, &got); err != nil || !got.Configured || got.Name != fake.Config.Name {
			t.Fatalf("answer: %s", answer)
		}
	}
	check := func(passphrase string, want bool) {
		var got api.BucketPassphraseCheck
		if err := json.Unmarshal(v1("POST", "/v1/bucket/passphrase/check", body(api.BucketPassphraseParams{Passphrase: passphrase}), http.StatusOK), &got); err != nil || got.OK != want {
			t.Fatalf("check = %v, %v, want %v", got.OK, err, want)
		}
	}

	add := body(api.BucketSetParams{Bucket: fake.Config, Passphrase: setupPassphrase})
	info(v1("PUT", "/v1/bucket", add, http.StatusOK))
	v1("PUT", "/v1/bucket", add, http.StatusConflict)

	fake.Keys = map[string]string{"new-access": "new-secret"}
	info(v1("PUT", "/v1/bucket/key", `{"access_key":"new-access","secret_key":"new-secret"}`, http.StatusOK))
	fake.Config.AccessKey, fake.Config.SecretKey = "new-access", "new-secret"

	v1("PUT", "/v1/bucket/passphrase", `{"passphrase":"too short"}`, http.StatusBadRequest)
	info(v1("PUT", "/v1/bucket/passphrase", body(api.BucketPassphraseParams{Passphrase: changedPassphrase}), http.StatusOK))
	check(changedPassphrase, true)
	check(setupPassphrase, false)
	if err := opensWith(t, fake, changedPassphrase); err != nil {
		t.Fatalf("restore with the new passphrase: %v", err)
	}
	if err := opensWith(t, fake, setupPassphrase); err == nil {
		t.Fatal("the old passphrase still restores")
	}
}

// A bucket that isn't this machine's is never written to.
func TestPassphraseChangeKeepsOtherBucket(t *testing.T) {
	fake := servedBucket(t, nil)
	s := startIn(t, t.TempDir())
	if err := setUpBucket(t, s, fake.Config, setupPassphrase); err != nil {
		t.Fatal(err)
	}
	s.master = durable.NewKey()
	adminAPI(t, s)("PUT", "/v1/bucket/passphrase", `{"passphrase":"`+changedPassphrase+`"}`, http.StatusConflict)
	if err := opensWith(t, fake, setupPassphrase); err != nil {
		t.Fatalf("the bucket's keys were replaced: %v", err)
	}
}

// Stopped after any request to the bucket, a change leaves the old passphrase
// working, and a retry finishes it.
func TestPassphraseChangeCutOffAtEveryStep(t *testing.T) {
	var mu sync.Mutex
	left := -1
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
	cutAfter := func(n int) {
		mu.Lock()
		left = n
		mu.Unlock()
	}
	s := startIn(t, t.TempDir())
	if err := setUpBucket(t, s, fake.Config, setupPassphrase); err != nil {
		t.Fatal(err)
	}
	// Unchanged bytes still open with the old passphrase, without deriving its
	// key again: each derivation takes 256 MiB.
	keys := func() string {
		b, err := s.vault.Load().bucket.Get(t.Context(), "server/master")
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before := keys()
	for stop := 0; ; stop++ {
		cutAfter(stop)
		err := s.setPassphrase(t.Context(), api.BucketPassphraseParams{Passphrase: changedPassphrase})
		cutAfter(-1)
		if err == nil {
			break
		}
		if keys() != before {
			t.Fatalf("stopped at request %d: the bucket's keys changed", stop)
		}
	}
	if err := opensWith(t, fake, changedPassphrase); err != nil {
		t.Fatal(err)
	}
}

func TestPassphraseCheckOneAtATime(t *testing.T) {
	var mu sync.Mutex
	var hold, held chan struct{}
	fake := servedBucket(t, func(_ http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		wait, reached := hold, held
		hold = nil
		mu.Unlock()
		if wait != nil {
			close(reached)
			<-wait
		}
		return false
	})
	s := startIn(t, t.TempDir())
	if err := setUpBucket(t, s, fake.Config, setupPassphrase); err != nil {
		t.Fatal(err)
	}
	release, reached := make(chan struct{}), make(chan struct{})
	mu.Lock()
	hold, held = release, reached
	mu.Unlock()
	v1 := adminAPI(t, s)
	check := `{"passphrase":"` + setupPassphrase + `"}`
	first := make(chan struct{})
	go func() {
		defer close(first)
		v1("POST", "/v1/bucket/passphrase/check", check, http.StatusOK)
	}()
	defer func() {
		close(release)
		<-first
	}()
	select {
	case <-reached:
	case <-first:
		t.FailNow()
	}
	v1("POST", "/v1/bucket/passphrase/check", check, http.StatusTooManyRequests)
}

// A caller that gives up doesn't stop a change to the bucket halfway.
func TestBucketChangeOutlivesItsCaller(t *testing.T) {
	ctx, giveUp := context.WithCancel(t.Context())
	fake := servedBucket(t, func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/server/master") {
			giveUp()
		}
		return false
	})
	s := startIn(t, t.TempDir())
	token, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(api.BucketSetParams{Bucket: fake.Config, Passphrase: setupPassphrase})
	req := httptest.NewRequestWithContext(ctx, "PUT", "http://localhost/v1/bucket", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+token.Secret)
	s.HTTPHandler().ServeHTTP(httptest.NewRecorder(), req)
	if s.vault.Load() == nil {
		t.Fatal("the machine has no bucket: the caller giving up stopped the setup")
	}
}
