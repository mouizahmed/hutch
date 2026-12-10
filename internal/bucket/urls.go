package bucket

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// URLs is the bucket as a machine without its key reaches it: through presigned
// URLs, by key (or by prefix, for a list), and only for what it was given URLs
// for. Anything else fails with ErrNoURL.
type URLs struct {
	Gets  map[string]string `json:"get,omitempty"`
	Heads map[string]string `json:"head,omitempty"`
	// Put URLs that were signed with If-None-Match only create.
	Puts map[string]string `json:"put,omitempty"`
	// List URLs list a prefix's first page, up to a thousand objects.
	Lists map[string]string `json:"list,omitempty"`
	// Expires is when the first of them stops working.
	Expires time.Time `json:"expires"`
}

// ErrNoURL is an operation a URLs bucket wasn't given a URL for.
var ErrNoURL = errors.New("no presigned URL for it")

var urlClient = &http.Client{Transport: &http.Transport{
	MaxIdleConns:        64,
	MaxIdleConnsPerHost: 32,
	IdleConnTimeout:     90 * time.Second,
	ForceAttemptHTTP2:   true,
}, Timeout: 5 * time.Minute}

// SendURL sends method to a presigned URL for key, with header and body.
func SendURL(ctx context.Context, method, u, key string, header http.Header, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	for k, v := range header {
		req.Header[k] = v
	}
	return send(urlClient, req, key)
}

func (u *URLs) url(m map[string]string, op, key string) (string, error) {
	if s, ok := m[key]; ok {
		return s, nil
	}
	return "", fmt.Errorf("%s %s: %w", op, key, ErrNoURL)
}

func (u *URLs) Put(ctx context.Context, key string, data []byte, ifAbsent bool) error {
	s, err := u.url(u.Puts, "put", key)
	if err != nil {
		return err
	}
	h := http.Header{}
	if ifAbsent {
		h.Set("If-None-Match", "*")
	}
	resp, err := SendURL(ctx, http.MethodPut, s, key, h, data)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	return nil
}

func (u *URLs) Get(ctx context.Context, key string) ([]byte, error) {
	data, _, err := u.Fetch(ctx, key)
	return data, err
}

func (u *URLs) Fetch(ctx context.Context, key string) ([]byte, Object, error) {
	s, err := u.url(u.Gets, "get", key)
	if err != nil {
		return nil, Object{}, err
	}
	return FetchURL(ctx, s, key)
}

// FetchURL reads key through a presigned GET.
func FetchURL(ctx context.Context, u, key string) ([]byte, Object, error) {
	resp, err := SendURL(ctx, http.MethodGet, u, key, nil, nil)
	if err != nil {
		return nil, Object{}, err
	}
	return readObject(resp, key)
}

// HeadURL reads key's details through a presigned HEAD.
func HeadURL(ctx context.Context, u, key string) (Object, error) {
	resp, err := SendURL(ctx, http.MethodHead, u, key, nil, nil)
	if err != nil {
		return Object{}, err
	}
	drainAndClose(resp.Body)
	mod, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
	return Object{Key: key, Size: resp.ContentLength, Modified: mod, ETag: resp.Header.Get("ETag")}, nil
}

func (u *URLs) Head(ctx context.Context, key string) (Object, error) {
	s, err := u.url(u.Heads, "head", key)
	if err != nil {
		return Object{}, err
	}
	return HeadURL(ctx, s, key)
}

func (u *URLs) Delete(_ context.Context, key string) error {
	return fmt.Errorf("delete %s: %w", key, ErrNoURL)
}

func (u *URLs) DeleteIfMatch(_ context.Context, key, _ string) error {
	return fmt.Errorf("delete %s: %w", key, ErrNoURL)
}

func (u *URLs) List(ctx context.Context, prefix string) ([]Object, error) {
	s, err := u.url(u.Lists, "list", prefix)
	if err != nil {
		return nil, err
	}
	resp, err := SendURL(ctx, http.MethodGet, s, prefix, nil, nil)
	if err != nil {
		return nil, err
	}
	page, err := readList(resp.Body)
	if err != nil {
		return nil, err
	}
	if page.truncated {
		return nil, fmt.Errorf("bucket list %s: more than one page", prefix)
	}
	var out []Object
	for _, o := range page.objects {
		if strings.HasPrefix(o.Key, prefix) {
			out = append(out, o)
		}
	}
	return out, nil
}
