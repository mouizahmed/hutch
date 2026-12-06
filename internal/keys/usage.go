package keys

import (
	"bytes"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Usage summarizes proxied HTTPS requests and token usage for one (box, login) pair.
type Usage struct {
	Box          string    `json:"box"`
	Login        string    `json:"login"`
	Requests     int64     `json:"requests"`
	Errors       int64     `json:"errors,omitempty"`
	InputTokens  int64     `json:"input_tokens,omitempty"`
	OutputTokens int64     `json:"output_tokens,omitempty"`
	LastUsed     time.Time `json:"last_used"`
}

type usageKey struct {
	box   string
	login string
}

type usageTracker struct {
	mu      sync.Mutex
	entries map[usageKey]*Usage
}

func (u *usageTracker) recordRequest(box, login string, isErr bool) {
	if box == "" || login == "" {
		return
	}
	u.mu.Lock()
	if u.entries == nil {
		u.entries = map[usageKey]*Usage{}
	}
	k := usageKey{box: box, login: login}
	e := u.entries[k]
	if e == nil {
		e = &Usage{Box: box, Login: login}
		u.entries[k] = e
	}
	e.Requests++
	if isErr {
		e.Errors++
	}
	e.LastUsed = time.Now().UTC()
	u.mu.Unlock()
}

func (u *usageTracker) recordTokens(box, login string, inTok, outTok int64) {
	if box == "" || login == "" || (inTok <= 0 && outTok <= 0) {
		return
	}
	u.mu.Lock()
	if u.entries == nil {
		u.entries = map[usageKey]*Usage{}
	}
	k := usageKey{box: box, login: login}
	e := u.entries[k]
	if e == nil {
		e = &Usage{Box: box, Login: login}
		u.entries[k] = e
	}
	e.InputTokens += inTok
	e.OutputTokens += outTok
	u.mu.Unlock()
}

func (u *usageTracker) snapshot() []Usage {
	u.mu.Lock()
	out := make([]Usage, 0, len(u.entries))
	for _, e := range u.entries {
		out = append(out, *e)
	}
	u.mu.Unlock()
	slices.SortFunc(out, func(a, b Usage) int {
		if c := strings.Compare(a.Box, b.Box); c != 0 {
			return c
		}
		return strings.Compare(a.Login, b.Login)
	})
	return out
}

// Usage returns per-box, per-login proxied request and token usage counters.
func (p *Proxy) Usage() []Usage {
	return p.usage.snapshot()
}

// usageTapReader scans streaming or JSON LLM responses for standard token count
// keys without buffering the full response body.
type usageTapReader struct {
	rc      io.ReadCloser
	box     string
	login   string
	track   *usageTracker
	tail    []byte
	scratch []byte
	in      int64
	out     int64
	done    bool
}

const usageTailKeep = 64

var (
	keyInputTokens      = []byte(`"input_tokens"`)
	keyOutputTokens     = []byte(`"output_tokens"`)
	keyPromptTokens     = []byte(`"prompt_tokens"`)
	keyCompletionTokens = []byte(`"completion_tokens"`)
)

func (r *usageTapReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if n > 0 {
		r.scan(p[:n])
	}
	if err != nil {
		r.flush()
	}
	return n, err
}

func (r *usageTapReader) Close() error {
	r.flush()
	return r.rc.Close()
}

func (r *usageTapReader) flush() {
	if r.done {
		return
	}
	r.done = true
	if r.in > 0 || r.out > 0 {
		r.track.recordTokens(r.box, r.login, r.in, r.out)
	}
}

func (r *usageTapReader) scan(chunk []byte) {
	var buf []byte
	if len(r.tail) > 0 {
		need := len(r.tail) + len(chunk)
		if cap(r.scratch) < need {
			r.scratch = make([]byte, need)
		} else {
			r.scratch = r.scratch[:need]
		}
		copy(r.scratch, r.tail)
		copy(r.scratch[len(r.tail):], chunk)
		buf = r.scratch
	} else {
		buf = chunk
	}
	if v, ok := extractLastJSONInt(buf, keyInputTokens); ok && v > r.in {
		r.in = v
	}
	if v, ok := extractLastJSONInt(buf, keyPromptTokens); ok && v > r.in {
		r.in = v
	}
	if v, ok := extractLastJSONInt(buf, keyOutputTokens); ok && v > r.out {
		r.out = v
	}
	if v, ok := extractLastJSONInt(buf, keyCompletionTokens); ok && v > r.out {
		r.out = v
	}
	keep := min(len(buf), usageTailKeep)
	r.tail = append(r.tail[:0], buf[len(buf)-keep:]...)
}

// extractLastJSONInt finds the last occurrence of `"key": <int>` in buf.
// Using the max/last value handles both single JSON responses and Anthropic SSE
// message_start/message_delta cumulative usage updates cleanly.
func extractLastJSONInt(buf, key []byte) (int64, bool) {
	idx := bytes.LastIndex(buf, key)
	if idx < 0 {
		return 0, false
	}
	rest := buf[idx+len(key):]
	i := 0
	for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == '\n' || rest[i] == '\r') {
		i++
	}
	if i >= len(rest) || rest[i] != ':' {
		return 0, false
	}
	i++
	for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == '\n' || rest[i] == '\r') {
		i++
	}
	start := i
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i == start || i == len(rest) {
		// If digits reach end of buf, wait for next chunk via tail overlap unless EOF.
		if i == start {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(string(rest[start:i]), 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}
