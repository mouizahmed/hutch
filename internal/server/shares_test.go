package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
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
		http.SetCookie(w, &http.Cookie{Name: shareCookiePrefix + "box-a_3000_", Value: "evil", Path: "/"})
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

// openShare opens a share link and returns the origin it led to.
func openShare(t *testing.T, c *http.Client, link string) string {
	t.Helper()
	resp, err := c.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || string(body) != "served  /" || resp.Request.URL.RequestURI() != "/" {
		t.Fatalf("open %s = %d %q at %s", link, resp.StatusCode, body, resp.Request.URL)
	}
	return strings.TrimSuffix(resp.Request.URL.String(), "/")
}

func newShareRig(t *testing.T) *previewRig {
	t.Helper()
	lo, hi := freePorts(t, 6)
	return newPreviewRig(t, t.TempDir(), lo, hi)
}

func shareGrant(t *testing.T, b *http.Client, origin string, sh api.PortShare) *http.Cookie {
	t.Helper()
	name := shareCookie(&http.Request{}, boxPort{sh.Box, sh.Port}) + sh.ID
	return &http.Cookie{Name: name, Value: cookieValue(t, b, origin, "/", name)}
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

// A share link opens its box port in a browser with no console session, at the
// root, and that browser gets nothing else: no other port or box, no /v1, no console.
func TestShareLinkOpensOnlyItsBoxPort(t *testing.T) {
	e := newShareRig(t)
	res := e.share(t, "box-a", 3000, "")
	want := fmt.Sprintf("http://127.0.0.1:%d", res.Share.MachinePort)
	if !strings.HasPrefix(res.URL, want+"/_hutch_share?key=hs_") || res.URL != want+res.Path || res.Share.MachinePort < e.lo || res.Share.MachinePort > e.hi {
		t.Fatalf("share = %+v, want its URL at %s", res, want)
	}
	if got := res.Share.Expires.Sub(res.Share.Created); got != shareDefaultTTL {
		t.Fatalf("default expiry = %v, want %v", got, shareDefaultTTL)
	}

	b := browser(t)
	origin := openShare(t, b, res.URL)
	if status, body := get(t, b, origin+"/src/main.js"); status != http.StatusOK || body != "served  /src/main.js" {
		t.Fatalf("a file at the app's root = %d %q", status, body)
	}
	u, _ := url.Parse(origin)
	if c := b.Jar.Cookies(u); len(c) != 1 {
		t.Fatalf("cookies = %v, want the grant and none of the box's", c)
	}
	grant := shareGrant(t, b, origin, res.Share)
	if !strings.HasPrefix(grant.Value, "sg_") {
		t.Fatalf("share cookie = %q", grant.Value)
	}

	// Other addresses take it under no name.
	for _, at := range []boxPort{{"box-a", 3001}, {"box-b", 3000}} {
		other := e.link(t, e.admin, at.box, at.port, lead)
		addr := fmt.Sprintf("http://127.0.0.1:%d/", portOf(t, other.PreviewOrigin))
		for _, name := range []string{grant.Name, shareCookie(&http.Request{}, at) + res.Share.ID, fmt.Sprintf("%s%s_%d", previewCookiePrefix, at.box, at.port)} {
			jar := browser(t)
			to, _ := url.Parse(addr)
			jar.Jar.SetCookies(to, []*http.Cookie{{Name: name, Value: grant.Value}})
			expectStatus(t, jar, addr, http.StatusUnauthorized)
		}
	}
	for _, p := range []string{"/", "/v1/boxes", "/box-a/3000/", "/_hutch_preview"} {
		expectStatus(t, b, e.preview.URL+p, http.StatusUnauthorized)
	}
	// /v1 and the console take no share cookie as a session, even sent there by hand.
	for _, p := range []string{"/v1/boxes", "/v1/boxes/box-a", "/v1/boxes/box-a/ports/3000/", "/v1/session"} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, e.api.URL+p, nil)
		req.AddCookie(grant)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: grant.Value})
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
	key := strings.TrimPrefix(res.Path, "/_hutch_share?key=")
	for _, secret := range []string{grant.Value, key} {
		if status, _ := e.call(t, secret, http.MethodGet, "/v1/boxes", ""); status != http.StatusUnauthorized {
			t.Errorf("%.3s as a bearer token = %d, want 401", secret, status)
		}
	}
	// The database has their hashes alone.
	var keyHash, grantHash string
	if err := e.s.store.readDB.QueryRow(`SELECT s.hash, g.hash FROM port_shares s JOIN share_grants g ON g.share_id = s.id`).Scan(&keyHash, &grantHash); err != nil ||
		keyHash != hashSecret(key) || grantHash != hashSecret(grant.Value) {
		t.Errorf("stored %q and %q (%v)", keyHash, grantHash, err)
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
	e := newShareRig(t)
	res := e.share(t, "box-a", 3000, `{"expires_in":"1h"}`)
	other := e.share(t, "box-a", 4000, "")
	b := browser(t)
	origin, otherOrigin := openShare(t, b, res.URL), openShare(t, b, other.URL)

	// Another box's path can't revoke it.
	if status, _ := e.call(t, e.admin, http.MethodDelete, "/v1/boxes/box-b/shares/"+res.Share.ID, ""); status != http.StatusNotFound {
		t.Fatalf("revoke through box-b = %d, want 404", status)
	}
	if status, body := e.call(t, e.admin, http.MethodDelete, "/v1/boxes/box-a/shares/"+res.Share.ID, ""); status != http.StatusOK {
		t.Fatalf("revoke = %d %s", status, body)
	}
	if status, body := get(t, b, origin+"/"); status != http.StatusUnauthorized || strings.HasPrefix(body, "served") {
		t.Fatalf("grant after revoke = %d %q, want 401", status, body)
	}
	if status, _ := get(t, browser(t), res.URL); status != http.StatusUnauthorized {
		t.Fatalf("link after revoke = %d, want 401", status)
	}
	if status, _ := get(t, b, otherOrigin+"/"); status != http.StatusOK {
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
	e := newShareRig(t)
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
	origin := openShare(t, b, res.URL)
	grant := shareGrant(t, b, origin, res.Share)
	open, err := socket(t, origin, "/ws", grant.Name+"="+grant.Value)
	if err != nil {
		t.Fatal(err)
	}
	// Move its expiry into the past, as the clock passing it would.
	if _, err := e.s.store.writeDB.Exec(`UPDATE port_shares SET expires = ? WHERE id = ?`, time.Now().UTC().Add(-time.Second), res.Share.ID); err != nil {
		t.Fatal(err)
	}
	if status, _ := get(t, b, origin+"/"); status != http.StatusUnauthorized {
		t.Fatalf("grant after expiry = %d, want 401", status)
	}
	open.ended(t, "an expired share's WebSocket")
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
	e := newShareRig(t)
	res := e.share(t, "box-a", 3000, "")
	b := browser(t)
	origin := openShare(t, b, res.URL)
	if err := e.s.store.setBoxNetwork("box-a", keys.EgressOpen, nil, api.InboundLocked); err != nil {
		t.Fatal(err)
	}
	if status, body := e.call(t, e.admin, http.MethodPost, "/v1/boxes/box-a/ports/3000/shares", ""); status != http.StatusForbidden || !strings.Contains(body, "inbound_locked") {
		t.Fatalf("create while locked = %d %s, want 403 inbound_locked", status, body)
	}
	if _, err := e.s.createShare(api.ShareCreateParams{Box: "box-a", Port: 3000}, nil); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("share.create while locked: %v", err)
	}
	if status, body := get(t, b, origin+"/"); status != http.StatusForbidden || strings.HasPrefix(body, "served") {
		t.Fatalf("grant while locked = %d %q, want 403", status, body)
	}
	if status, _ := get(t, browser(t), res.URL); status != http.StatusForbidden {
		t.Fatalf("link while locked = %d, want 403", status)
	}
}

