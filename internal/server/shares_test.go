package server

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
	"github.com/mouizahmed/hutch/internal/ws"
)

// shareEnv is a lead with two boxes in two environments, their ports served by one
// guest app that answers with the box port it was reached as, and its /v1 and
// preview listeners.
type shareEnv struct {
	s        *Server
	api      *httptest.Server
	preview  *httptest.Server
	admin    string // an admin token
	wakes    *atomic.Int32
	guestApp *httptest.Server
}

func newShareEnv(t *testing.T, dir string) *shareEnv {
	t.Helper()
	guestApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Errorf("a shared request leaked its cookies to the box: %q", r.Header.Get("Cookie"))
		}
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			// As Selkies does with Host, and code-server with X-Forwarded-Host first.
			// Next takes localhost and not 127.0.0.1.
			if o := r.Header.Get("Origin"); o != "" && (!strings.HasPrefix(o, "http://localhost:") || o != "http://"+r.Host || o != "http://"+cmp.Or(r.Header.Get("X-Forwarded-Host"), r.Host)) {
				http.Error(w, "app refused Origin "+o, http.StatusForbidden)
				return
			}
			c, err := ws.Upgrade(w, r)
			if err != nil {
				return
			}
			defer c.Close()
			for {
				op, data, err := c.ReadMessage()
				if err != nil {
					return
				}
				_ = c.WriteFrame(op, append([]byte("echo:"), data...))
			}
		}
		http.SetCookie(w, &http.Cookie{Name: shareCookieName, Value: "evil", Path: "/"})
		w.Header().Set("X-Seen-Query", r.URL.RawQuery)
		w.Header().Set("X-Seen-URI", r.RequestURI)
		_, _ = io.WriteString(w, "served "+r.Header.Get("X-Forwarded-Prefix")+" "+r.URL.Path)
	}))
	t.Cleanup(guestApp.Close)

	s, err := New(Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.store.close() })
	now := time.Now().UTC()
	boxes := []api.Box{
		{ID: "box-a", Worker: "w1", Environment: "github.com/acme/alpha", Kind: api.BoxWork, State: api.BoxRunning, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
		{ID: "box-b", Worker: "w1", Environment: "github.com/acme/beta", Kind: api.BoxWork, State: api.BoxRunning, Generation: 1, VCPUs: 2, MemMiB: 2048, Created: now},
	}
	var wakes atomic.Int32
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "main", Online: true, CPUs: 8, MemMiB: 16384, Boxes: boxes}, rpc.Mux{
		api.BoxWake: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			wakes.Add(1)
			b, _ := s.store.box(p.ID)
			b.State = api.BoxRunning
			return b, nil
		},
	}, rpc.Streams{
		api.BoxDial: func(_ context.Context, _ json.RawMessage, conn net.Conn) error {
			up, err := net.Dial("tcp", guestApp.Listener.Addr().String())
			if err != nil {
				return err
			}
			// As the worker's agent does: an OK, then the port's bytes.
			if err := wire.Write(conn, guestproto.Response{Type: guestproto.RespOK}); err != nil {
				return err
			}
			rpc.Splice(conn, up)
			return nil
		},
	})
	for _, p := range [][2]string{{"github.com/acme/alpha", "alpha"}, {"github.com/acme/beta", "beta"}} {
		if _, err := s.store.environment(p[0]); err != nil {
			if _, err := s.store.addTestEnvironment(p[0], p[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, b := range boxes {
		if _, err := s.store.box(b.ID); err == nil {
			continue // kept from before a restart
		}
		if err := s.store.putBox(b); err != nil {
			t.Fatal(err)
		}
		if err := s.store.putMeta(b.ID, boxMeta{environment: b.Environment, kind: b.Kind}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.recordBoxNetwork(b.ID, keys.EgressOpen, nil, nil, api.InboundProxy); err != nil {
			t.Fatal(err)
		}
	}

	apiServer := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(apiServer.Close)
	previewServer := httptest.NewServer(s.PreviewHandler())
	t.Cleanup(previewServer.Close)
	s.mu.Lock()
	s.httpListen = apiServer.Listener.Addr().String()
	s.httpActive = true
	s.previewListen = previewServer.Listener.Addr().String()
	s.mu.Unlock()

	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	return &shareEnv{s: s, api: apiServer, preview: previewServer, admin: admin.Secret, wakes: &wakes, guestApp: guestApp}
}

func (e *shareEnv) call(t *testing.T, token, method, path, body string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequestWithContext(t.Context(), method, e.api.URL+path, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (e *shareEnv) share(t *testing.T, box string, port int, body string) api.ShareCreateResult {
	t.Helper()
	status, out := e.call(t, e.admin, http.MethodPost, "/v1/boxes/"+box+"/ports/"+strconv.Itoa(port)+"/shares", body)
	if status != http.StatusCreated {
		t.Fatalf("create share on %s:%d = %d %s", box, port, status, out)
	}
	var res api.ShareCreateResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	return res
}

// browser is a fresh browser: a cookie jar and no console session.
func browser(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar}
}

// openShare opens a share link and returns the path it led to.
func openShare(t *testing.T, c *http.Client, link string) string {
	t.Helper()
	resp, err := c.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open %s = %d", link, resp.StatusCode)
	}
	return resp.Request.URL.Path
}

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A share link opens its box port in a browser with no console session, and
// that browser gets nothing else: no other port or box, no /v1, no console.
func TestShareLinkOpensOnlyItsBoxPort(t *testing.T) {
	e := newShareEnv(t, t.TempDir())
	res := e.share(t, "box-a", 3000, "")
	if !strings.HasPrefix(res.URL, e.preview.URL+"/_hutch_share?key=hs_") || res.Path == "" || !strings.HasSuffix(res.URL, res.Path) {
		t.Fatalf("share URL = %q (path %q), want one on the preview listener %s", res.URL, res.Path, e.preview.URL)
	}
	if got := res.Share.Expires.Sub(res.Share.Created); got != shareDefaultTTL {
		t.Fatalf("default expiry = %v, want %v", got, shareDefaultTTL)
	}

	b := browser(t)
	path := openShare(t, b, res.URL)
	if !strings.HasSuffix(path, "/box-a/3000/") {
		t.Fatalf("the share led to %s", path)
	}
	if status, body := get(t, b, e.preview.URL+path+"app.js"); status != http.StatusOK || body != "served "+strings.TrimSuffix(path, "/")+" /app.js" {
		t.Fatalf("a page under the shared port = %d %q", status, body)
	}
	u, _ := url.Parse(e.preview.URL)
	for _, c := range b.Jar.Cookies(&url.URL{Scheme: "http", Host: u.Host, Path: path}) {
		if c.Name == shareCookieName && c.Value == "evil" {
			t.Fatal("the box set the share cookie")
		}
	}

	base := strings.TrimSuffix(path, "/box-a/3000/")
	for _, p := range []string{"/box-a/3000/", base + "/box-a/3001/", base + "/box-b/3000/", "/box-a/3001/", "/box-b/3000/", "/box-a/30000/", "/v1/boxes", "/v1/boxes/box-a", "/_hutch_preview"} {
		if status, body := get(t, b, e.preview.URL+p); status == http.StatusOK || strings.HasPrefix(body, "served") {
			t.Errorf("shared browser GET preview %s = %d %q, want refused", p, status, body)
		}
	}
	// The cookie is only for the preview listener's path; /v1 and the console
	// take no share cookie as a session, even sent there by hand.
	grant := ""
	for _, c := range b.Jar.Cookies(&url.URL{Scheme: "http", Host: u.Host, Path: path}) {
		if c.Name == shareCookieName && c.Value != "evil" {
			grant = c.Value
		}
	}
	if !strings.HasPrefix(grant, "sg_") {
		t.Fatalf("share cookie = %q", grant)
	}
	for _, p := range []string{"/v1/boxes", "/v1/boxes/box-a", "/v1/boxes/box-a/ports/3000/", "/v1/session"} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, e.api.URL+p, nil)
		req.AddCookie(&http.Cookie{Name: shareCookieName, Value: grant})
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: grant})
		req.Header.Set(scriptHeader, "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s with the share grant = %d, want 401", p, resp.StatusCode)
		}
	}
	if status, _ := e.call(t, grant, http.MethodGet, "/v1/boxes", ""); status != http.StatusUnauthorized {
		t.Errorf("share grant as a bearer token = %d, want 401", status)
	}
	if status, _ := e.call(t, strings.TrimPrefix(res.Path, "/_hutch_share?key="), http.MethodGet, "/v1/boxes", ""); status != http.StatusUnauthorized {
		t.Errorf("share key as a bearer token = %d, want 401", status)
	}

	// A made-up key, and a grant of box-a's share sent to box-b's path, open nothing.
	if status, _ := get(t, browser(t), e.preview.URL+"/_hutch_share?key=hs_00000000000000000000000000000000"); status != http.StatusUnauthorized {
		t.Errorf("made-up key = %d, want 401", status)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, e.preview.URL+base+"/box-b/3000/", nil)
	req.AddCookie(&http.Cookie{Name: shareCookieName, Value: grant})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("box-a's grant opened box-b")
	}

	// Listing shows when it was last used, never the key.
	status, list := e.call(t, e.admin, http.MethodGet, "/v1/boxes/box-a/shares", "")
	if status != http.StatusOK || strings.Contains(list, "hs_") || strings.Contains(list, "sg_") || strings.Contains(list, "hash") {
		t.Fatalf("list = %d %s", status, list)
	}
	var shares []api.PortShare
	_ = json.Unmarshal([]byte(list), &shares)
	if len(shares) != 1 || shares[0].ID != res.Share.ID || shares[0].Port != 3000 || shares[0].LastUsed == nil {
		t.Fatalf("shares = %+v", shares)
	}
}

