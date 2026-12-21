package keys

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"
)

type anchorGroup struct {
	anchor    []byte
	anchorStr string
	indices   []int
}

type compiledScrubber struct {
	reals        [][]byte
	realStrs     []string
	anchors      []anchorGroup
	placeholders []string
	replacer     *strings.Replacer
	firstMask    [4]uint64
	minLen       int
	maxLen       int
}

// scrubber replaces real values with their placeholders in what reaches a box.
type scrubber struct {
	reals    map[string]string // real → placeholder
	compiled *compiledScrubber
}

// scrubberOf scrubs every real value in logins.
func scrubberOf(logins []Login) *scrubber {
	s := &scrubber{reals: map[string]string{}}
	s.include(logins)
	return s
}

func isScrubbableSecret(s string) bool {
	if len(s) < 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

func (s *scrubber) include(logins []Login) {
	changed := false
	for _, l := range logins {
		for _, sec := range l.Secrets {
			if !isScrubbableSecret(sec.Real) {
				continue
			}
			var ph string
			if len(sec.Placeholders) > 0 {
				ph = sec.Placeholders[0]
			} else if l.Inject {
				ph = "[redacted]"
			} else {
				continue
			}
			if prev, ok := s.reals[sec.Real]; !ok || prev != ph {
				s.reals[sec.Real] = ph
				changed = true
			}
		}
	}
	if changed {
		s.compiled = nil
	}
}

// sentHeaders remembers the actual auth representations sent upstream, including
// Basic's encoded user/password. The provider may echo those as one value.
func (s *scrubber) sentHeaders(before, after http.Header) {
	changed := false
	for name, values := range after {
		old := before.Values(name)
		for i, value := range values {
			if i >= len(old) || value == old[i] || value == "" {
				continue
			}
			s.reals[value] = old[i]
			changed = true
			scheme, encoded, _ := strings.Cut(value, " ")
			oldScheme, oldEncoded, _ := strings.Cut(old[i], " ")
			if strings.EqualFold(scheme, "Basic") && strings.EqualFold(oldScheme, "Basic") {
				s.reals[encoded] = oldEncoded
				raw, err := base64.StdEncoding.DecodeString(encoded)
				oldRaw, oldErr := base64.StdEncoding.DecodeString(oldEncoded)
				if err == nil && oldErr == nil && len(raw) > 0 {
					s.reals[string(raw)] = string(oldRaw)
				}
			}
		}
	}
	if changed {
		s.compiled = nil
	}
}

func (s *scrubber) compile() *compiledScrubber {
	if s.compiled != nil {
		return s.compiled
	}
	c := &compiledScrubber{}
	if len(s.reals) == 0 {
		s.compiled = c
		return c
	}
	keys := make([]string, 0, len(s.reals))
	for realVal := range s.reals {
		if realVal != "" {
			keys = append(keys, realVal)
		}
	}
	if len(keys) == 0 {
		s.compiled = c
		return c
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	c.reals = make([][]byte, len(keys))
	c.realStrs = make([]string, len(keys))
	c.placeholders = make([]string, len(keys))
	pairs := make([]string, 0, len(keys)*2)
	anchorIdx := make(map[string]int, len(keys))
	c.maxLen = len(keys[0])
	c.minLen = len(keys[len(keys)-1])
	for i, k := range keys {
		realBytes := []byte(k)
		anchor := realBytes[len(realBytes)-min(len(realBytes), 16):]
		anchorStr := string(anchor)
		c.reals[i] = realBytes
		c.realStrs[i] = k
		if idx, ok := anchorIdx[anchorStr]; ok {
			c.anchors[idx].indices = append(c.anchors[idx].indices, i)
		} else {
			anchorIdx[anchorStr] = len(c.anchors)
			c.anchors = append(c.anchors, anchorGroup{
				anchor:    anchor,
				anchorStr: anchorStr,
				indices:   []int{i},
			})
		}
		ph := s.reals[k]
		c.placeholders[i] = ph
		pairs = append(pairs, k, ph)
		fb := k[0]
		c.firstMask[fb>>6] |= 1 << (fb & 63)
	}
	c.replacer = strings.NewReplacer(pairs...)
	s.compiled = c
	return c
}

func (c *compiledScrubber) containsAnyBytes(b []byte) bool {
	if len(b) < c.minLen {
		return false
	}
	if len(b) < 32 {
		limit := len(b) - c.minLen + 1
		hasCandidate := false
		for i := 0; i < limit; i++ {
			fb := b[i]
			if c.firstMask[fb>>6]&(1<<(fb&63)) != 0 {
				hasCandidate = true
				break
			}
		}
		if !hasCandidate {
			return false
		}
	}
	for _, g := range c.anchors {
		if bytes.Contains(b, g.anchor) {
			for _, idx := range g.indices {
				if len(g.anchor) == len(c.reals[idx]) || bytes.Contains(b, c.reals[idx]) {
					return true
				}
			}
		}
	}
	return false
}

func (c *compiledScrubber) containsAnyString(s string) bool {
	if len(s) < c.minLen {
		return false
	}
	if len(s) < 32 {
		limit := len(s) - c.minLen + 1
		hasCandidate := false
		for i := 0; i < limit; i++ {
			fb := s[i]
			if c.firstMask[fb>>6]&(1<<(fb&63)) != 0 {
				hasCandidate = true
				break
			}
		}
		if !hasCandidate {
			return false
		}
	}
	for _, g := range c.anchors {
		if strings.Contains(s, g.anchorStr) {
			for _, idx := range g.indices {
				if len(g.anchorStr) == len(c.realStrs[idx]) || strings.Contains(s, c.realStrs[idx]) {
					return true
				}
			}
		}
	}
	return false
}

func (s *scrubber) bytes(b []byte) []byte {
	c := s.compile()
	if len(c.reals) == 0 || !c.containsAnyBytes(b) {
		return b
	}
	return []byte(c.replacer.Replace(string(b)))
}

func (s *scrubber) header(h http.Header) {
	c := s.compile()
	if len(c.reals) == 0 {
		return
	}
	for k, vs := range h {
		for i, v := range vs {
			if c.containsAnyString(v) {
				h[k][i] = c.replacer.Replace(v)
			}
		}
	}
}

// held is how many bytes at the end of b could be the start of a real value, so
// they wait for what follows instead of reaching the box half-checked.
func (s *scrubber) held(b []byte) int {
	c := s.compile()
	if len(c.reals) == 0 || c.maxLen <= 1 || len(b) == 0 {
		return 0
	}
	start := max(0, len(b)-c.maxLen+1)
	for i := start; i < len(b); i++ {
		fb := b[i]
		if c.firstMask[fb>>6]&(1<<(fb&63)) == 0 {
			continue
		}
		rem := len(b) - i
		for _, realBytes := range c.reals {
			if len(realBytes) > rem && realBytes[0] == fb && bytes.HasPrefix(realBytes, b[i:]) {
				return rem
			}
		}
	}
	return 0
}

// scrubReader streams r with real values replaced, without delaying bytes that
// can't be part of one.
type scrubReader struct {
	r       io.Reader
	s       *scrubber
	buf     [32 << 10]byte
	pending []byte
	out     []byte
	outOff  int
	err     error
	done    func()
}

func (s *scrubber) reader(r io.Reader) *scrubReader { return &scrubReader{r: r, s: s} }

func (sr *scrubReader) Read(p []byte) (int, error) {
	for sr.outOff >= len(sr.out) {
		sr.out = sr.out[:0]
		sr.outOff = 0
		if sr.err != nil {
			if len(sr.pending) > 0 {
				scrubbed := sr.s.bytes(sr.pending)
				sr.out = append(sr.out[:0], scrubbed...)
				sr.pending = sr.pending[:0]
				continue
			}
			return 0, sr.err
		}
		readLimit := len(sr.buf)
		if len(sr.pending) == 0 && len(p) > 0 && len(p) < readLimit {
			readLimit = max(len(p), 4096)
		}
		n, err := sr.r.Read(sr.buf[:readLimit])
		sr.err = err
		if err != nil && sr.done != nil {
			sr.done()
			sr.done = nil
		}
		if len(sr.pending) == 0 {
			chunk := sr.s.bytes(sr.buf[:n])
			hold := 0
			if err == nil {
				hold = sr.s.held(chunk)
			}
			cut := len(chunk) - hold
			if hold > 0 {
				sr.pending = append(sr.pending[:0], chunk[cut:]...)
			}
			if cut > 0 {
				copied := copy(p, chunk[:cut])
				if copied < cut {
					sr.out = append(sr.out[:0], chunk[copied:cut]...)
				}
				return copied, nil
			}
			continue
		}
		sr.pending = sr.s.bytes(append(sr.pending, sr.buf[:n]...))
		hold := 0
		if err == nil {
			hold = sr.s.held(sr.pending)
		}
		cut := len(sr.pending) - hold
		if cut > 0 {
			copied := copy(p, sr.pending[:cut])
			if copied < cut {
				sr.out = append(sr.out[:0], sr.pending[copied:cut]...)
			}
			if hold > 0 {
				copy(sr.pending[:hold], sr.pending[cut:])
			}
			sr.pending = sr.pending[:hold]
			return copied, nil
		}
		if hold > 0 {
			copy(sr.pending[:hold], sr.pending[cut:])
		}
		sr.pending = sr.pending[:hold]
	}
	n := copy(p, sr.out[sr.outOff:])
	sr.outOff += n
	if sr.outOff >= len(sr.out) {
		sr.out = sr.out[:0]
		sr.outOff = 0
	}
	return n, nil
}

// scrubBody is a response body with real values replaced. An upgraded connection
// (a WebSocket) stays writable.
type scrubBody struct {
	*scrubReader
	c io.Closer
	w io.Writer
}

func (b scrubBody) Close() error { return b.c.Close() }

func (b scrubBody) Write(p []byte) (int, error) {
	if b.w == nil {
		return 0, io.ErrClosedPipe
	}
	return b.w.Write(p)
}

// response replaces known real values in a response's headers, decoded body and
// trailers. Unsupported encodings fail closed rather than bypassing the filter.
func (s *scrubber) response(resp *http.Response) error {
	body, err := decodedResponse(resp)
	if err != nil {
		return err
	}
	s.header(resp.Header)
	s.header(resp.Trailer)
	filtered := scrubBody{scrubReader: s.reader(body), c: body}
	// Go fills response trailers only when the body reaches EOF.
	filtered.done = func() { s.header(resp.Trailer) }
	if w, ok := body.(io.Writer); ok {
		filtered.w = w
	}
	resp.Body = filtered
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
	return nil
}

type decodedBody struct {
	io.ReadCloser
	source io.Closer
}

func (b decodedBody) Close() error { return errors.Join(b.ReadCloser.Close(), b.source.Close()) }

func decodedResponse(resp *http.Response) (io.ReadCloser, error) {
	var decoder io.ReadCloser
	var err error
	switch strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))) {
	case "", "identity":
		return resp.Body, nil
	case "gzip", "x-gzip":
		decoder, err = gzip.NewReader(resp.Body)
	case "deflate":
		decoder, err = zlib.NewReader(resp.Body)
	case "zstd":
		var zr *zstd.Decoder
		zr, err = zstd.NewReader(resp.Body, zstd.WithDecoderMaxMemory(64<<20))
		if err == nil {
			decoder = zr.IOReadCloser()
		}
	default:
		return nil, fmt.Errorf("keys proxy: unsupported upstream content encoding")
	}
	if err != nil {
		return nil, fmt.Errorf("keys proxy: invalid encoded response")
	}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	return decodedBody{ReadCloser: decoder, source: resp.Body}, nil
}
