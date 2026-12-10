package bucket

import (
	"encoding/json"
	"os"
	"testing"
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