// Revoking a share refuses its link and the grants it already made.
func TestShareRevokeEndsLinkAndGrants(t *testing.T) {
	e := newShareEnv(t, t.TempDir())
	res := e.share(t, "box-a", 3000, `{"expires_in":"1h"}`)
	other := e.share(t, "box-a", 4000, "")
	b := browser(t)
	path, otherPath := openShare(t, b, res.URL), openShare(t, b, other.URL)

	// Another box's path can't revoke it.
	if status, _ := e.call(t, e.admin, http.MethodDelete, "/v1/boxes/box-b/shares/"+res.Share.ID, ""); status != http.StatusNotFound {
		t.Fatalf("revoke through box-b = %d, want 404", status)
	}
	if status, body := e.call(t, e.admin, http.MethodDelete, "/v1/boxes/box-a/shares/"+res.Share.ID, ""); status != http.StatusOK {
		t.Fatalf("revoke = %d %s", status, body)
	}
	if status, body := get(t, b, e.preview.URL+path); status != http.StatusUnauthorized || strings.HasPrefix(body, "served") {
		t.Fatalf("grant after revoke = %d %q, want 401", status, body)
	}
	if status, _ := get(t, browser(t), res.URL); status != http.StatusUnauthorized {
		t.Fatalf("link after revoke = %d, want 401", status)
	}
	if status, _ := get(t, b, e.preview.URL+otherPath); status != http.StatusOK {
		t.Fatalf("the other share stopped working = %d", status)
	}
	if status, _ := e.call(t, e.admin, http.MethodDelete, "/v1/boxes/box-a/shares/"+res.Share.ID, ""); status != http.StatusNotFound {
		t.Fatalf("revoke twice = %d, want 404", status)
	}
	var n int
	_ = e.s.store.readDB.QueryRow(`SELECT count(*) FROM share_grants WHERE share_id = ?`, res.Share.ID).Scan(&n)
	if n != 0 {
		t.Fatalf("%d grants left after revoke", n)
	}
}