// A share keeps its address, link and grants as hutchd restarts and as the lead
// moves with its database, whatever api.preview_ports says by then, and a request
// through it wakes an asleep box.
func TestShareKeepsItsAddress(t *testing.T) {
	lo, hi := freePorts(t, 4)
	dir := t.TempDir()
	e := newPreviewRig(t, dir, lo, hi)
	e.share(t, "box-b", 3000, "")
	res := e.share(t, "box-a", 3000, "")
	b := browser(t)
	origin := openShare(t, b, res.URL)
	e.closePorts()
	e.api.Close()
	e.preview.Close()
	e.s.store.close()
	moved := t.TempDir()
	if err := os.CopyFS(moved, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}

	e = newPreviewRig(t, moved, lo, lo)
	if failed := e.s.restoreBoxPorts(nil); len(failed) != 0 {
		t.Fatal(failed)
	}
	asleep, _ := e.s.store.box("box-a")
	asleep.State = api.BoxAsleep
	if err := e.s.store.putBox(asleep); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, b, origin+"/", http.StatusOK)
	if e.wakes.Load() != 1 {
		t.Fatalf("wakes = %d, want 1", e.wakes.Load())
	}
	openShare(t, browser(t), res.URL)
	if again := e.share(t, "box-a", 3000, ""); again.Share.MachinePort != res.Share.MachinePort {
		t.Fatalf("shared again at %d, was %d", again.Share.MachinePort, res.Share.MachinePort)
	}
	if got := e.link(t, e.admin, "box-a", 3000, lead); portOf(t, got.PreviewOrigin) != res.Share.MachinePort || got.Note != "" {
		t.Fatalf("a preview link moved the share: %+v", got)
	}
}

