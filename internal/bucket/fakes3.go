package bucket

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/sigv4"
)

// FakeS3 serves a Mem bucket over the S3 API, path-style, for tests. Presigned
// requests have their signatures checked, the way a provider that enforces signed
// headers does; header-signed ones (New's client) only need the right access key.
type FakeS3 struct {
	*Mem
	Config Config
	// Keys are more access keys it accepts, to their secrets.
	Keys map[string]string
	// Versioning is the status it reports, "" for never enabled.
	Versioning string
	// ObjectLock reports ObjectLockEnabled when true.
	ObjectLock bool
	// NoCreates makes it ignore If-None-Match on presigned PUTs, as a provider
	// that doesn't enforce presigned creates does.
	NoCreates bool
}

// secret is the secret of access key ak, if the bucket accepts it.
func (f *FakeS3) secret(ak string) (string, bool) {
	if ak == f.Config.AccessKey {
		return f.Config.SecretKey, true
	}
	s, ok := f.Keys[ak]
	return s, ok
}

// NewFakeS3 serves an empty bucket; give Config's endpoint once it's listening.
func NewFakeS3() *FakeS3 {
	return &FakeS3{Mem: NewMem(), Config: Config{Region: "test", Name: "fake", AccessKey: "fake-access", SecretKey: "fake-secret"}}
}

func (f *FakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/"+f.Config.Name)
	if !ok || (rest != "" && !strings.HasPrefix(rest, "/")) {
		http.Error(w, "NoSuchBucket", http.StatusNotFound)
		return
	}
	key := strings.TrimPrefix(rest, "/")
	if r.URL.Query().Has("X-Amz-Signature") {
		ak, _, _ := strings.Cut(r.URL.Query().Get("X-Amz-Credential"), "/")
		sk, known := f.secret(ak)
		creds := sigv4.Credentials{AccessKey: ak, SecretKey: sk}
		if err := sigv4.VerifyPresigned(r, "s3", f.Config.Region, creds, time.Now()); !known || err != nil {
			if err == nil {
				err = errors.New("unknown access key")
			}
			http.Error(w, "<Error><Code>AccessDenied</Code><Message>"+err.Error()+"</Message></Error>", http.StatusForbidden)
			return
		}
	} else {
		_, cred, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
		ak, _, _ := strings.Cut(cred, "/")
		if _, ok := f.secret(ak); !ok || ak == "" {
			http.Error(w, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
			return
		}
	}
	ctx := r.Context()
	switch {
	case r.Method == http.MethodGet && key == "" && r.URL.Query().Has("versioning"):
		fmt.Fprintf(w, "<VersioningConfiguration><Status>%s</Status></VersioningConfiguration>", f.Versioning)
	case r.Method == http.MethodGet && key == "" && r.URL.Query().Has("object-lock"):
		if f.ObjectLock {
			_, _ = w.Write([]byte("<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>"))
		} else {
			http.Error(w, "<Error><Code>ObjectLockConfigurationNotFoundError</Code></Error>", http.StatusNotFound)
		}
	case r.Method == http.MethodGet && key == "" && r.URL.Query().Get("list-type") == "2":
		objs, _ := f.List(ctx, r.URL.Query().Get("prefix"))
		type content struct {
			Key          string    `xml:"Key"`
			Size         int64     `xml:"Size"`
			LastModified time.Time `xml:"LastModified"`
			ETag         string    `xml:"ETag"`
		}
		var page struct {
			XMLName  xml.Name  `xml:"ListBucketResult"`
			Contents []content `xml:"Contents"`
		}
		for _, o := range objs {
			page.Contents = append(page.Contents, content{o.Key, o.Size, o.Modified, o.ETag})
		}
		_ = xml.NewEncoder(w).Encode(page)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		data, o, err := f.Fetch(ctx, key)
		if err != nil {
			http.Error(w, "NoSuchKey", http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", o.ETag)
		w.Header().Set("Last-Modified", o.Modified.UTC().Format(http.TimeFormat))
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			return
		}
		_, _ = w.Write(data)
	case r.Method == http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ifAbsent := r.Header.Get("If-None-Match") == "*" && !(f.NoCreates && r.URL.Query().Has("X-Amz-Signature"))
		if err := f.Put(ctx, key, data, ifAbsent); errors.Is(err, ErrExists) {
			http.Error(w, "PreconditionFailed", http.StatusPreconditionFailed)
		}
	case r.Method == http.MethodDelete:
		var err error
		if etag := r.Header.Get("If-Match"); etag != "" {
			err = f.DeleteIfMatch(ctx, key, etag)
		} else {
			err = f.Delete(ctx, key)
		}
		switch {
		case errors.Is(err, ErrChanged):
			http.Error(w, "PreconditionFailed", http.StatusPreconditionFailed)
		case errors.Is(err, ErrNotFound):
			http.Error(w, "NoSuchKey", http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		http.Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed)
	}
}