// An expired share's link and grants are refused, and it leaves the list.
func TestShareExpiry(t *testing.T) {
	e := newShareEnv(t, t.TempDir())
	for _, bad := range []string{`{"expires_in":"31d"}`, `{"expires_in":"-1h"}`, `{"expires_in":"soon"}`} {
		if status, _ := e.call(t, e.admin, http.MethodPost, "/v1/boxes/box-a/ports/3000/shares", bad); status != http.StatusBadRequest {
			t.Errorf("create with %s = %d, want 400", bad, status)
		}
	}
	if month := e.share(t, "box-a", 3000, `{"expires_in":"30d"}`); month.Share.Expires.Sub(month.Share.Created) != shareMaxTTL {
		t.Fatalf("30d share expires %v", month.Share.Expires)
	}

	res := e.share(t, "box-a", 3000, `{"expires_in":"1h"}`)
	b := browser(t)
	path := openShare(t, b, res.URL)
	// Move its expiry into the past, as the clock passing it would.
	if _, err := e.s.store.writeDB.Exec(`UPDATE port_shares SET expires = ? WHERE id = ?`, time.Now().UTC().Add(-time.Second), res.Share.ID); err != nil {
		t.Fatal(err)
	}
	if status, _ := get(t, b, e.preview.URL+path); status != http.StatusUnauthorized {
		t.Fatalf("grant after expiry = %d, want 401", status)
	}
	if status, _ := get(t, browser(t), res.URL); status != http.StatusUnauthorized {
		t.Fatalf("link after expiry = %d, want 401", status)
	}
	_, list := e.call(t, e.admin, http.MethodGet, "/v1/boxes/box-a/shares", "")
	if strings.Contains(list, res.Share.ID) {
		t.Fatalf("expired share still listed: %s", list)
	}
}