// A share whose port something else has says so wherever its owner looks, isn't
// moved, and opens by itself once the port is free.
func TestShareWithItsPortTaken(t *testing.T) {
	e := newShareRig(t)
	res := e.share(t, "box-a", 3000, "")
	port := strconv.Itoa(res.Share.MachinePort)
	e.s.previewMu.Lock()
	_ = e.s.boxPorts[res.Share.MachinePort].Close()
	delete(e.s.boxPorts, res.Share.MachinePort)
	taken, err := net.Listen("tcp", "127.0.0.1:"+port)
	e.s.previewMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	shares, err := e.s.listShares("box-a")
	if err != nil || len(shares) != 1 || !strings.Contains(shares[0].Problem, "port "+port+" can't be listened on") {
		t.Errorf("list = %+v, %v", shares, err)
	}
	if code, body := e.linkStatus(t, e.admin, "box-a", 3000, lead); code != http.StatusServiceUnavailable || !strings.Contains(body, "shared on port "+port) {
		t.Errorf("a preview link = %d %s", code, body)
	}
	if code, body := e.call(t, e.admin, http.MethodPost, "/v1/boxes/box-a/ports/3000/shares", ""); code != http.StatusServiceUnavailable || !strings.Contains(body, "shared on port "+port) {
		t.Errorf("another share = %d %s", code, body)
	}
	doc, err := e.s.doctor(t.Context(), "")
	if said, _ := json.Marshal(doc); err != nil || !strings.Contains(string(said), "its share links stay on it") {
		t.Errorf("doctor = %s, %v", said, err)
	}
	taken.Close()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if c, err := net.Dial("tcp", "127.0.0.1:"+port); err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the port wasn't opened again")
		}
	}
	openShare(t, browser(t), res.URL)
	if shares, err := e.s.listShares("box-a"); err != nil || shares[0].Problem != "" {
		t.Errorf("list after = %+v, %v", shares, err)
	}
}

// A valid key at another address says which port its app is at. Anything else
// gets one answer, which says nothing.
func TestShareLinkAtTheWrongAddress(t *testing.T) {
	e := newShareRig(t)
	res := e.share(t, "box-a", 3000, "")
	other := e.share(t, "box-b", 3000, "")
	port := strconv.Itoa(res.Share.MachinePort)
	if !strings.Contains(res.Note, "proxy at port "+port) {
		t.Errorf("a share on loopback has the note %q", res.Note)
	}
	_, shared, _ := net.SplitHostPort(e.preview.Listener.Addr().String())
	const made = "/_hutch_share?key=hs_00000000000000000000000000000000"
	for _, at := range []string{e.preview.URL, strings.TrimSuffix(other.URL, other.Path), "http://3000.box-b.localhost:" + shared} {
		b := tabs(t)
		if code, body := get(t, b, at+res.Path); code != http.StatusNotFound || !strings.Contains(body, "at port "+port) || strings.Contains(body, "box-a") {
			t.Errorf("a valid key at %s = %d %q", at, code, body)
		}
		if u, _ := url.Parse(at); len(b.Jar.Cookies(u)) != 0 {
			t.Errorf("a grant was given at %s", at)
		}
	}
	for _, at := range []string{e.preview.URL, strings.TrimSuffix(res.URL, res.Path), "http://3000.box-a.localhost:" + shared, "http://3000.no-such-box.localhost:" + shared} {
		if code, body := get(t, tabs(t), at+made); code != http.StatusUnauthorized || strings.TrimSpace(body) != errShareEnded.Error() {
			t.Errorf("a made-up key at %s = %d %q", at, code, body)
		}
	}
}

// With a preview of it open as well, the owner's open tab doesn't wake the box.
func TestSharedPreviewLeavesTheBoxAsleep(t *testing.T) {
	e := newShareRig(t)
	b := tabs(t)
	res := e.share(t, "box-a", 3000, "")
	shared := openShare(t, b, res.URL)
	link := e.link(t, e.admin, "box-a", 3000, lead)
	expectStatus(t, b, strings.Replace(link.URL, lead, "127.0.0.1", 1), http.StatusOK)
	box, _ := e.s.store.box("box-a")
	box.State = api.BoxAsleep
	if err := e.s.store.putBox(box); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, b, shared+"/", http.StatusConflict)
	if e.wakes.Load() != 0 {
		t.Errorf("the tab woke the box")
	}
}

// Removing a box removes its shares and their grants.
func TestShareRemovedWithBox(t *testing.T) {
	e := newShareRig(t)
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
	e := newShareRig(t)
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
	e := newShareRig(t)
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

// A share made over the CLI's connection links to the preview listener's own host,
// as the request names none.
func TestShareOverTheCLIsConnection(t *testing.T) {
	e := newShareRig(t)
	var res api.ShareCreateResult
	r := httptest.NewRequest(http.MethodPost, "http://localhost/v1/boxes/box-a/ports/3000/shares", strings.NewReader(`{"expires_in":"7d"}`))
	w := httptest.NewRecorder()
	e.s.HTTPHandler().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), cliCaller{}, &api.APIToken{Scopes: []string{"admin"}})))
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.URL != fmt.Sprintf("http://127.0.0.1:%d%s", res.Share.MachinePort, res.Path) || res.Note == "" || res.Share.Expires.Sub(res.Share.Created) != 7*24*time.Hour {
		t.Fatalf("share = %d %s", w.Code, w.Body)
	}
}
