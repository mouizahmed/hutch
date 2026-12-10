package bucket

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestS3ConditionalDelete(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusNoContent, nil},
		{http.StatusPreconditionFailed, ErrChanged},
		{http.StatusConflict, ErrChanged},
		{http.StatusNotFound, ErrNotFound},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete || r.Header.Get("If-Match") != `"listed"` ||
					!strings.Contains(r.Header.Get("Authorization"), ";if-match;") {
					t.Errorf("delete must carry a signed If-Match: %s %v", r.Method, r.Header)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			b, err := New(Config{Endpoint: srv.URL, Region: "test", Name: "test", AccessKey: "test", SecretKey: "test"})
			if err != nil {
				t.Fatal(err)
			}
			if err := b.DeleteIfMatch(t.Context(), "chunks/x", `"listed"`); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestS3ObjectETag(t *testing.T) {
	const etag = `"stored"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") == "2" {
			fmt.Fprint(w, `<ListBucketResult><Contents><Key>chunks/x</Key><ETag>&quot;stored&quot;</ETag><Size>4</Size></Contents></ListBucketResult>`)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Length", "4")
		if r.Method != http.MethodHead {
			fmt.Fprint(w, "data")
		}
	}))
	defer srv.Close()
	b, err := New(Config{Endpoint: srv.URL, Region: "test", Name: "test", AccessKey: "test", SecretKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	objects, err := b.List(t.Context(), "chunks/")
	if err != nil || len(objects) != 1 || objects[0].ETag != etag {
		t.Fatalf("listed objects: %+v, %v", objects, err)
	}
	object, err := b.Head(t.Context(), "chunks/x")
	if err != nil || object.ETag != etag {
		t.Fatalf("head: %+v, %v", object, err)
	}
	_, object, err = b.Fetch(t.Context(), "chunks/x")
	if err != nil || object.ETag != etag {
		t.Fatalf("fetch: %+v, %v", object, err)
	}
}

func TestS3PutIfAbsentConflictNotErrExists(t *testing.T) {
	for _, tc := range []struct {
		status     int
		wantExists bool
	}{
		{http.StatusPreconditionFailed, true},
		{http.StatusConflict, false},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			b, err := New(Config{Endpoint: srv.URL, Region: "test", Name: "test", AccessKey: "test", SecretKey: "test"})
			if err != nil {
				t.Fatal(err)
			}
			err = b.Put(t.Context(), "m/1", []byte("data"), true)
			if err == nil {
				t.Fatal("expected error")
			}
			if errors.Is(err, ErrExists) != tc.wantExists {
				t.Fatalf("status %d: err=%v, want ErrExists=%v", tc.status, err, tc.wantExists)
			}
		})
	}
}

func TestS3ListPaginationGuards(t *testing.T) {
	t.Run("truncated without token", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>`)
		}))
		defer srv.Close()
		b, err := New(Config{Endpoint: srv.URL, Region: "test", Name: "test", AccessKey: "test", SecretKey: "test"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.List(t.Context(), ""); err == nil {
			t.Fatal("expected error for truncated listing without token")
		}
	})

	t.Run("repeated token", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>same</NextContinuationToken></ListBucketResult>`)
		}))
		defer srv.Close()
		b, err := New(Config{Endpoint: srv.URL, Region: "test", Name: "test", AccessKey: "test", SecretKey: "test"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.List(t.Context(), ""); err == nil {
			t.Fatal("expected error for repeated continuation token")
		}
	})
}

func TestPresign(t *testing.T) {
	fake := NewFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	fake.Config.Endpoint = srv.URL
	s, err := New(fake.Config)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckPresignedCreate(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(t.Context(), "chunks/a b", []byte("data"), true); err != nil {
		t.Fatal(err)
	}
	get := s.Presign(http.MethodGet, "chunks/a b", nil, time.Minute)
	resp, err := http.Get(get)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "data" {
		t.Fatalf("presigned GET: %s %q", resp.Status, body)
	}
	// The signature covers the method, the key, and the expiry.
	for name, u := range map[string]string{
		"other key": strings.Replace(get, "a%20b", "a%20c", 1),
		"expired":   s.Presign(http.MethodGet, "chunks/a b", nil, -time.Minute),
	} {
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %s, want 403", name, resp.Status)
		}
	}
	req, _ := http.NewRequest(http.MethodDelete, get, nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("DELETE on a presigned GET: %s, want 403", resp.Status)
	}
}

func TestURLs(t *testing.T) {
	fake := NewFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	fake.Config.Endpoint = srv.URL
	s, err := New(fake.Config)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := s.Put(ctx, "lead/1", []byte("one"), true); err != nil {
		t.Fatal(err)
	}
	u := &URLs{
		Gets:  map[string]string{"lead/1": s.Presign(http.MethodGet, "lead/1", nil, time.Minute)},
		Puts:  map[string]string{"alive/w": s.Presign(http.MethodPut, "alive/w", nil, time.Minute)},
		Lists: map[string]string{"lead/": s.PresignList("lead/", time.Minute)},
	}
	if objs, err := u.List(ctx, "lead/"); err != nil || len(objs) != 1 || objs[0].Key != "lead/1" {
		t.Fatalf("list: %v %v", objs, err)
	}
	if data, err := u.Get(ctx, "lead/1"); err != nil || string(data) != "one" {
		t.Fatalf("get: %q %v", data, err)
	}
	if err := u.Put(ctx, "alive/w", []byte("x"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Get(ctx, "alive/w"); !errors.Is(err, ErrNoURL) {
		t.Fatalf("get without a URL: %v", err)
	}
	if err := u.Delete(ctx, "lead/1"); !errors.Is(err, ErrNoURL) {
		t.Fatalf("delete: %v", err)
	}
}
