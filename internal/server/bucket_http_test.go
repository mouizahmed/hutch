package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
)

func TestHTTPBucket(t *testing.T) {
	s := newTestServer(t)
	token := func(scope string) string {
		res, err := s.createToken(api.TokenCreateParams{Name: scope, Scopes: []string{scope}})
		if err != nil {
			t.Fatal(err)
		}
		return res.Secret
	}
	admin := token("admin")
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	// Unauthenticated requests are 401; non-admin tokens are 403.
	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/bucket", "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /v1/bucket = %d, want 401", resp.StatusCode)
	}
	for _, scope := range []string{"boxes:read", "boxes:write", "exec", "run"} {
		resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/bucket", token(scope), nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s token GET /v1/bucket = %d, want 403", scope, resp.StatusCode)
		}
	}
	if _, err := s.store.addTestEnvironment("github.com/acme/alpha", "alpha"); err != nil {
		t.Fatal(err)
	}
	projTok, err := s.createToken(api.TokenCreateParams{Name: "environment", Scopes: []string{"boxes:read", "boxes:write"}, Environment: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/bucket", projTok.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("environment-scoped token GET /v1/bucket = %d, want 403", resp.StatusCode)
	}

	envAdmin, err := s.createToken(api.TokenCreateParams{Name: "environment admin", Scopes: []string{"admin"}, Environment: "alpha"})
	refused := []string{token("boxes:write"), projTok.Secret}
	if err == nil {
		refused = append(refused, envAdmin.Secret)
	}
	for _, route := range []string{"PUT /v1/bucket", "PUT /v1/bucket/key", "PUT /v1/bucket/passphrase", "POST /v1/bucket/passphrase/check"} {
		method, path, _ := strings.Cut(route, " ")
		for _, secret := range refused {
			resp := doHTTPJSON(t, method, ts.URL+path, secret, map[string]any{})
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s without machine admin = %d, want 403", route, resp.StatusCode)
			}
		}
	}

	// Without a bucket configured, the response reports unconfigured with a warning.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/bucket", admin, nil)
	rawBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("unconfigured GET /v1/bucket = %d, %v", resp.StatusCode, err)
	}
	var unconfigured api.BucketInfo
	if err := json.Unmarshal(rawBody, &unconfigured); err != nil {
		t.Fatal(err)
	}
	if unconfigured.Configured || unconfigured.Healthy || !strings.Contains(unconfigured.Warning, "hutch machine bucket") {
		t.Fatalf("unconfigured = %+v", unconfigured)
	}

	// Configure a bucket with secret credentials and recovery passphrase.
	fake := bucket.NewFakeS3()
	fake.Config.Name = "hutch-backups-test"
	fake.Config.Region = "us-east-1"
	fake.Config.AccessKey = "AKIASECRETACCESSKEYTEST"
	fake.Config.SecretKey = "super-secret-bucket-key-material"
	passphrase := "correct-horse-battery-staple"

	s3srv := httptest.NewServer(fake)
	defer s3srv.Close()
	fake.Config.Endpoint = s3srv.URL

	if err := s.setBucket(t.Context(), api.BucketSetParams{Bucket: fake.Config, Passphrase: passphrase}); err != nil {
		t.Fatalf("setBucket: %v", err)
	}

	assertNoCredentials := func(body []byte) {
		t.Helper()
		text := string(body)
		for _, secret := range []string{
			fake.Config.AccessKey,
			fake.Config.SecretKey,
			passphrase,
			`"access_key"`,
			`"secret_key"`,
			`"passphrase"`,
		} {
			if strings.Contains(text, secret) {
				t.Fatalf("GET /v1/bucket leaked %q in response: %s", secret, text)
			}
		}
	}

	// Versioning & Object Lock both off: healthy is true with a protection warning, last_upload set.
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/bucket", admin, nil)
	rawBody, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("configured GET /v1/bucket = %d, %v", resp.StatusCode, err)
	}
	assertNoCredentials(rawBody)

	var got api.BucketInfo
	if err := json.Unmarshal(rawBody, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Configured || !got.Healthy || got.Name != fake.Config.Name || got.Provider != "S3-compatible" ||
		got.Endpoint != fake.Config.Endpoint || got.Region != fake.Config.Region ||
		got.Versioning != "off" || got.ObjectLock || got.LastUpload == nil || got.LastUpload.IsZero() ||
		!strings.Contains(got.Warning, "Versioning and Object Lock are off") {
		t.Fatalf("configured (no protection) = %+v", got)
	}

	// Enabling Object Lock and Versioning clears the protection warning.
	fake.Versioning = "Enabled"
	fake.ObjectLock = true
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/bucket", admin, nil)
	rawBody, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("locked GET /v1/bucket = %d, %v", resp.StatusCode, err)
	}
	assertNoCredentials(rawBody)
	var locked api.BucketInfo
	if err := json.Unmarshal(rawBody, &locked); err != nil {
		t.Fatal(err)
	}
	if !locked.Healthy || locked.Versioning != "enabled" || !locked.ObjectLock || locked.Warning != "" {
		t.Fatalf("configured (Object Lock enabled) = %+v", locked)
	}

	// Recording a backup upload advances last_upload.
	prevUpload := *locked.LastUpload
	time.Sleep(15 * time.Millisecond)
	if err := s.recordBackup(t.Context(), &api.Store{Environment: "p1", Prefix: "environments/p1/boxes/b1"}, "1.1", 1); err != nil {
		t.Fatal(err)
	}
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/bucket", admin, nil)
	rawBody, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	var afterSnap api.BucketInfo
	if err := json.Unmarshal(rawBody, &afterSnap); err != nil {
		t.Fatal(err)
	}
	if afterSnap.LastUpload == nil || !afterSnap.LastUpload.After(prevUpload) {
		t.Fatalf("last_upload did not advance after recordBackup: prev=%v got=%v", prevUpload, afterSnap.LastUpload)
	}

	// Resetting in-memory lastUpload (simulating restart) falls back to server/backups/ in the bucket.
	s.backupMu.Lock()
	s.lastUpload = time.Time{}
	s.backupMu.Unlock()
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/bucket", admin, nil)
	rawBody, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	assertNoCredentials(rawBody)
	var afterRestart api.BucketInfo
	if err := json.Unmarshal(rawBody, &afterRestart); err != nil {
		t.Fatal(err)
	}
	if afterRestart.LastUpload == nil || afterRestart.LastUpload.IsZero() {
		t.Fatalf("last_upload missing after restart fallback: %+v", afterRestart)
	}

	// When the bucket endpoint becomes unreachable, healthy is false and warning is populated.
	s3srv.Close()
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/bucket", admin, nil)
	rawBody, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("unreachable GET /v1/bucket = %d, %v", resp.StatusCode, err)
	}
	assertNoCredentials(rawBody)
	var unreachable api.BucketInfo
	if err := json.Unmarshal(rawBody, &unreachable); err != nil {
		t.Fatal(err)
	}
	if !unreachable.Configured || unreachable.Healthy || !strings.Contains(unreachable.Warning, "unreachable") {
		t.Fatalf("unreachable = %+v", unreachable)
	}
}

func TestBucketProviderInference(t *testing.T) {
	cases := []struct {
		endpoint string
		want     string
	}{
		{"", "AWS S3"},
		{"https://s3.us-east-1.amazonaws.com", "AWS S3"},
		{"https://abc123.r2.cloudflarestorage.com", "Cloudflare R2"},
		{"https://s3.us-west-004.backblazeb2.com", "Backblaze B2"},
		{"https://fsn1.your-objectstorage.com", "Hetzner Object Storage"},
		{"http://127.0.0.1:9000", "S3-compatible"},
	}
	for _, tc := range cases {
		if got := bucketProvider(tc.endpoint); got != tc.want {
			t.Errorf("bucketProvider(%q) = %q, want %q", tc.endpoint, got, tc.want)
		}
	}
}
