package bucket

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Locker is a bucket with Object Lock: an object written with PutLocked can't be
// deleted or overwritten until its retention ends, and a plain delete only hides
// it, so every version stays listed and readable.
type Locker interface {
	PutLocked(ctx context.Context, key string, data []byte, until time.Time) error
	// Versions lists every version of every key under prefix, hidden ones too.
	Versions(ctx context.Context, prefix string) ([]Version, error)
	GetVersion(ctx context.Context, key, id string) ([]byte, error)
	DeleteVersion(ctx context.Context, key, id string) error
}

// Version is one version of a key, or a delete marker hiding older ones.
type Version struct {
	Key, ID  string
	Modified time.Time
	Marker   bool
}

// PutLocked writes key in COMPLIANCE retention until until: nobody, the bucket's
// owner included, can delete that version before then.
func (s *S3) PutLocked(ctx context.Context, key string, data []byte, until time.Time) error {
	sum := md5.Sum(data)
	h := http.Header{}
	h.Set("Content-MD5", base64.StdEncoding.EncodeToString(sum[:]))
	h.Set("X-Amz-Object-Lock-Mode", "COMPLIANCE")
	h.Set("X-Amz-Object-Lock-Retain-Until-Date", until.UTC().Format(time.RFC3339))
	resp, err := s.do(ctx, http.MethodPut, key, nil, data, h)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	return nil
}

func (s *S3) Versions(ctx context.Context, prefix string) ([]Version, error) {
	var out []Version
	keyMarker, idMarker := "", ""
	for range 10000 {
		q := url.Values{"versions": {""}, "prefix": {prefix}}
		if keyMarker != "" {
			q.Set("key-marker", keyMarker)
			q.Set("version-id-marker", idMarker)
		}
		resp, err := s.do(ctx, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			IsTruncated         bool
			NextKeyMarker       string
			NextVersionIdMarker string
			Version             []struct {
				Key          string
				VersionId    string
				LastModified time.Time
			}
			DeleteMarker []struct {
				Key          string
				VersionId    string
				LastModified time.Time
			}
		}
		err = xml.NewDecoder(resp.Body).Decode(&page)
		drainAndClose(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("bucket versions: %w", err)
		}
		for _, v := range page.Version {
			out = append(out, Version{Key: v.Key, ID: v.VersionId, Modified: v.LastModified})
		}
		for _, v := range page.DeleteMarker {
			out = append(out, Version{Key: v.Key, ID: v.VersionId, Modified: v.LastModified, Marker: true})
		}
		if !page.IsTruncated {
			return out, nil
		}
		if page.NextKeyMarker == "" || page.NextKeyMarker == keyMarker && page.NextVersionIdMarker == idMarker {
			return nil, errors.New("bucket versions: truncated response without a new marker")
		}
		keyMarker, idMarker = page.NextKeyMarker, page.NextVersionIdMarker
	}
	return nil, errors.New("bucket versions: too many pages")
}

func (s *S3) GetVersion(ctx context.Context, key, id string) ([]byte, error) {
	resp, err := s.do(ctx, http.MethodGet, key, url.Values{"versionId": {id}}, nil, nil)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	return io.ReadAll(resp.Body)
}

func (s *S3) DeleteVersion(ctx context.Context, key, id string) error {
	resp, err := s.do(ctx, http.MethodDelete, key, url.Values{"versionId": {id}}, nil, nil)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	return nil
}

// LockMem is an in-memory bucket with Object Lock, for tests: every write is a
// version, and a plain delete only hides the key.
type LockMem struct {
	*Mem
	vmu      sync.Mutex
	versions []lockedVersion
	n        int
}

type lockedVersion struct {
	Version
	data  []byte
	until time.Time
}

func NewLockMem() *LockMem { return &LockMem{Mem: NewMem()} }

// Protection reports Object Lock on, as a bucket created with it does.
func (m *LockMem) Protection(context.Context) (Protection, error) {
	return Protection{Versioning: "Enabled", ObjectLock: true}, nil
}

func (m *LockMem) PutLocked(ctx context.Context, key string, data []byte, until time.Time) error {
	if err := m.Mem.Put(ctx, key, data, false); err != nil {
		return err
	}
	m.vmu.Lock()
	defer m.vmu.Unlock()
	m.n++
	m.versions = append(m.versions, lockedVersion{Version{Key: key, ID: fmt.Sprint(m.n), Modified: m.now()}, append([]byte(nil), data...), until})
	return nil
}

func (m *LockMem) Delete(ctx context.Context, key string) error {
	m.vmu.Lock()
	m.n++
	m.versions = append(m.versions, lockedVersion{Version: Version{Key: key, ID: fmt.Sprint(m.n), Modified: m.now(), Marker: true}})
	m.vmu.Unlock()
	return m.Mem.Delete(ctx, key)
}

func (m *LockMem) Versions(_ context.Context, prefix string) ([]Version, error) {
	m.vmu.Lock()
	defer m.vmu.Unlock()
	var out []Version
	for _, v := range m.versions {
		if strings.HasPrefix(v.Key, prefix) {
			out = append(out, v.Version)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (m *LockMem) GetVersion(_ context.Context, key, id string) ([]byte, error) {
	m.vmu.Lock()
	defer m.vmu.Unlock()
	for _, v := range m.versions {
		if v.Key == key && v.ID == id && !v.Marker {
			return append([]byte(nil), v.data...), nil
		}
	}
	return nil, fmt.Errorf("%s@%s: %w", key, id, ErrNotFound)
}

func (m *LockMem) DeleteVersion(_ context.Context, key, id string) error {
	m.vmu.Lock()
	defer m.vmu.Unlock()
	for i, v := range m.versions {
		if v.Key == key && v.ID == id {
			if m.now().Before(v.until) {
				return fmt.Errorf("%s@%s: AccessDenied: under COMPLIANCE retention", key, id)
			}
			m.versions = append(m.versions[:i], m.versions[i+1:]...)
			return nil
		}
	}
	return nil
}
