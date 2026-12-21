package keys

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestExactHostAndPathBoundary(t *testing.T) {
	l := Login{
		Name:      "default:mcp/track",
		Adapter:   "default:mcp/track",
		Hosts:     []string{"app.workers.dev/mcp"},
		ExactHost: true,
		Inject:    true,
		Secrets:   []Secret{{Key: Norm("access_token"), Real: "real-secret-token-12345"}},
	}
	if !l.ForTarget("app.workers.dev", "443") {
		t.Fatal("expected exact host match")
	}
	if l.ForTarget("evil.app.workers.dev", "443") {
		t.Fatal("expected subdomain mismatch for ExactHost")
	}
	for _, tc := range []struct {
		host, path string
		want       bool
	}{
		{"app.workers.dev", "/mcp", true},
		{"app.workers.dev", "/mcp/messages", true},
		{"app.workers.dev", "/mcp-other", false},
		{"app.workers.dev", "/other", false},
		{"app.workers.dev", "/mcp/../other", false},
		{"evil.app.workers.dev", "/mcp", false},
	} {
		if got := l.ForRequest(tc.host, "443", tc.path); got != tc.want {
			t.Errorf("ForRequest(%q, %q) = %v, want %v", tc.host, tc.path, got, tc.want)
		}
	}
}

func TestPickInjectedLongestPrefix(t *testing.T) {
	short := Login{Name: "short", Hosts: []string{"api.example.com/mcp"}, ExactHost: true, Inject: true, Secrets: []Secret{{Key: Norm("access_token"), Real: "tok-short-123456"}}}
	long := Login{Name: "long", Hosts: []string{"api.example.com/mcp/v2"}, ExactHost: true, Inject: true, Secrets: []Secret{{Key: Norm("access_token"), Real: "tok-long-1234567"}}}
	got, ok := pickInjectedLogin([]Login{short, long}, "api.example.com", "443", "/mcp/v2/tools")
	if !ok || got.Name != "long" {
		t.Fatalf("got (%v, %v), want long", got.Name, ok)
	}
	got, ok = pickInjectedLogin([]Login{short, long}, "api.example.com", "443", "/mcp/v1")
	if !ok || got.Name != "short" {
		t.Fatalf("got (%v, %v), want short", got.Name, ok)
	}
}

func TestScrubberRedactsInjectedTokenWithoutPlaceholder(t *testing.T) {
	const tok = "mcp-real-secret-token-xyz"
	s := scrubberOf([]Login{{Inject: true, Secrets: []Secret{{Key: Norm("access_token"), Real: tok}}}})
	got := string(s.bytes([]byte("echoed=" + tok)))
	if strings.Contains(got, tok) || !strings.Contains(got, "[redacted]") {
		t.Fatalf("expected token redacted, got %q", got)
	}
}

func TestInjectReplacesHeaderScrubsAndRetries401(t *testing.T) {
	const oldTok = "mcp-old-token-123456789"
	const newTok = "mcp-new-token-987654321"
	var calls atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		auth := r.Header.Get("Authorization")
		if n == 1 {
			if auth != "Bearer "+oldTok {
				t.Errorf("call 1 auth = %q, want Bearer %s", auth, oldTok)
			}
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("expired"))
			return
		}
		if auth != "Bearer "+newTok {
			t.Errorf("call 2 auth = %q, want Bearer %s", auth, newTok)
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok:" + string(body) + ":echo=" + auth))
	}))
	defer up.Close()

	u, _ := url.Parse(up.URL)
	p := NewProxy()
	p.transport = up.Client().Transport.(*http.Transport).Clone()
	p.transport.DialContext = nil
	p.RefreshInjected = func(_ context.Context, login string) (string, error) {
		if login != "default:mcp/demo" {
			t.Errorf("unexpected login %q", login)
		}
		return newTok, nil
	}
	login := Login{
		Name:      "default:mcp/demo",
		Adapter:   "default:mcp/demo",
		Hosts:     []string{u.Host + "/mcp"},
		ExactHost: true,
		Inject:    true,
		Secrets:   []Secret{{Key: Norm("access_token"), Real: oldTok}},
	}

	// Drive serveInjectedWithRetry directly using an httputil reverse proxy.
	req := httptest.NewRequest(http.MethodPost, up.URL+"/mcp", bytes.NewBufferString("hello"))
	req.Header.Set("Authorization", "Bearer box-stale-token")
	req.Header.Set("Authorization", "Bearer "+oldTok)
	scrub := scrubberOf([]Login{login})
	req = req.WithContext(context.WithValue(req.Context(), responseScrubberKey{}, scrub))

	w := httptest.NewRecorder()
	rev := newTestReverseProxy(up, scrub)
	p.serveInjectedWithRetry(w, req, rev, login)

	resp := w.Result()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, out)
	}
	if strings.Contains(string(out), newTok) || strings.Contains(string(out), oldTok) {
		t.Fatalf("real token leaked in response: %q", out)
	}
	// The held 401's headers must not leak into the retried response.
	if got := resp.Header.Values("Content-Type"); len(got) != 1 || got[0] != "text/plain" {
		t.Fatalf("Content-Type = %q, want only text/plain", got)
	}
	if resp.Header.Get("WWW-Authenticate") != "" {
		t.Fatal("held 401's WWW-Authenticate reached the retried response")
	}
	if !strings.Contains(string(out), "ok:hello:echo=Bearer [redacted]") {
		t.Fatalf("unexpected body: %q", out)
	}
}

func newTestReverseProxy(up *httptest.Server, scrub *scrubber) *httputil.ReverseProxy {
	u, _ := url.Parse(up.URL)
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(u)
		},
		Transport: up.Client().Transport,
		ModifyResponse: func(resp *http.Response) error {
			return scrub.response(resp)
		},
	}
}
