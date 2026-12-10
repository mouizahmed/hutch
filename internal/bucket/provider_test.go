package bucket

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestProvider runs the bucket's capability probes against a real bucket, given
// as a Config in JSON in HUTCH_TEST_BUCKET; HUTCH_TEST_CREATE=1 creates it first.
func TestProvider(t *testing.T) {
	raw := os.Getenv("HUTCH_TEST_BUCKET")
	if raw == "" {
		t.Skip("HUTCH_TEST_BUCKET is not set")
	}
	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("HUTCH_TEST_CREATE") == "1" {
		if err := s.Create(t.Context()); err != nil {
			t.Logf("create: %v", err)
		}
	}
	if err := CheckConditionalDelete(t.Context(), s); err != nil {
		t.Errorf("conditional delete: %v", err)
	}
	if err := CheckPresignedCreate(t.Context(), s); err != nil {
		t.Errorf("presigned create: %v", err)
	}
	// Workers' heartbeat and lead record URLs last a week.
	key := "probe/week"
	if err := s.Put(t.Context(), key, []byte("x"), false); err != nil {
		t.Fatal(err)
	}
	defer s.Delete(context.WithoutCancel(t.Context()), key)
	if _, _, err := FetchURL(t.Context(), s.Presign(http.MethodGet, key, nil, 7*24*time.Hour), key); err != nil {
		t.Errorf("week-long presigned GET: %v", err)
	}
}

func TestProviderProtection(t *testing.T) {
	raw := os.Getenv("HUTCH_TEST_BUCKET")
	if raw == "" {
		t.Skip("HUTCH_TEST_BUCKET is not set")
	}
	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Protection(t.Context())
	t.Logf("versioning %q, object lock %v, err %v", p.Versioning, p.ObjectLock, err)
}

// TestProviderLock checks Locker against a real bucket created with Object
// Lock, given like HUTCH_TEST_BUCKET in HUTCH_TEST_LOCK_BUCKET: a locked version
// can't be deleted, a plain delete only hides it, and it stays listed and readable.
func TestProviderLock(t *testing.T) {
	raw := os.Getenv("HUTCH_TEST_LOCK_BUCKET")
	if raw == "" {
		t.Skip("HUTCH_TEST_LOCK_BUCKET is not set")
	}
	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if p, err := s.Protection(ctx); err != nil || !p.ObjectLock {
		t.Fatalf("protection: %+v %v", p, err)
	}
	key := "probe/lock-" + time.Now().Format("150405.000")
	if err := s.PutLocked(ctx, key, []byte("head"), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, key); err != nil {
		t.Fatalf("plain delete: %v", err)
	}
	vs, err := s.Versions(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	markers := 0
	for _, v := range vs {
		if v.Marker {
			markers++
		} else {
			id = v.ID
		}
	}
	if id == "" || markers != 1 {
		t.Fatalf("versions after a plain delete: %+v", vs)
	}
	if data, err := s.GetVersion(ctx, key, id); err != nil || string(data) != "head" {
		t.Fatalf("hidden version: %q %v", data, err)
	}
	if err := s.DeleteVersion(ctx, key, id); err == nil {
		t.Fatal("deleted a locked version")
	}
}
