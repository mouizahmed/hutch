// Package bucket talks to the one S3-compatible bucket that holds all durable state.
package bucket

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/sigv4"
)

// Config locates the bucket. An empty Endpoint means AWS S3 in Region.
type Config struct {
	Endpoint  string `json:"endpoint,omitempty"`
	Region    string `json:"region"`
	Name      string `json:"name"`
	AccessKey string `json:"access_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty"`
}

var (
	ErrNotFound = errors.New("not found")
	// ErrExists is returned by a conditional Put when the key is already there.
	ErrExists = errors.New("already exists")
	// ErrChanged is returned when a conditional delete no longer matches.
	ErrChanged = errors.New("object changed")
)

type Object struct {
	Key      string
	Size     int64
	Modified time.Time
	ETag     string
}

// Bucket is the operations Hutch needs: whole-object reads and writes, conditional
// creates, listing, and deletes.
type Bucket interface {
	// Put writes an object; with ifAbsent it fails with ErrExists instead of replacing one.
	Put(ctx context.Context, key string, data []byte, ifAbsent bool) error
	Get(ctx context.Context, key string) ([]byte, error)
	// Fetch is Get with the object's details, in one request.
	Fetch(ctx context.Context, key string) ([]byte, Object, error)
	Head(ctx context.Context, key string) (Object, error)
	Delete(ctx context.Context, key string) error
	// DeleteIfMatch deletes only the object with this ETag; otherwise ErrChanged.
	DeleteIfMatch(ctx context.Context, key, etag string) error
	List(ctx context.Context, prefix string) ([]Object, error)
}

type S3 struct {
	cfg    Config
	client *http.Client
}

func New(cfg Config) (*S3, error) {
	if cfg.Name == "" || cfg.Region == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("bucket: name, region, and credentials are required")
	}
	if cfg.Endpoint != "" {
		u, err := url.Parse(cfg.Endpoint)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return nil, fmt.Errorf("bucket endpoint %q: want https://host[:port]", cfg.Endpoint)
		}
	}
	tr := &http.Transport{
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &S3{cfg: cfg, client: &http.Client{Transport: tr, Timeout: 5 * time.Minute}}, nil
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
	_ = body.Close()
}

// url addresses AWS buckets virtual-hosted and others path-style, which every
// S3-compatible server supports.
func (s *S3) url(key string, query url.Values) *url.URL {
	var u *url.URL
	if s.cfg.Endpoint == "" {
		u = &url.URL{Scheme: "https", Host: fmt.Sprintf("%s.s3.%s.amazonaws.com", s.cfg.Name, s.cfg.Region), Path: "/" + key}
	} else {
		u, _ = url.Parse(strings.TrimRight(s.cfg.Endpoint, "/"))
		u.Path += "/" + s.cfg.Name + "/" + key
	}
	u.RawPath = sigv4.EscapePath(u.Path)
	u.RawQuery = sigv4.Query(query)
	return u
}

func (s *S3) do(ctx context.Context, method, key string, query url.Values, body []byte, header http.Header) (*http.Response, error) {
	u := s.url(key, query)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	for k, v := range header {
		req.Header[k] = v
	}
	creds := sigv4.Credentials{AccessKey: s.cfg.AccessKey, SecretKey: s.cfg.SecretKey}
	sigv4.Sign(req, body, "s3", s.cfg.Region, creds, time.Now())
	return send(s.client, req, key)
}

// send sends req, for key, mapping S3's errors to this package's.
func send(client *http.Client, req *http.Request, key string) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer drainAndClose(resp.Body)
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		switch resp.StatusCode {
		case http.StatusNotFound:
			return nil, fmt.Errorf("%s: %w", key, ErrNotFound)
		case http.StatusPreconditionFailed:
			if req.Header.Get("If-None-Match") != "" {
				return nil, fmt.Errorf("%s: %w", key, ErrExists)
			}
			if req.Header.Get("If-Match") != "" {
				return nil, fmt.Errorf("%s: %w", key, ErrChanged)
			}
		case http.StatusConflict:
			if req.Header.Get("If-Match") != "" {
				return nil, fmt.Errorf("%s: %w", key, ErrChanged)
			}
		}
		return nil, fmt.Errorf("bucket %s %s: %s: %s", req.Method, key, resp.Status, errorMessage(msg))
	}
	return resp, nil
}

func errorMessage(body []byte) string {
	var e struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(body, &e) == nil && e.Code != "" {
		return e.Code + ": " + e.Message
	}
	return strings.TrimSpace(string(body))
}

