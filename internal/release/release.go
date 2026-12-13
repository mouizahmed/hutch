// Package release downloads the machine files matching a released Hutch CLI.
package release

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const BaseURL = "https://github.com/mouizahmed/hutch/releases/download"

var tag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+([.-][0-9A-Za-z]+)*)?$`)
var describe = regexp.MustCompile(`-[0-9]+-g[0-9a-f]+$`)

// IsVersion excludes git-describe development builds, which have no assets.
func IsVersion(v string) bool {
	return tag.MatchString(v) && !strings.HasSuffix(v, "-dirty") && !describe.MatchString(v)
}

// MachineSHA256 is the SHA-256 of this release's machine bundles, by
// architecture ("amd64=<hex>,…"), built into the CLI by the release workflow. A
// bundle is trusted through the binary already installed, not through a
// checksum file downloaded beside it.
var MachineSHA256 = ""

// Client permits a different source in tests; production uses GitHub over TLS.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	// Sums are the machine bundles' SHA-256 by architecture.
	Sums map[string]string
}

func NewClient() *Client {
	sums := map[string]string{}
	for _, kv := range strings.Split(MachineSHA256, ",") {
		if arch, sum, ok := strings.Cut(kv, "="); ok {
			sums[arch] = strings.ToLower(sum)
		}
	}
	base := BaseURL
	if env := strings.TrimSpace(os.Getenv("HUTCH_RELEASE_URL")); env != "" {
		base = env
	}
	allowHTTP := strings.HasPrefix(base, "http://")
	return &Client{BaseURL: base, Sums: sums, HTTP: &http.Client{Timeout: 15 * time.Minute,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if (!allowHTTP && r.URL.Scheme != "https") || len(via) >= 10 {
				return fmt.Errorf("refusing insecure or excessive release redirects")
			}
			return nil
		}}}
}

func (c *Client) get(ctx context.Context, url string) (io.ReadCloser, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("User-Agent", "hutch")
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	return resp.Body, nil
}

// Checksum fetches checksums.txt for version and returns the SHA-256 hex
// digest for asset.
func (c *Client) Checksum(ctx context.Context, version, asset string) (string, error) {
	if !IsVersion(version) {
		return "", fmt.Errorf("no release checksums for %q", version)
	}
	base := strings.TrimRight(c.BaseURL, "/") + "/" + version + "/"
	body, err := c.get(ctx, base+"checksums.txt")
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == asset {
			sum := strings.ToLower(fields[0])
			if b, err := hex.DecodeString(sum); err == nil && len(b) == sha256.Size {
				return sum, nil
			}
		}
	}
	return "", fmt.Errorf("checksums.txt for %s has no entry for %s", version, asset)
}

// Machine downloads and verifies a bundle before extracting it into a private
// temporary directory. The caller removes the returned directory after upload.
// Only the four known regular files are accepted; links and extra paths fail.
func (c *Client) Machine(ctx context.Context, version, arch string) (dir string, err error) {
	if !IsVersion(version) || arch != "amd64" {
		return "", fmt.Errorf("no machine release for %q, %q", version, arch)
	}
	asset := "hutch-machine_" + version + "_linux_" + arch + ".tar.gz"
	sum := c.Sums[arch]
	if b, err := hex.DecodeString(sum); err != nil || len(b) != sha256.Size {
		return "", fmt.Errorf("this hutch has no checksum built in for %s; install hutch from a release, or pass --hutchd and --images from a build", asset)
	}
	return c.downloadAndExtract(ctx, version, asset, sum)
}

// FetchBundle downloads and verifies a machine release bundle for version and
// arch, using c.Sums[arch] if present or checksums.txt otherwise. It returns the
// path to the verified .tar.gz file and its SHA-256 hex digest; the caller
// removes the file when done.
func (c *Client) FetchBundle(ctx context.Context, version, arch string) (bundlePath, sum string, err error) {
	if !IsVersion(version) || arch != "amd64" {
		return "", "", fmt.Errorf("no machine release for %q, %q", version, arch)
	}
	asset := "hutch-machine_" + version + "_linux_" + arch + ".tar.gz"
	sum = c.Sums[arch]
	if b, err := hex.DecodeString(sum); err != nil || len(b) != sha256.Size {
		sum, err = c.Checksum(ctx, version, asset)
		if err != nil {
			return "", "", err
		}
	}
	f, err := os.CreateTemp("", "hutch-bundle-*.tar.gz")
	if err != nil {
		return "", "", err
	}
	bundlePath = f.Name()
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(bundlePath)
			bundlePath = ""
		}
	}()
	base := strings.TrimRight(c.BaseURL, "/") + "/" + version + "/"
	body, err := c.get(ctx, base+asset)
	if err != nil {
		return "", "", err
	}
	hash := sha256.New()
	const maxBundle = 1 << 30
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(body, maxBundle+1))
	body.Close()
	if err != nil {
		return "", "", err
	}
	if n > maxBundle || hex.EncodeToString(hash.Sum(nil)) != sum {
		return "", "", fmt.Errorf("%s: checksum mismatch or bundle too large", asset)
	}
	return bundlePath, sum, nil
}

func (c *Client) downloadAndExtract(ctx context.Context, version, asset, sum string) (dir string, err error) {
	f, err := os.CreateTemp("", "hutch-bundle-*.tar.gz")
	if err != nil {
		return "", err
	}
	bundlePath := f.Name()
	defer os.Remove(bundlePath)
	base := strings.TrimRight(c.BaseURL, "/") + "/" + version + "/"
	body, err := c.get(ctx, base+asset)
	if err != nil {
		f.Close()
		return "", err
	}
	hash := sha256.New()
	const maxBundle = 1 << 30
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(body, maxBundle+1))
	body.Close()
	if err != nil {
		f.Close()
		return "", err
	}
	if cerr := f.Close(); cerr != nil {
		return "", cerr
	}
	if n > maxBundle || hex.EncodeToString(hash.Sum(nil)) != sum {
		return "", fmt.Errorf("%s: checksum mismatch or bundle too large", asset)
	}
	return ExtractBundle(bundlePath, sum, asset)
}

// ExtractBundle verifies bundlePath's SHA-256 against sum and extracts the
// four known machine files into a private temporary directory.
func ExtractBundle(bundlePath, sum, asset string) (dir string, err error) {
	f, err := os.Open(bundlePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	const maxBundle = 1 << 30
	n, err := io.Copy(hash, io.LimitReader(f, maxBundle+1))
	if err != nil {
		return "", err
	}
	if n > maxBundle || hex.EncodeToString(hash.Sum(nil)) != strings.ToLower(sum) {
		return "", fmt.Errorf("%s: checksum mismatch or bundle too large", asset)
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	dir, err = os.MkdirTemp("", "hutch-release-*")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
			dir = ""
		}
	}()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return dir, err
	}
	defer gz.Close()
	want := map[string]bool{"hutchd": false, "hutch-guest": false, "vmlinux-x86_64": false, "terminfo.tar": false}
	tr := tar.NewReader(gz)
	var total int64
	for {
		h, e := tr.Next()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return dir, e
		}
		seen, known := want[h.Name]
		total += h.Size
		if !known || seen || h.Typeflag != tar.TypeReg || h.Size < 0 || total > maxBundle {
			return dir, fmt.Errorf("%s: unexpected archive entry %q", asset, h.Name)
		}
		out, e := os.OpenFile(filepath.Join(dir, h.Name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
		if e != nil {
			return dir, e
		}
		_, e = io.Copy(out, tr)
		cerr := out.Close()
		if e != nil {
			return dir, e
		}
		if cerr != nil {
			return dir, cerr
		}
		want[h.Name] = true
	}
	for name, seen := range want {
		if !seen {
			return dir, fmt.Errorf("%s: missing %s", asset, name)
		}
	}
	return dir, nil
}