// A box with inbound locked can't be shared, and locking it refuses the
// shares and grants it already has.
func TestShareRefusedWhileInboundLocked(t *testing.T) {
	e := newShareEnv(t, t.TempDir())
	res := e.share(t, "box-a", 3000, "")
	b := browser(t)
	path := openShare(t, b, res.URL)
	if err := e.s.store.setBoxNetwork("box-a", keys.EgressOpen, nil, api.InboundLocked); err != nil {
		t.Fatal(err)
	}
	if status, body := e.call(t, e.admin, http.MethodPost, "/v1/boxes/box-a/ports/3000/shares", ""); status != http.StatusForbidden || !strings.Contains(body, "inbound_locked") {
		t.Fatalf("create while locked = %d %s, want 403 inbound_locked", status, body)
	}
	if _, err := e.s.createShare(api.ShareCreateParams{Box: "box-a", Port: 3000}, nil); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("share.create while locked: %v", err)
	}
	if status, body := get(t, b, e.preview.URL+path); status != http.StatusForbidden || strings.HasPrefix(body, "served") {
		t.Fatalf("grant while locked = %d %q, want 403", status, body)
	}
	if status, _ := get(t, browser(t), res.URL); status != http.StatusForbidden {
		t.Fatalf("link while locked = %d, want 403", status)
	}
}

// Shares and the grants they made survive hutchd restarting, and a request
// through one wakes an asleep box, even from a browser holding a console session.
func TestShareSurvivesRestartAndWakesBox(t *testing.T) {
	dir := t.TempDir()
	e := newShareEnv(t, dir)
	res := e.share(t, "box-a", 3000, "")
	b := browser(t)
	path := openShare(t, b, res.URL)
	e.api.Close()
	e.preview.Close()
	e.s.store.close()

	e2 := newShareEnv(t, dir)
	asleep, _ := e2.s.store.box("box-a")
	asleep.State = api.BoxAsleep
	if err := e2.s.store.putBox(asleep); err != nil {
		t.Fatal(err)
	}
	// The browser's cookie was set for the old listener's host and port; carry it over.
	old, _ := url.Parse(e.preview.URL)
	cookies := b.Jar.Cookies(&url.URL{Scheme: "http", Host: old.Host, Path: path})
	nu, _ := url.Parse(e2.preview.URL)
	b.Jar.SetCookies(&url.URL{Scheme: "http", Host: nu.Host, Path: path}, cookies)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, e2.preview.URL+path, nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "a-console-session"})
	resp, err := b.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "served "+strings.TrimSuffix(path, "/")+" /" {
		t.Fatalf("grant after restart = %d %q", resp.StatusCode, body)
	}
	if e2.wakes.Load() != 1 {
		t.Fatalf("wakes = %d, want 1", e2.wakes.Load())
	}
	// The link itself still works after the restart.
	link := e2.preview.URL + res.Path
	if status, _ := get(t, browser(t), link); status != http.StatusOK {
		t.Fatalf("link after restart = %d", status)
	}
}

// Removing a box removes its shares and their grants.
func TestShareRemovedWithBox(t *testing.T) {
	e := newShareEnv(t, t.TempDir())
	res := e.share(t, "box-a", 3000, "")
	if status, _ := get(t, browser(t), res.URL); status != http.StatusOK {
		t.Fatal("open")
	}
	if err := e.s.store.deleteBox("box-a", "removed"); err != nil {
		t.Fatal(err)
	}
	var shares, grants int
	_ = e.s.store.readDB.QueryRow(`SELECT count(*) FROM port_shares`).Scan(&shares)
	_ = e.s.store.readDB.QueryRow(`SELECT count(*) FROM share_grants`).Scan(&grants)
	if shares != 0 || grants != 0 {
		t.Fatalf("after removing the box: %d shares, %d grants", shares, grants)
	}
}