func (s *S3) Put(ctx context.Context, key string, data []byte, ifAbsent bool) error {
	h := http.Header{}
	if ifAbsent {
		h.Set("If-None-Match", "*")
	}
	resp, err := s.do(ctx, http.MethodPut, key, nil, data, h)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	return nil
}

// Create makes the bucket; S3 blocks public access to new buckets by default.
func (s *S3) Create(ctx context.Context) error {
	var body []byte
	if s.cfg.Region != "us-east-1" {
		var buf bytes.Buffer
		buf.WriteString(`<CreateBucketConfiguration><LocationConstraint>`)
		if err := xml.EscapeText(&buf, []byte(s.cfg.Region)); err != nil {
			return err
		}
		buf.WriteString(`</LocationConstraint></CreateBucketConfiguration>`)
		body = buf.Bytes()
	}
	resp, err := s.do(ctx, http.MethodPut, "", nil, body, nil)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	return nil
}

func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	data, _, err := s.Fetch(ctx, key)
	return data, err
}

func (s *S3) Fetch(ctx context.Context, key string) ([]byte, Object, error) {
	resp, err := s.do(ctx, http.MethodGet, key, nil, nil, nil)
	if err != nil {
		return nil, Object{}, err
	}
	return readObject(resp, key)
}

func readObject(resp *http.Response, key string) ([]byte, Object, error) {
	defer drainAndClose(resp.Body)
	data, err := io.ReadAll(resp.Body)
	mod, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
	return data, Object{Key: key, Size: int64(len(data)), Modified: mod, ETag: resp.Header.Get("ETag")}, err
}

func (s *S3) Head(ctx context.Context, key string) (Object, error) {
	resp, err := s.do(ctx, http.MethodHead, key, nil, nil, nil)
	if err != nil {
		return Object{}, err
	}
	drainAndClose(resp.Body)
	mod, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
	return Object{Key: key, Size: resp.ContentLength, Modified: mod, ETag: resp.Header.Get("ETag")}, nil
}

func (s *S3) Delete(ctx context.Context, key string) error {
	resp, err := s.do(ctx, http.MethodDelete, key, nil, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	return nil
}

func (s *S3) DeleteIfMatch(ctx context.Context, key, etag string) error {
	if etag == "" || etag == "*" {
		return fmt.Errorf("%s: conditional delete needs an object's ETag", key)
	}
	h := http.Header{}
	h.Set("If-Match", etag)
	resp, err := s.do(ctx, http.MethodDelete, key, nil, nil, h)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	return nil
}

// CheckConditionalDelete refuses endpoints that silently ignore If-Match.
// Probe before sweeping any chunks, including for buckets configured by older builds.
func CheckConditionalDelete(ctx context.Context, b Bucket) error {
	probe := "probe/gc-" + rand.Text()
	if err := b.Put(ctx, probe, []byte("probe"), true); err != nil {
		return err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = b.Delete(cleanCtx, probe)
	}()
	err := b.DeleteIfMatch(ctx, probe, `"00000000000000000000000000000000"`)
	if err == nil {
		return errors.New("bucket must support conditional deletes (If-Match) for garbage collection: it deleted an object whose ETag didn't match")
	}
	if !errors.Is(err, ErrChanged) {
		return fmt.Errorf("bucket must support conditional deletes (If-Match) for garbage collection: %w", err)
	}
	return nil
}

func (s *S3) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	token := ""
	seen := map[string]bool{}
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := s.do(ctx, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return nil, err
		}
		page, err := readList(resp.Body)
		if err != nil {
			return nil, err
		}
		out = append(out, page.objects...)
		if !page.truncated {
			return out, nil
		}
		if page.next == "" {
			return nil, errors.New("bucket list: truncated response without continuation token")
		}
		if seen[page.next] {
			return nil, errors.New("bucket list: repeated continuation token")
		}
		seen[page.next] = true
		token = page.next
	}
}

// Presign returns a URL anyone can send method to key with, without credentials,
// for expires. The conditional headers in header are signed, so a request must
// carry them as given.
func (s *S3) Presign(method, key string, header http.Header, expires time.Duration) string {
	return s.presign(method, key, nil, header, expires)
}

// PresignList returns a URL that lists the first page of objects under prefix,
// up to a thousand.
func (s *S3) PresignList(prefix string, expires time.Duration) string {
	return s.presign(http.MethodGet, "", url.Values{"list-type": {"2"}, "prefix": {prefix}}, nil, expires)
}

