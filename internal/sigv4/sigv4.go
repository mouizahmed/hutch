// Package sigv4 signs requests to AWS and S3-compatible APIs (Signature Version 4).
package sigv4

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

type Credentials struct {
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// Sign adds the date, payload hash, and authorization headers to req. The URL's
// path must already be escaped as the service expects (EscapedPath is signed), and
// its query in canonical order (see Query).
func Sign(req *http.Request, body []byte, service, region string, c Credentials, now time.Time) {
	var payloadHex string
	if len(body) == 0 {
		payloadHex = emptySHA256
	} else {
		payload := sha256.Sum256(body)
		payloadHex = hex.EncodeToString(payload[:])
	}
	amzDate := now.UTC().Format("20060102T150405Z")
	date := amzDate[:8]
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHex)

	signed, auth := signature(req, payloadHex, service, region, c, amzDate)
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.AccessKey, scope(date, region, service), signed, auth))
}

// Presign adds query-string authentication to req, so anyone holding its URL can
// send it, unchanged, until expires has passed. The headers Sign covers that req
// carries (If-None-Match, say) are signed: a request without them is refused. The
// body isn't signed.
func Presign(req *http.Request, service, region string, c Credentials, now time.Time, expires time.Duration) {
	amzDate := now.UTC().Format("20060102T150405Z")
	q := req.URL.Query()
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", c.AccessKey+"/"+scope(amzDate[:8], region, service))
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", fmt.Sprint(int64(expires/time.Second)))
	q.Set("X-Amz-SignedHeaders", signedHeaders(req))
	req.URL.RawQuery = Query(q)
	_, sig := signature(req, "UNSIGNED-PAYLOAD", service, region, c, amzDate)
	req.URL.RawQuery += "&X-Amz-Signature=" + sig
}

func scope(date, region, service string) string {
	return date + "/" + region + "/" + service + "/aws4_request"
}

// canonicalHeaders are the headers of req that are signed, by lowercase name.
func canonicalHeaders(req *http.Request) map[string]string {
	headers := map[string]string{"host": req.URL.Host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if lk == "content-type" || lk == "content-md5" || lk == "if-none-match" || lk == "if-match" || strings.HasPrefix(lk, "x-amz-") {
			headers[lk] = strings.TrimSpace(strings.Join(v, ","))
		}
	}
	return headers
}

func signedHeaders(req *http.Request) string {
	headers := canonicalHeaders(req)
	signed := make([]string, 0, len(headers))
	for h := range headers {
		signed = append(signed, h)
	}
	sort.Strings(signed)
	return strings.Join(signed, ";")
}

// signature is the signed header list and the signature of req as it stands.
func signature(req *http.Request, payloadHex, service, region string, c Credentials, amzDate string) (string, string) {
	headers := canonicalHeaders(req)
	signed := strings.Split(signedHeaders(req), ";")
	var canonHeaders strings.Builder
	for _, h := range signed {
		canonHeaders.WriteString(h + ":" + headers[h] + "\n")
	}
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	date := amzDate[:8]
	canonical := strings.Join([]string{req.Method, path, req.URL.RawQuery, canonHeaders.String(), strings.Join(signed, ";"), payloadHex}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope(date, region, service) + "\n" + hex.EncodeToString(sum[:])
	return strings.Join(signed, ";"), hex.EncodeToString(hmacSHA256(signingKey(c.SecretKey, date, region, service), toSign))
}

const maxKeyCacheEntries = 64

var (
	keyCacheMu sync.Mutex
	keyCache   = make(map[[32]byte][]byte)
)

func signingKey(secret, date, region, service string) []byte {
	h := sha256.New()
	h.Write([]byte(date))
	h.Write([]byte{0})
	h.Write([]byte(region))
	h.Write([]byte{0})
	h.Write([]byte(service))
	h.Write([]byte{0})
	h.Write([]byte(secret))
	var ck [32]byte
	h.Sum(ck[:0])

	keyCacheMu.Lock()
	if k, ok := keyCache[ck]; ok {
		keyCacheMu.Unlock()
		return k
	}
	keyCacheMu.Unlock()

	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	k = hmacSHA256(k, "aws4_request")

	keyCacheMu.Lock()
	if len(keyCache) >= maxKeyCacheEntries {
		clear(keyCache)
	}
	keyCache[ck] = k
	keyCacheMu.Unlock()
	return k
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// Query encodes parameters in SigV4's canonical form: sorted, every byte but the
// unreserved ones escaped.
func Query(q map[string][]string) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, Escape(k)+"="+Escape(v))
		}
	}
	return strings.Join(parts, "&")
}

// EscapePath escapes each segment of a path.
func EscapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = Escape(s)
	}
	return strings.Join(segs, "/")
}

const hexUpper = "0123456789ABCDEF"

func Escape(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexUpper[c>>4])
			b.WriteByte(hexUpper[c&0x0f])
		}
	}
	return b.String()
}

// VerifyPresigned checks req's query-string authentication against c, as a
// service would: the signature, its expiry by now, and that every signed header
// was sent. It is for test servers.
func VerifyPresigned(req *http.Request, service, region string, c Credentials, now time.Time) error {
	q := req.URL.Query()
	sig := q.Get("X-Amz-Signature")
	amzDate := q.Get("X-Amz-Date")
	t, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil || sig == "" {
		return fmt.Errorf("not presigned")
	}
	var secs int64
	if _, err := fmt.Sscan(q.Get("X-Amz-Expires"), &secs); err != nil || now.After(t.Add(time.Duration(secs)*time.Second)) {
		return fmt.Errorf("expired")
	}
	if q.Get("X-Amz-Credential") != c.AccessKey+"/"+scope(amzDate[:8], region, service) {
		return fmt.Errorf("wrong credential")
	}
	// Rebuild the request as signed: only the signed headers, the query without
	// the signature.
	signed := &http.Request{Method: req.Method, URL: &url.URL{Host: req.Host, Path: req.URL.Path, RawPath: req.URL.RawPath}, Header: http.Header{}}
	for _, h := range strings.Split(q.Get("X-Amz-SignedHeaders"), ";") {
		if h == "host" {
			continue
		}
		v := req.Header.Values(h)
		if len(v) == 0 {
			return fmt.Errorf("signed header %s is missing", h)
		}
		signed.Header[http.CanonicalHeaderKey(h)] = v
	}
	if got := signedHeaders(signed); got != q.Get("X-Amz-SignedHeaders") {
		return fmt.Errorf("signed headers %q, want %q", q.Get("X-Amz-SignedHeaders"), got)
	}
	q.Del("X-Amz-Signature")
	signed.URL.RawQuery = Query(q)
	if _, want := signature(signed, "UNSIGNED-PAYLOAD", service, region, c, amzDate); !hmac.Equal([]byte(want), []byte(sig)) {
		return fmt.Errorf("signature doesn't match")
	}
	return nil
}
