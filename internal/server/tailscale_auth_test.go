package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"github.com/mouizahmed/hutch/internal/api"
)

// fakeWhoIs answers WhoIs from a table of peers by IP, and records each call.
type fakeWhoIs struct {
	mu    sync.Mutex
	calls []string // "node <addr>" or "host <addr>"
	peers map[string]*apitype.WhoIsResponse
}

func (f *fakeWhoIs) whoIs(_ context.Context, viaNode bool, addr string) (*apitype.WhoIsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	via := "host "
	if viaNode {
		via = "node "
	}
	f.calls = append(f.calls, via+addr)
	ip, _, _ := strings.Cut(addr, ":")
	if who, ok := f.peers[ip]; ok {
		return who, nil
	}
	return nil, errors.New("tailscaled isn't running")
}

func (f *fakeWhoIs) taken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

func tsPeer(name, login string, tags ...string) *apitype.WhoIsResponse {
	return &apitype.WhoIsResponse{Node: &tailcfg.Node{ComputedName: name, Tags: tags}, UserProfile: &tailcfg.UserProfile{LoginName: login}}
}

func setTailscaleAllow(t *testing.T, s *Server, allow string) {
	t.Helper()
	cur, err := s.store.config("machine")
	if err != nil {
		t.Fatal(err)
	}
	_, conflict, err := s.configPut(t.Context(), api.ConfigPutParams{Name: "machine", BaseVersion: cur.Version, Content: "api.tailscale_allow = " + allow + "\n"})
	if err != nil || conflict {
		t.Fatalf("put api.tailscale_allow: conflict %v, %v", conflict, err)
	}
}