func (s *S3) presign(method, key string, query url.Values, header http.Header, expires time.Duration) string {
	u := s.url(key, query)
	req := &http.Request{Method: method, URL: u, Header: header.Clone()}
	if req.Header == nil {
		req.Header = http.Header{}
	}
	creds := sigv4.Credentials{AccessKey: s.cfg.AccessKey, SecretKey: s.cfg.SecretKey}
	sigv4.Presign(req, "s3", s.cfg.Region, creds, time.Now(), expires)
	return req.URL.String()
}

// CheckPresignedCreate reports whether the bucket enforces a signed If-None-Match
// on presigned PUTs: such a PUT must be refused without the header, and refused
// when the object exists. Workers given presigned chunk PUTs rely on both.
func CheckPresignedCreate(ctx context.Context, s *S3) error {
	probe := "probe/presign-" + rand.Text()
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.Delete(cleanCtx, probe)
	}()
	h := http.Header{"If-None-Match": {"*"}}
	u := s.Presign(http.MethodPut, probe, h, time.Minute)
	send := func(header http.Header) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, strings.NewReader("probe"))
		if err != nil {
			return 0, err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		resp, err := s.client.Do(req)
		if err != nil {
			return 0, err
		}
		drainAndClose(resp.Body)
		return resp.StatusCode, nil
	}
	code, err := send(nil)
	if err != nil {
		return err
	}
	if code/100 == 2 {
		return errors.New("the bucket accepted a presigned PUT without its signed If-None-Match")
	}
	if code, err = send(h); err != nil {
		return err
	}
	if code/100 != 2 {
		return fmt.Errorf("the bucket refused a presigned PUT: %d", code)
	}
	if code, err = send(h); err != nil {
		return err
	}
	if code != http.StatusPreconditionFailed {
		return fmt.Errorf("the bucket let a presigned PUT with If-None-Match: * replace an object (%d)", code)
	}
	return nil
}

type listPage struct {
	objects   []Object
	truncated bool
	next      string
}

// readList reads a page of a ListObjectsV2 response, and closes body.
func readList(body io.ReadCloser) (listPage, error) {
	defer drainAndClose(body)
	var page struct {
		Contents []struct {
			Key          string    `xml:"Key"`
			Size         int64     `xml:"Size"`
			LastModified time.Time `xml:"LastModified"`
			ETag         string    `xml:"ETag"`
		} `xml:"Contents"`
		IsTruncated           bool   `xml:"IsTruncated"`
		NextContinuationToken string `xml:"NextContinuationToken"`
	}
	if err := xml.NewDecoder(body).Decode(&page); err != nil {
		return listPage{}, fmt.Errorf("bucket list: %w", err)
	}
	out := listPage{truncated: page.IsTruncated, next: page.NextContinuationToken}
	for _, c := range page.Contents {
		out.objects = append(out.objects, Object{Key: c.Key, Size: c.Size, Modified: c.LastModified, ETag: c.ETag})
	}
	return out, nil
}

// Protection is what lets an operator recover objects a key holder replaced or
// deleted: the bucket's versioning, and its Object Lock.
type Protection struct {
	Versioning string // "Enabled", "Suspended", or "" (never enabled)
	ObjectLock bool
}

// Protection reads the bucket's versioning and Object Lock settings. A provider
// without the API returns an error.
func (s *S3) Protection(ctx context.Context) (Protection, error) {
	var p Protection
	resp, err := s.do(ctx, http.MethodGet, "", url.Values{"versioning": {""}}, nil, nil)
	if err != nil {
		return p, err
	}
	var v struct {
		Status string `xml:"Status"`
	}
	err = xml.NewDecoder(resp.Body).Decode(&v)
	drainAndClose(resp.Body)
	if err != nil {
		return p, fmt.Errorf("bucket versioning: %w", err)
	}
	p.Versioning = v.Status
	resp, err = s.do(ctx, http.MethodGet, "", url.Values{"object-lock": {""}}, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return p, nil
	}
	if err != nil {
		// AWS answers 404 ObjectLockConfigurationNotFoundError; others may
		// not have the API.
		if strings.Contains(err.Error(), "ObjectLockConfigurationNotFound") || strings.Contains(err.Error(), "NotImplemented") {
			return p, nil
		}
		return p, err
	}
	var l struct {
		Enabled string `xml:"ObjectLockEnabled"`
	}
	err = xml.NewDecoder(resp.Body).Decode(&l)
	drainAndClose(resp.Body)
	p.ObjectLock = l.Enabled == "Enabled"
	return p, err
}
