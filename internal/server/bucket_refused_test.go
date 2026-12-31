package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
)

// Cloudflare R2's object keys may not read the bucket's settings.
func TestKeyThatCannotSeeVersions(t *testing.T) {
	s := newTestServer(t)
	fake := bucket.NewFakeS3()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("versioning") {
			http.Error(w, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	fake.Config.Endpoint = srv.URL

	wrong := fake.Config
	wrong.AccessKey = "no-such-key"
	err := s.setBucket(t.Context(), api.BucketSetParams{Bucket: wrong, Passphrase: "correct-horse-battery"})
	if err == nil || !strings.Contains(err.Error(), "check the access key and secret key") {
		t.Fatalf("setting a bucket with a wrong key: %v", err)
	}
	if err := s.setBucket(t.Context(), api.BucketSetParams{Bucket: fake.Config, Passphrase: "correct-horse-battery"}); err != nil {
		t.Fatal(err)
	}

	const plain = "This key can't see whether the bucket keeps old versions. Backups work."
	if got := s.bucketGet(t.Context()); !got.Healthy || got.Warning != plain || got.Versioning != "unknown" {
		t.Fatalf("status = %+v", got)
	}
	v := s.vault.Load()
	if c := bucketChecks(t.Context(), v, true)[0]; c.Status != "warn" || c.Detail != plain {
		t.Fatalf("doctor = %+v", c)
	}
	// Backups that are failing are never said to work.
	if c := bucketChecks(t.Context(), v, false)[0]; c.Status != "warn" || strings.Contains(c.Detail, "Backups work") {
		t.Fatalf("doctor with failing backups = %+v", c)
	}
	s.store.event("", "test", "a change")
	s.backupMu.Lock()
	s.backedUp, s.lastBackup = -1, time.Now().Add(-time.Hour)
	s.backupMu.Unlock()
	s.started = time.Now().Add(-time.Hour)
	if got := s.bucketGet(t.Context()); got.Warning == "" || strings.Contains(got.Warning, "Backups work") {
		t.Fatalf("status with failing backups = %+v", got)
	}
}
