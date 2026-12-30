package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"tailscale.com/client/tailscale/apitype"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// What a browser adds by itself, the session cookie or Tailscale identity,
// signs in only this origin's pages and callers that aren't browsers.
func TestOwnOriginOnly(t *testing.T) {
	s := newTestServer(t)
	var woken atomic.Int32
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "one", Online: true, CPUs: 4, MemMiB: 8192}, rpc.Mux{
		api.BoxWake: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			woken.Add(1)
			return nil, rpc.Errorf(rpc.Unavailable, "no")
		},
		api.BoxNetwork: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return api.Box{}, nil },
	}, nil)
	for _, id := range []string{"a", "b"} {
		if err := s.store.putBox(api.Box{ID: id, Worker: "w1", State: api.BoxAsleep}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.setBoxNetwork(id, keys.EgressOpen, nil, api.InboundProxy); err != nil {
			t.Fatal(err)
		}
	}
	s.whoIsFn = (&fakeWhoIs{peers: map[string]*apitype.WhoIsResponse{"100.64.0.1": tsPeer("laptop", "alice@example.com")}}).whoIs
	s.ownAddrsFn = func(context.Context, bool) ([]netip.Addr, error) { return nil, nil }
	setTailscaleAllow(t, s, `["alice@example.com"]`)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	h := s.HTTPHandler()
	const host = "100.100.1.1:7420"

	send := func(cookie bool, scheme, method, path string, hdr ...string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, scheme+"://"+host+path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if cookie {
			name := sessionCookieName
			if scheme == "https" {
				name = secureSessionCookieName
			}
			r.AddCookie(&http.Cookie{Name: name, Value: admin.Secret})
		} else {
			r.RemoteAddr = "100.64.0.1:40000"
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	refused := func(w *httptest.ResponseRecorder) bool {
		return w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), "origin_forbidden")
	}

	kinds := []struct {
		name, method, path string
		hdr                []string
	}{
		{"GET", "GET", "/v1/boxes/a/workspace/list?path=/&wake=1", nil},
		{"POST", "POST", "/v1/boxes/a/wake", nil},
		{"WebSocket", "GET", "/v1/boxes/a/attach?wake=1", []string{"Connection", "Upgrade", "Upgrade", "websocket"}},
		{"port proxy", "GET", "/v1/boxes/a/ports/80/?wake=1", nil},
	}
	// {origin} is the request's own scheme.
	origins := []struct {
		name string
		hdr  []string
		// refused over plain http as a GET, over plain http as a POST, and over https
		get, post, https bool
	}{
		{"same", []string{"Origin", "{origin}://" + host}, false, false, false},
		{"other port", []string{"Origin", "{origin}://100.100.1.1:7421"}, true, true, true},
		{"other site", []string{"Origin", "{origin}://evil.example"}, true, true, true},
		{"null", []string{"Origin", "null"}, true, true, true},
		{"cross-site", []string{"Sec-Fetch-Site", "cross-site"}, true, true, true},
		{"same-site", []string{"Sec-Fetch-Site", "same-site"}, true, true, true},
		{"typed address", []string{"Sec-Fetch-Site", "none"}, false, false, false},
		{"only a foreign Referer", []string{"Referer", "{origin}://evil.example/x"}, true, false, false},
		{"nothing", nil, true, false, false},
		{"nothing but the header", []string{scriptHeader, "1"}, false, false, false},
		{"console page's Referer", []string{"Referer", "{origin}://" + host + "/boxes/a/files"}, false, false, false},
	}
	// Refused requests first: the box is still asleep after them all.
	for _, wantRefused := range []bool{true, false} {
		for _, cookie := range []bool{true, false} {
			for _, scheme := range []string{"http", "https"} {
				for _, k := range kinds {
					for _, o := range origins {
						want := o.get
						if scheme == "https" {
							want = o.https
						} else if k.method == "POST" {
							want = o.post
						}
						if want != wantRefused {
							continue
						}
						hdr := append([]string{}, k.hdr...)
						for _, v := range o.hdr {
							hdr = append(hdr, strings.ReplaceAll(v, "{origin}", scheme))
						}
						if w := send(cookie, scheme, k.method, k.path, hdr...); refused(w) != want {
							t.Errorf("cookie=%v %s %s from %s: %d %s, want refused=%v", cookie, scheme, k.name, o.name, w.Code, w.Body, want)
						}
					}
				}
			}
		}
		if wantRefused && woken.Load() != 0 {
			t.Fatalf("refused requests woke a box %d times", woken.Load())
		}
	}
	if woken.Load() == 0 {
		t.Fatal("no allowed request woke the box, so the test can't see a wake")
	}

	for _, cookie := range []bool{true, false} {
		for _, c := range []struct {
			name, scheme, path string
			refused            bool
			hdr                []string
		}{
			{"http Origin on https", "https", "/v1/boxes", true, []string{"Origin", "http://" + host}},
			{"https Origin on http", "http", "/v1/boxes", true, []string{"Origin", "https://" + host}},
			{"https Origin behind a proxy", "http", "/v1/config/validate", false, []string{"Origin", "https://" + host, "X-Forwarded-Proto", "https", "Cookie", secureSessionCookieName + "=" + admin.Secret}},
		} {
			if w := send(cookie, c.scheme, "GET", c.path, c.hdr...); refused(w) != c.refused {
				t.Errorf("cookie=%v %s: %d %s, want refused=%v", cookie, c.name, w.Code, w.Body, c.refused)
			}
		}
	}

	evil := "http://evil.example"
	if w := send(false, "http", "POST", "/v1/boxes/a/wake", "Authorization", "Bearer "+admin.Secret, "Origin", evil); refused(w) {
		t.Errorf("bearer token: %d %s", w.Code, w.Body)
	}
	if w := send(false, "http", "GET", "/v1/boxes/a/ports/80/?token="+admin.Secret, "Origin", evil); refused(w) {
		t.Errorf("?token=: %d %s", w.Code, w.Body)
	}
	if w := send(false, "http", "POST", "/mcp"); w.Code != http.StatusOK {
		t.Errorf("tokenless MCP POST: %d %s", w.Code, w.Body)
	}
	if w := send(false, "http", "GET", "/mcp"); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("tokenless MCP GET: %d %s", w.Code, w.Body)
	}

	srv := httptest.NewServer(h)
	defer srv.Close()
	headers := func(path string) http.Header {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.Header
	}
	if got := headers("/v1/boxes"); got.Get("Cross-Origin-Resource-Policy") != "same-origin" || got.Get("X-Content-Type-Options") != "nosniff" || got.Get("Content-Security-Policy") != "frame-ancestors 'none'" {
		t.Errorf("/v1 headers = %v", got)
	}
	// The console asks another machine's health from its own origin.
	if got := headers("/v1/health").Get("Cross-Origin-Resource-Policy"); got != "" {
		t.Errorf("/v1/health has Cross-Origin-Resource-Policy %q", got)
	}
}