// TestTailscaleIdentityAuth is HUTCH-83: with api.tailscale_allow set, a
// tailnet caller outside it is refused even with a valid admin token, and one
// Tailscale can't identify is refused; an allowed caller signs in with no token
// but only from the console's own origin, and a token it brings keeps its own
// scopes. Loopback and an empty allowlist keep plain token auth.
func TestTailscaleIdentityAuth(t *testing.T) {
	s := newTestServer(t)
	fw := &fakeWhoIs{peers: map[string]*apitype.WhoIsResponse{
		"100.64.0.1": tsPeer("alice-laptop", "Alice@Example.com"),
		"100.64.0.2": tsPeer("bob-laptop", "bob@example.com"),
		"100.64.0.3": tsPeer("ci-runner", "tagged-devices", "tag:ops"),
		// A tagged node whose profile names an allowed login still isn't that user.
		"100.64.0.4": tsPeer("impostor", "alice@example.com", "tag:ci"),
	}}
	s.whoIsFn = fw.whoIs
	s.ownAddrsFn = func(context.Context, bool) ([]netip.Addr, error) { return nil, nil }
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addTestEnvironment("github.com/acme/alpha", "alpha"); err != nil {
		t.Fatal(err)
	}
	environment, err := s.createToken(api.TokenCreateParams{Name: "environment", Scopes: []string{"admin"}, Environment: "github.com/acme/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	h := s.HTTPHandler()
	const host = "100.100.1.1:7420"
	type req struct {
		method, path, from string
		viaNode            bool
		hdr                []string
		body               string
	}
	do := func(q req) (int, string) {
		t.Helper()
		r := httptest.NewRequest(q.method, "http://"+host+q.path, strings.NewReader(q.body))
		r.RemoteAddr = q.from
		r.Header.Set(scriptHeader, "1")
		if q.viaNode {
			r = r.WithContext(context.WithValue(r.Context(), viaTailnetKey{}, true))
		}
		for i := 0; i+1 < len(q.hdr); i += 2 {
			r.Header.Set(q.hdr[i], q.hdr[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	bearer := func(secret string) []string { return []string{"Authorization", "Bearer " + secret} }
	evil := []string{"Origin", "https://evil.example", "Sec-Fetch-Site", "cross-site"}
	const alice, bob, ops, impostor, unknown = "100.64.0.1:40000", "100.64.0.2:40000", "100.64.0.3:40000", "100.64.0.4:40000", "100.64.0.9:40000"

	type tc struct {
		name string
		req
		code    int
		contain string
	}
	check := func(cases []tc) {
		t.Helper()
		for _, c := range cases {
			code, body := do(c.req)
			if code != c.code || !strings.Contains(body, c.contain) {
				t.Errorf("%s: %d %s, want %d containing %q", c.name, code, strings.TrimSpace(body), c.code, c.contain)
			}
		}
	}

	// With no allowlist, nothing changes from token auth, and nobody asks Tailscale.
	check([]tc{
		{"off: tailnet caller with no token", req{method: "GET", path: "/v1/session", from: bob}, 401, "unauthorized"},
		{"off: tailnet caller with a token", req{method: "GET", path: "/v1/boxes", from: bob, hdr: bearer(admin.Secret)}, 200, ""},
		{"off: through the node with no token", req{method: "GET", path: "/v1/session", from: alice, viaNode: true}, 401, "unauthorized"},
	})
	if c := fw.taken(); len(c) != 0 {
		t.Fatalf("WhoIs called with no allowlist: %v", c)
	}

	setTailscaleAllow(t, s, `["alice@example.com", "tag:ops"]`)
	sameOrigin := []string{"Origin", "http://" + host, "Sec-Fetch-Site", "same-origin", "Content-Type", "application/json"}
	check([]tc{
		// Allowed callers sign in with nothing else.
		{"allowed user, no token", req{method: "GET", path: "/v1/session", from: alice}, 200, `"auth_method":"tailscale"`},
		{"allowed user is the operator", req{method: "GET", path: "/v1/config", from: alice}, 200, ""},
		{"allowed user through the node", req{method: "GET", path: "/v1/session", from: alice, viaNode: true}, 200, `"login":"Alice@Example.com"`},
		{"allowed tag, no token", req{method: "GET", path: "/v1/session", from: ops}, 200, `"tags":["tag:ops"]`},
		{"allowed user with a stale cookie", req{method: "GET", path: "/v1/session", from: alice, hdr: []string{"Cookie", sessionCookieName + "=gone"}}, 200, `"auth_method":"tailscale"`},
		{"allowed user, same-origin write", req{method: "POST", path: "/v1/tokens", from: alice, hdr: sameOrigin, body: `{"name":"from-console","scopes":["boxes:read"]}`}, 201, `"secret"`},
		{"allowed user, write from no browser", req{method: "POST", path: "/v1/config/validate", from: alice, body: `{"name":"machine","content":""}`}, 200, ""},

		// Outside the allowlist, a valid admin token doesn't help.
		{"other user with an admin token", req{method: "GET", path: "/v1/boxes", from: bob, hdr: bearer(admin.Secret)}, 403, "tailscale_forbidden"},
		{"other user with an admin cookie", req{method: "GET", path: "/v1/boxes", from: bob, hdr: []string{"Cookie", sessionCookieName + "=" + admin.Secret}}, 403, "bob@example.com isn't in api.tailscale_allow"},
		{"other user, console page", req{method: "GET", path: "/", from: bob}, 403, "tailscale_forbidden"},
		{"other user, MCP", req{method: "POST", path: "/mcp", from: bob, hdr: bearer(admin.Secret), body: "{}"}, 403, "tailscale_forbidden"},
		{"tagged node with an allowed user's profile", req{method: "GET", path: "/v1/session", from: impostor, hdr: bearer(admin.Secret)}, 403, "impostor (tag:ci) isn't in api.tailscale_allow"},
		{"WhoIs fails, admin token", req{method: "GET", path: "/v1/boxes", from: unknown, hdr: bearer(admin.Secret)}, 403, "tailscale_unverified"},
		{"WhoIs fails through the node", req{method: "GET", path: "/v1/health", from: unknown, viaNode: true}, 403, "tailscale_unverified"},

		// A token from an allowed caller keeps its own scopes.
		{"environment token from an allowed user, machine endpoint", req{method: "GET", path: "/v1/config", from: alice, hdr: bearer(environment.Secret)}, 403, "environment-scoped tokens cannot access machine endpoints"},
		{"environment token from an allowed user, admin route", req{method: "GET", path: "/v1/tokens", from: alice, hdr: bearer(environment.Secret)}, 403, "forbidden"},
		{"environment token is what the session reports", req{method: "GET", path: "/v1/session", from: alice, hdr: bearer(environment.Secret)}, 200, `"auth_method":"token"`},
		{"bad token from an allowed user", req{method: "GET", path: "/v1/boxes", from: alice, hdr: bearer("nope")}, 401, "unauthorized"},

		// A browser on the tailnet sends the operator's identity with any
		// site's request; only the console's own origin gets the operator.
		{"cross-origin POST", req{method: "POST", path: "/v1/tokens", from: alice, hdr: []string{"Origin", "https://evil.example"}, body: `{"name":"x","scopes":["admin"]}`}, 403, "origin_forbidden"},
		{"cross-origin DELETE", req{method: "DELETE", path: "/v1/tokens/tok_x", from: alice, hdr: []string{"Origin", "https://evil.example"}}, 403, "origin_forbidden"},
		{"cross-origin PUT", req{method: "PUT", path: "/v1/config", from: alice, hdr: []string{"Origin", "https://evil.example"}, body: `{}`}, 403, "origin_forbidden"},
		{"cross-site POST, Origin hidden", req{method: "POST", path: "/v1/tokens", from: alice, hdr: []string{"Sec-Fetch-Site", "cross-site"}, body: `{}`}, 403, "origin_forbidden"},
		{"same-site POST from the preview port", req{method: "POST", path: "/v1/tokens", from: alice, hdr: []string{"Origin", "http://100.100.1.1:7421", "Sec-Fetch-Site", "same-site"}, body: `{}`}, 403, "origin_forbidden"},
		{"cross-site GET", req{method: "GET", path: "/v1/boxes", from: alice, hdr: []string{"Sec-Fetch-Site", "cross-site"}}, 403, "origin_forbidden"},
		{"cross-origin WebSocket", req{method: "GET", path: "/v1/boxes/b1/attach", from: alice, hdr: append([]string{"Connection", "Upgrade", "Upgrade", "websocket", "Sec-WebSocket-Version", "13", "Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ=="}, evil...)}, 403, "origin_forbidden"},
		{"cross-origin MCP", req{method: "POST", path: "/mcp", from: alice, hdr: evil, body: "{}"}, 403, "origin_forbidden"},
		// A bearer token isn't sent by a browser on its own, so it isn't held to the origin.
		{"cross-origin POST with a bearer token", req{method: "POST", path: "/v1/config/validate", from: alice, hdr: append(bearer(admin.Secret), "Origin", "https://evil.example"), body: `{"name":"machine","content":""}`}, 200, ""},
	})
	if c := fw.taken(); len(c) == 0 || c[0] != "host "+alice || !strings.Contains(strings.Join(c, ","), "node "+alice) {
		t.Fatalf("WhoIs calls = %v, want the host's tailscaled for api.listen callers and the node for its own", c)
	}

	// Loopback (an SSH tunnel, or the lead itself) keeps token auth, unchecked by Tailscale.
	check([]tc{
		{"loopback, no token", req{method: "GET", path: "/v1/session", from: "127.0.0.1:40000"}, 401, "unauthorized"},
		{"loopback, admin token", req{method: "GET", path: "/v1/config", from: "127.0.0.1:40000", hdr: bearer(admin.Secret)}, 200, `"`},
		{"LAN, admin token", req{method: "GET", path: "/v1/session", from: "192.168.1.20:40000", hdr: bearer(admin.Secret)}, 200, `"auth_method":"token"`},
	})
	if c := fw.taken(); len(c) != 0 {
		t.Fatalf("WhoIs called for loopback or LAN callers: %v", c)
	}

	// Emptying the allowlist turns Tailscale sign-in off again.
	setTailscaleAllow(t, s, `[]`)
	check([]tc{{"off again: allowed user with no token", req{method: "GET", path: "/v1/session", from: alice}, 401, "unauthorized"}})
}

// TestTailscaleOwnMachine: a request from the lead's own machine isn't signed
// in as the machine's owner, since any process there can send one.
func TestTailscaleOwnMachine(t *testing.T) {
	s := newTestServer(t)
	const lead, laptop, stranger = "100.64.0.1", "100.64.0.2", "100.64.0.3"
	s.whoIsFn = (&fakeWhoIs{peers: map[string]*apitype.WhoIsResponse{
		lead:     tsPeer("lead", "alice@example.com"),
		laptop:   tsPeer("laptop", "alice@example.com"),
		stranger: tsPeer("lead-of-bob", "bob@example.com"),
	}}).whoIs
	own, ownErr := []netip.Addr{netip.MustParseAddr(lead), netip.MustParseAddr(stranger)}, error(nil)
	s.ownAddrsFn = func(context.Context, bool) ([]netip.Addr, error) { return own, ownErr }
	if _, err := s.store.addTestEnvironment("github.com/acme/alpha", "alpha"); err != nil {
		t.Fatal(err)
	}
	scoped, err := s.createToken(api.TokenCreateParams{Name: "scoped", Scopes: []string{"boxes:read"}, Environment: "github.com/acme/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	setTailscaleAllow(t, s, `["alice@example.com"]`)
	h := s.HTTPHandler()
	check := func(what, from, path, token string, want int) {
		t.Helper()
		for _, viaNode := range []bool{false, true} {
			r := httptest.NewRequest("GET", "http://100.64.0.1:7420"+path, nil)
			r.RemoteAddr = from + ":40000"
			r = r.WithContext(context.WithValue(r.Context(), viaTailnetKey{}, viaNode))
			r.Header.Set(scriptHeader, "1")
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != want {
				t.Errorf("%s (through the node: %v): GET %s = %d %s, want %d", what, viaNode, path, w.Code, strings.TrimSpace(w.Body.String()), want)
			}
		}
	}
	for range 2 { // the second time from the cache
		check("the lead", lead, "/v1/environments", "", 401)
		check("the lead", lead, "/v1/config", "", 401)
		check("the lead with a token", lead, "/v1/environments", scoped.Secret, 200)
		check("the lead with a token", lead, "/v1/config", scoped.Secret, 403)
		check("the owner's laptop", laptop, "/v1/config", "", 200)
	}
	check("the lead of someone not allowed", stranger, "/v1/environments", scoped.Secret, 403)

	s.whoIsCache, ownErr = nil, errors.New("tailscaled didn't answer")
	check("laptop, own addresses unknown", laptop, "/v1/config", "", 401)
	ownErr = nil
	check("laptop, own addresses known again", laptop, "/v1/config", "", 200)
}

func TestTailscaleCallerIsABrowserForWakes(t *testing.T) {
	r := httptest.NewRequest("GET", "/v1/boxes/b1/files", nil)
	if isCookieAuth(r) {
		t.Fatal("a request with nothing is a browser")
	}
	r = r.WithContext(context.WithValue(r.Context(), tailscaleCallerKey{}, &tailscaleIdentity{Login: "alice@example.com"}))
	if !isCookieAuth(r) {
		t.Fatal("a console signed in by Tailscale wakes boxes like a token")
	}
	r.Header.Set("Authorization", "Bearer x")
	if isCookieAuth(r) {
		t.Fatal("a bearer token from a Tailscale caller doesn't wake like a browser")
	}
}
