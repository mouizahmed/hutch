package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/store/mem"
	"tailscale.com/net/netns"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/tstest/integration"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/logger"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestTailnetHostname(t *testing.T) {
	for in, want := range map[string]string{
		"homelab":               "hutch-homelab",
		"Hutch VPS_2":           "hutch-hutch-vps-2",
		"":                      "hutch",
		"--":                    "hutch",
		"a.b.example":           "hutch-a-b-example",
		strings.Repeat("x", 80): "hutch-" + strings.Repeat("x", 57),
	} {
		if got := tailnetHostname(in); got != want {
			t.Errorf("tailnetHostname(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTailnetStateIsSealed(t *testing.T) {
	s := newTestServer(t)
	ts := tailnetStore{s.store}
	if _, err := ts.ReadState("_machinekey"); !errors.Is(err, ipn.ErrStateNotExist) {
		t.Fatalf("read missing = %v, want ErrStateNotExist", err)
	}
	secret := []byte("privkey:0123456789abcdef")
	if err := ts.WriteState("_machinekey", secret); err != nil {
		t.Fatal(err)
	}
	got, err := ts.ReadState("_machinekey")
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("read = %q, %v", got, err)
	}
	var raw []byte
	if err := s.store.readDB.QueryRow(`SELECT value FROM tailnet_state WHERE key = '_machinekey'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, secret) {
		t.Fatal("tailnet state is stored in the clear")
	}
	if err := ts.WriteState("_machinekey", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.ReadState("_machinekey"); !errors.Is(err, ipn.ErrStateNotExist) {
		t.Fatalf("read deleted = %v, want ErrStateNotExist", err)
	}
}

func TestHTTPTailnetAdminOnly(t *testing.T) {
	s := newTestServer(t)
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	token := func(scopes ...string) string {
		res, err := s.createToken(api.TokenCreateParams{Name: strings.Join(scopes, ","), Scopes: scopes})
		if err != nil {
			t.Fatal(err)
		}
		return res.Secret
	}
	reqs := []struct {
		method string
		body   any
	}{{http.MethodGet, nil}, {http.MethodPost, map[string]any{"auth_key": "tskey-x"}}, {http.MethodDelete, nil}}
	for _, rq := range reqs {
		resp := doHTTPJSON(t, rq.method, ts.URL+"/v1/tailnet", "", rq.body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s /v1/tailnet unauthenticated = %d, want 401", rq.method, resp.StatusCode)
		}
		for _, scope := range []string{"boxes:read", "boxes:write", "exec", "run", "events", "logins"} {
			resp := doHTTPJSON(t, rq.method, ts.URL+"/v1/tailnet", token(scope), rq.body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s /v1/tailnet (%s) = %d, want 403", rq.method, scope, resp.StatusCode)
			}
		}
	}
	admin := token("admin")

	resp := doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/tailnet", admin, nil)
	var st api.TailnetStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil || resp.StatusCode != http.StatusOK || st.State != api.TailnetOff {
		t.Fatalf("GET /v1/tailnet = %d %+v %v, want off", resp.StatusCode, st, err)
	}
	resp.Body.Close()

	resp = doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/tailnet", admin, map[string]any{"control_url": "ftp://example.com"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /v1/tailnet bad control_url = %d, want 400", resp.StatusCode)
	}

	// A stored key is never returned, only that there is one.
	const key = "tskey-auth-kSECRETSECRET-0123456789"
	if err := s.store.putTailnet(tailnetConfig{hostname: "hutch-x", authKey: s.store.userKey.Seal("tailnet/auth-key", []byte(key))}); err != nil {
		t.Fatal(err)
	}
	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/tailnet", admin, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), key) || strings.Contains(string(body), "kSECRET") {
		t.Fatalf("GET /v1/tailnet leaks the auth key: %s", body)
	}
	if err := json.Unmarshal(body, &st); err != nil || !st.AuthKeyStored || st.Hostname != "hutch-x" {
		t.Fatalf("GET /v1/tailnet = %s", body)
	}
	var raw []byte
	if err := s.store.readDB.QueryRow(`SELECT auth_key FROM tailnet`).Scan(&raw); err != nil || bytes.Contains(raw, []byte(key)) {
		t.Fatalf("auth key stored in the clear (%v)", err)
	}
	resp = doHTTPJSON(t, http.MethodDelete, ts.URL+"/v1/tailnet", admin, nil)
	resp.Body.Close()
	if c, _ := s.store.tailnet(); resp.StatusCode != http.StatusOK || c != nil {
		t.Fatalf("DELETE /v1/tailnet = %d, row %+v", resp.StatusCode, c)
	}
}

// startTestControl runs Tailscale's test coordination server and a DERP relay.
func startTestControl(t *testing.T) string {
	netns.SetEnabled(false)
	t.Cleanup(func() { netns.SetEnabled(true) })
	control := &testcontrol.Server{
		DERPMap:        integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1"),
		DNSConfig:      &tailcfg.DNSConfig{Proxied: true},
		MagicDNSDomain: "tail-scale.ts.net",
		Logf:           logger.Discard,
	}
	control.HTTPTestServer = httptest.NewUnstartedServer(control)
	control.HTTPTestServer.Start()
	t.Cleanup(control.HTTPTestServer.Close)
	return control.HTTPTestServer.URL
}

func waitTailnet(t *testing.T, s *Server, state string) api.TailnetStatus {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		st, err := s.tailnetStatusNow(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if st.State == state && (state != api.TailnetRunning || st.DNSName != "" && strings.HasPrefix(st.URL, "https://")) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("tailnet state %+v, want %s", st, state)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestTailnetServesConsoleAndMovesWithTheDatabase joins a lead to a test
// tailnet, reaches its console and API from another node by MagicDNS name with
// the host, Origin and sign-in checks still on, carries the node to a copy of
// the database as a handover does, and leaves.
func TestTailnetServesConsoleAndMovesWithTheDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("starts tailnet nodes")
	}
	controlURL := startTestControl(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	s := newTestServer(t)
	s.local = "w1"
	if err := s.store.ensureWorker("w1", "homelab"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopTailnet)
	st, err := s.tailnetUp(ctx, api.TailnetUpParams{AuthKey: "tskey-test", ControlURL: controlURL})
	if err != nil {
		t.Fatal(err)
	}
	if st.Hostname != "hutch-homelab" || !st.AuthKeyStored {
		t.Fatalf("up = %+v", st)
	}
	st = waitTailnet(t, s, api.TailnetRunning)
	if !strings.HasPrefix(st.DNSName, "hutch-homelab.") || len(st.IPs) == 0 || st.URL != "https://"+st.DNSName+"/" {
		t.Fatalf("running = %+v", st)
	}

	for viaNode, want := range map[bool]string{false: "127.0.0.1", true: st.IPs[0]} {
		if own, err := s.ownAddrs(ctx, viaNode); err != nil || !slices.Contains(own, netip.MustParseAddr(want)) {
			t.Fatalf("own addresses (through the node: %v) = %v, %v; want %s in them", viaNode, own, err, want)
		}
	}

	peer := &tsnet.Server{Dir: t.TempDir(), ControlURL: controlURL, Hostname: "phone", Store: new(mem.Store), Ephemeral: true, Logf: logger.Discard, UserLogf: logger.Discard}
	t.Cleanup(func() { peer.Close() })
	if _, err := peer.Up(ctx); err != nil {
		t.Fatal(err)
	}
	client := peer.HTTPClient()
	client.Timeout = 20 * time.Second
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, host, path string, hdr map[string]string) *http.Response {
		t.Helper()
		_, port, _ := net.SplitHostPort(host)
		req, _ := http.NewRequestWithContext(ctx, method, "http://"+net.JoinHostPort(st.IPs[0], port)+path, nil)
		req.Host = host
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		var resp *http.Response
		// The first packets wait for the peers to find each other.
		for range 20 {
			if resp, err = client.Do(req); err == nil {
				return resp
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("%s %s over the tailnet: %v", method, path, err)
		return nil
	}
	tsHost := net.JoinHostPort(st.DNSName, "7420")
	expect := func(resp *http.Response, code int, what string) {
		t.Helper()
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != code {
			t.Fatalf("%s = %d %s, want %d", what, resp.StatusCode, body, code)
		}
	}
	expect(do(http.MethodGet, tsHost, "/v1/health", nil), http.StatusOK, "health by MagicDNS name")
	expect(do(http.MethodGet, tsHost, "/", nil), http.StatusOK, "console by MagicDNS name")
	// Previews have their own origin on the node too.
	expect(do(http.MethodGet, net.JoinHostPort(st.DNSName, "7421"), "/_hutch_preview?code=pv_bad", nil), http.StatusUnauthorized, "preview exchange by MagicDNS name")
	// And a box port's preview has a port of its own there.
	if err := s.store.ensureWorker("w1", "main"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "box-a", Worker: "w1", State: api.BoxRunning, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	linked := do(http.MethodGet, tsHost, "/v1/boxes/box-a/ports/3000/link", map[string]string{"Authorization": "Bearer " + admin.Secret})
	var link previewLinkHTTPResponse
	if err := json.NewDecoder(linked.Body).Decode(&link); err != nil || linked.StatusCode != http.StatusOK {
		t.Fatalf("preview link over the tailnet = %d %v", linked.StatusCode, err)
	}
	linked.Body.Close()
	boxURL, err := url.Parse(link.URL)
	if err != nil || boxURL.Hostname() != st.DNSName || boxURL.Port() == "7421" {
		t.Fatalf("preview link = %q", link.URL)
	}
	// A desktop's link is on the name with a certificate, and refused without one.
	if err := s.store.putMeta("box-a", boxMeta{desktop: true}); err != nil {
		t.Fatal(err)
	}
	for _, certErr := range []error{errors.New("no certificate"), nil} {
		s.certFn = func(context.Context, *tailnetNode, string) error { return certErr }
		for _, cli := range []bool{false, true} {
			req := httptest.NewRequest(http.MethodGet, "http://"+tsHost+"/v1/boxes/box-a/desktop/link", nil)
			req.Header.Set("Authorization", "Bearer "+admin.Secret)
			rctx := context.WithValue(req.Context(), viaTailnetKey{}, true)
			if cli {
				rctx = context.WithValue(req.Context(), cliCaller{}, &api.APIToken{Scopes: []string{"admin"}})
			}
			w := httptest.NewRecorder()
			s.HTTPHandler().ServeHTTP(w, req.WithContext(rctx))
			want := `"preview_origin":"https://` + boxURL.Hostname() + `:7501"`
			if certErr != nil {
				want = `"needs_https"`
			}
			if !strings.Contains(w.Body.String(), want) {
				t.Errorf("desktop link (CLI: %v, certificate: %v) = %s, want %s", cli, certErr, w.Body, want)
			}
		}
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	expect(do(http.MethodGet, boxURL.Host, boxURL.RequestURI(), nil), http.StatusFound, "a box's preview port on the node")

	short, _, _ := strings.Cut(st.DNSName, ".")
	expect(do(http.MethodGet, net.JoinHostPort(short, "7420"), "/v1/health", nil), http.StatusOK, "health by short name")
	expect(do(http.MethodGet, "rebound.example.com:7420", "/v1/health", nil), http.StatusForbidden, "health by another name")
	expect(do(http.MethodGet, tsHost, "/v1/tailnet", nil), http.StatusUnauthorized, "status without signing in")
	cookie := map[string]string{"Cookie": sessionCookieName + "=" + admin.Secret, scriptHeader: "1"}
	expect(do(http.MethodGet, tsHost, "/v1/tailnet", cookie), http.StatusOK, "status with a session")
	expect(do(http.MethodPost, tsHost, "/v1/tailnet", map[string]string{"Cookie": cookie["Cookie"], "Origin": "http://evil.example.com"}), http.StatusForbidden, "cross-origin cookie POST")
	// The same origin gets past the checks, to the handler: already on the tailnet.
	expect(do(http.MethodPost, tsHost, "/v1/tailnet", map[string]string{"Cookie": cookie["Cookie"], "Origin": "http://" + tsHost}), http.StatusConflict, "same-origin cookie POST")

	// api.tailscale_allow, checked with the node's real WhoIs: the peer's
	// login signs in with no token, and anyone else is refused with one.
	plc, err := peer.LocalClient()
	if err != nil {
		t.Fatal(err)
	}
	pst, err := plc.StatusWithoutPeers(ctx)
	if err != nil || pst.Self == nil {
		t.Fatalf("peer status: %v", err)
	}
	login := pst.User[pst.Self.UserID].LoginName
	if login == "" {
		t.Fatal("the test tailnet gave the peer no login")
	}
	setTailscaleAllow(t, s, `["`+strings.ToUpper(login)+`"]`)
	resp := do(http.MethodGet, tsHost, "/v1/session", map[string]string{scriptHeader: "1"})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"auth_method":"tailscale"`) || !strings.Contains(string(body), `"login":"`+login+`"`) {
		t.Fatalf("session as an allowed Tailscale user = %d %s", resp.StatusCode, body)
	}
	expect(do(http.MethodPost, tsHost, "/v1/tailnet", map[string]string{"Origin": "https://evil.example"}), http.StatusForbidden, "cross-origin POST signed in by Tailscale")
	setTailscaleAllow(t, s, `["someone-else@example.com"]`)
	expect(do(http.MethodGet, tsHost, "/v1/tailnet", map[string]string{"Authorization": "Bearer " + admin.Secret}), http.StatusForbidden, "admin token from outside api.tailscale_allow")
	setTailscaleAllow(t, s, `[]`)

	if c := s.doctorTailnet(ctx); c.Status != "ok" || !strings.Contains(c.Detail, st.DNSName) {
		t.Fatalf("doctor = %+v", c)
	}
	wl, err := s.webLogin(ctx, nil, nil)
	if err != nil || wl.(api.WebLoginResult).TailnetURL != st.URL {
		t.Fatalf("web login = %+v, %v", wl, err)
	}

	// A handover: the database and master key go to another machine, and this
	// one's node stops. There the same node comes up under the same name.
	copyDir := t.TempDir()
	if _, err := s.store.writeDB.ExecContext(ctx, `VACUUM INTO ?`, filepath.Join(copyDir, "hutch.db")); err != nil {
		t.Fatal(err)
	}
	mk, err := os.ReadFile(filepath.Join(s.cfg.Dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copyDir, "master.key"), mk, 0o600); err != nil {
		t.Fatal(err)
	}
	s.stopTailnet()
	s2, err := New(Config{Dir: copyDir, Local: "w2"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s2.stopTailnet(); s2.keyProxy.Shutdown(); s2.store.close() })
	if err := s2.store.ensureWorker("w2", "vps2"); err != nil {
		t.Fatal(err)
	}
	if err := s2.startTailnet(ctx); err != nil {
		t.Fatal(err)
	}
	st2 := waitTailnet(t, s2, api.TailnetRunning)
	if st2.DNSName != st.DNSName || st2.IPs[0] != st.IPs[0] || st2.Hostname != "hutch-homelab" {
		t.Fatalf("after handover %+v, want %s at %s", st2, st.DNSName, st.IPs[0])
	}
	expect(do(http.MethodGet, tsHost, "/v1/health", nil), http.StatusOK, "health after handover")
	expect(do(http.MethodGet, boxURL.Host, "/_hutch_preview?code=pv_bad", nil), http.StatusUnauthorized, "a box's port after handover")

	// Leaving removes the node, its listener and its state.
	if err := s2.tailnetDown(); err != nil {
		t.Fatal(err)
	}
	if st := waitTailnet(t, s2, api.TailnetOff); st.Hostname != "" {
		t.Fatalf("after leaving %+v", st)
	}
	var n int
	if err := s2.store.readDB.QueryRow(`SELECT (SELECT COUNT(*) FROM tailnet) + (SELECT COUNT(*) FROM tailnet_state)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("tailnet rows left: %d (%v)", n, err)
	}
	dctx, dcancel := context.WithTimeout(ctx, 3*time.Second)
	defer dcancel()
	if c, err := peer.Dial(dctx, "tcp", net.JoinHostPort(st.IPs[0], "7420")); err == nil {
		c.Close()
		t.Fatal("the node's API port still answers after leaving")
	}
	if s2.isTailnetHost(st.DNSName) {
		t.Fatal("the host check still takes the tailnet name after leaving")
	}
}

// Signing in over HTTPS sets a Secure __Host- cookie of its own, and over HTTP
// the plain one, so a browser that signed in on the node's HTTPS URL can
// still sign in on its HTTP port: it won't let HTTP replace a Secure cookie.
// Each scheme reads only its own cookie.
func TestSessionCookiePerScheme(t *testing.T) {
	s := newTestServer(t)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	signIn := func(ts *httptest.Server) *http.Cookie {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/session", strings.NewReader(`{"token":"`+admin.Secret+`"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if cs := resp.Cookies(); resp.StatusCode != http.StatusOK || len(cs) != 1 {
			t.Fatalf("sign in = %d, cookies %+v", resp.StatusCode, cs)
		}
		return resp.Cookies()[0]
	}
	session := func(ts *httptest.Server, c *http.Cookie) int {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/v1/session", nil)
		req.AddCookie(c)
		req.Header.Set(scriptHeader, "1")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	plain := httptest.NewServer(s.HTTPHandler())
	defer plain.Close()
	secure := httptest.NewTLSServer(s.HTTPHandler())
	defer secure.Close()

	sc := signIn(secure)
	if sc.Name != secureSessionCookieName || !sc.Secure || !sc.HttpOnly || sc.Path != "/" || sc.SameSite != http.SameSiteStrictMode {
		t.Fatalf("HTTPS session cookie = %+v", sc)
	}
	pc := signIn(plain)
	if pc.Name != sessionCookieName || pc.Secure {
		t.Fatalf("HTTP session cookie = %+v", pc)
	}
	if session(secure, sc) != http.StatusOK || session(plain, pc) != http.StatusOK {
		t.Fatal("a session doesn't work on the scheme that set it")
	}
	// A cookie under the other scheme's name isn't read.
	if code := session(secure, &http.Cookie{Name: sessionCookieName, Value: pc.Value}); code != http.StatusUnauthorized {
		t.Fatalf("HTTP cookie over HTTPS = %d; want 401", code)
	}
}