// Box and environment tokens reach only their own boxes' shares.
func TestShareTokenScoping(t *testing.T) {
	e := newShareEnv(t, t.TempDir())
	bShare := e.share(t, "box-b", 3000, "")
	alpha, err := e.s.createToken(api.TokenCreateParams{Name: "alpha", Scopes: []string{"boxes:read", "boxes:write"}, Environment: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	boxTok, err := e.s.createToken(api.TokenCreateParams{Name: "a-only", Scopes: []string{"boxes:read", "boxes:write"}, Boxes: []string{"box-a"}})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := e.s.createToken(api.TokenCreateParams{Name: "reader", Scopes: []string{"boxes:read"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{alpha.Secret, boxTok.Secret} {
		if status, body := e.call(t, tok, http.MethodPost, "/v1/boxes/box-a/ports/3000/shares", ""); status != http.StatusCreated {
			t.Errorf("scoped token sharing its box = %d %s", status, body)
		}
		if status, _ := e.call(t, tok, http.MethodPost, "/v1/boxes/box-b/ports/3000/shares", ""); status != http.StatusForbidden && status != http.StatusNotFound {
			t.Errorf("scoped token sharing another box = %d, want refused", status)
		}
		if status, _ := e.call(t, tok, http.MethodGet, "/v1/boxes/box-b/shares", ""); status != http.StatusForbidden && status != http.StatusNotFound {
			t.Errorf("scoped token listing another box's shares = %d, want refused", status)
		}
		if status, _ := e.call(t, tok, http.MethodDelete, "/v1/boxes/box-b/shares/"+bShare.Share.ID, ""); status != http.StatusForbidden && status != http.StatusNotFound {
			t.Errorf("scoped token revoking another box's share = %d, want refused", status)
		}
		// Its own box's path can't name another box's share either.
		if status, _ := e.call(t, tok, http.MethodDelete, "/v1/boxes/box-a/shares/"+bShare.Share.ID, ""); status != http.StatusNotFound {
			t.Errorf("revoking box-b's share through box-a = %d, want 404", status)
		}
	}
	if status, _ := e.call(t, reader.Secret, http.MethodPost, "/v1/boxes/box-a/ports/3000/shares", ""); status != http.StatusForbidden {
		t.Errorf("boxes:read token creating a share = %d, want 403", status)
	}
	if status, _ := e.call(t, reader.Secret, http.MethodGet, "/v1/boxes/box-a/shares", ""); status != http.StatusOK {
		t.Errorf("boxes:read token listing shares = %d, want 200", status)
	}
	if status, _ := get(t, browser(t), bShare.URL); status != http.StatusOK {
		t.Fatal("box-b's share stopped working")
	}
}

// One link opened again and again keeps only its newest grants.
func TestShareGrantsAreBounded(t *testing.T) {
	e := newShareEnv(t, t.TempDir())
	res := e.share(t, "box-a", 3000, "")
	hash := hashSecret(strings.TrimPrefix(res.Path, "/_hutch_share?key="))
	sh, err := e.s.store.shareByHash(hash, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < shareMaxGrants+5; i++ {
		if err := e.s.store.addShareGrant(sh.ID, hashSecret(randomHex(8)), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	_ = e.s.store.readDB.QueryRow(`SELECT count(*) FROM share_grants WHERE share_id = ?`, sh.ID).Scan(&n)
	if n != shareMaxGrants {
		t.Fatalf("%d grants kept, want %d", n, shareMaxGrants)
	}
}

// A share made over the CLI's connection links to the listener's own address, as
// the request names no host.
func TestShareOverTheCLIsConnection(t *testing.T) {
	e := newShareEnv(t, t.TempDir())
	var res api.ShareCreateResult
	r := httptest.NewRequest(http.MethodPost, "http://localhost/v1/boxes/box-a/ports/3000/shares", strings.NewReader(`{"expires_in":"7d"}`))
	w := httptest.NewRecorder()
	e.s.HTTPHandler().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), cliCaller{}, &api.APIToken{Scopes: []string{"admin"}})))
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.URL != "http://"+e.preview.Listener.Addr().String()+res.Path || res.Share.Expires.Sub(res.Share.Created) != 7*24*time.Hour {
		t.Fatalf("share = %d %s", w.Code, w.Body)
	}
}
