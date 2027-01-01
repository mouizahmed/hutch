package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"tailscale.com/client/tailscale/apitype"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/ws"
)

// lead is how a caller that isn't on a loopback address names this machine.
const lead = "10.9.8.7"

type previewRig struct {
	*shareEnv
	lo, hi int
	stop   context.CancelFunc
}

// freePorts finds n ports in a row that nothing listens on.
func freePorts(t *testing.T, n int) (lo, hi int) {
	t.Helper()
next:
	for range 100 {
		lo = 20000 + rand.IntN(10000)
		for p := lo; p < lo+n; p++ {
			ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
			if err != nil {
				continue next
			}
			_ = ln.Close()
		}
		return lo, lo + n - 1
	}
	t.Fatal("no free ports")
	return 0, 0
}

func setMachine(t *testing.T, s *Server, content string) {
	t.Helper()
	cur, err := s.store.config("machine")
	if err != nil {
		t.Fatal(err)
	}
	_, conflict, err := s.configPut(t.Context(), api.ConfigPutParams{Name: "machine", BaseVersion: cur.Version, Content: content})
	if err != nil || conflict {
		t.Fatalf("put %q: conflict %v, %v", content, conflict, err)
	}
}

func newPreviewRig(t *testing.T, dir string, lo, hi int) *previewRig {
	t.Helper()
	e := newShareEnv(t, dir)
	ctx, stop := context.WithCancel(context.Background())
	e.s.life.Store(&ctx)
	e.s.accessEvery = 20 * time.Millisecond
	setMachine(t, e.s, fmt.Sprintf("api.preview_ports = \"%d-%d\"\n", lo, hi))
	r := &previewRig{shareEnv: e, lo: lo, hi: hi, stop: stop}
	t.Cleanup(r.closePorts)
	return r
}

// closePorts is what hutchd stopping does to the boxes' ports.
func (r *previewRig) closePorts() {
	r.stop()
	r.s.previewMu.Lock()
	defer r.s.previewMu.Unlock()
	for _, hs := range r.s.boxPorts {
		_ = hs.Close()
	}
	clear(r.s.boxPorts)
}

// link asks for a preview link as a caller that reached the API at host.
func (r *previewRig) link(t *testing.T, token, box string, port int, host string) previewLinkHTTPResponse {
	t.Helper()
	code, body := r.linkStatus(t, token, box, port, host)
	var res previewLinkHTTPResponse
	if err := json.Unmarshal([]byte(body), &res); err != nil || code != http.StatusOK {
		t.Fatalf("link %s:%d = %d %s", box, port, code, body)
	}
	return res
}

func (r *previewRig) linkStatus(t *testing.T, token, box string, port int, host string) (int, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/v1/boxes/%s/ports/%d/link", r.api.URL, box, port), nil)
	req.Host = net.JoinHostPort(host, "7420")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// tabs is a browser that resolves every name to this machine.
func tabs(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	var d net.Dialer
	return &http.Client{Jar: jar, Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, port, _ := net.SplitHostPort(addr)
		return d.DialContext(ctx, network, "127.0.0.1:"+port)
	}}}
}

// open follows a preview link and returns the preview's origin.
func (r *previewRig) open(t *testing.T, b *http.Client, token, box string, port int, host string) string {
	t.Helper()
	res := r.link(t, token, box, port, host)
	if code, body := get(t, b, res.URL); code != http.StatusOK || body != "served  /" {
		t.Fatalf("open %s:%d = %d %q", box, port, code, body)
	}
	return res.PreviewOrigin
}

func expectStatus(t *testing.T, b *http.Client, u string, want int) {
	t.Helper()
	if code, body := get(t, b, u); code != want || code != http.StatusOK && strings.HasPrefix(body, "served") {
		t.Errorf("GET %s = %d %q, want %d", u, code, body, want)
	}
}

func cookieValue(t *testing.T, b *http.Client, origin, path, name string) string {
	t.Helper()
	u, _ := url.Parse(origin + path)
	for _, c := range b.Jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	t.Fatalf("no cookie %s at %s%s: %v", name, origin, path, b.Jar.Cookies(u))
	return ""
}

func portOf(t *testing.T, origin string) int {
	t.Helper()
	u, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(u.Port())
	return p
}

// Each box port has an address of its own, which serves only it, at the root, and
// takes only its grant; all of them work in one browser at once.
func TestPreviewPortPerBoxPort(t *testing.T) {
	lo, hi := freePorts(t, 6)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	b := tabs(t)
	a := r.open(t, b, r.admin, "box-a", 3000, lead)
	a4 := r.open(t, b, r.admin, "box-a", 4000, lead)
	bb := r.open(t, b, r.admin, "box-b", 3000, lead)
	if a == a4 || a == bb || a4 == bb || !strings.HasPrefix(a, "http://"+lead+":") || portOf(t, a) < lo || portOf(t, a) > hi {
		t.Fatalf("origins %s, %s and %s, want one each in %d-%d", a, a4, bb, lo, hi)
	}
	if again := r.open(t, b, r.admin, "box-a", 3000, lead); again != a {
		t.Fatalf("box-a's port 3000 is on %s and %s", a, again)
	}
	for _, u := range []string{a, a4, bb} {
		expectStatus(t, b, u+"/src/main.js", http.StatusOK)
	}
	// The shared listener has no preview under a plain address.
	_, shared, _ := net.SplitHostPort(r.s.previewListen)
	expectStatus(t, b, "http://"+lead+":"+shared+"/", http.StatusUnauthorized)

	// Another address's grant opens nothing, as it is or under the right name.
	for from, name := range map[string]string{a4: "box-a_4000", bb: "box-b_3000"} {
		grant := cookieValue(t, b, from, "/", previewCookiePrefix+name)
		for _, as := range []string{name, "box-a_3000"} {
			other := tabs(t)
			u, _ := url.Parse(a)
			other.Jar.SetCookies(u, []*http.Cookie{{Name: previewCookiePrefix + as, Value: grant}})
			expectStatus(t, other, a+"/", http.StatusUnauthorized)
		}
		// A code is for its own address.
		res := r.link(t, r.admin, "box-a", 3000, lead)
		expectStatus(t, tabs(t), strings.Replace(res.URL, a, from, 1), http.StatusUnauthorized)
	}
}

// Through a tunnel a box port has a name of its own on the one preview port.
func TestPreviewNamesOnLoopback(t *testing.T) {
	lo, hi := freePorts(t, 2)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	b := tabs(t)
	_, shared, _ := net.SplitHostPort(r.s.previewListen)
	a := r.open(t, b, r.admin, "box-a", 3000, "localhost")
	a4 := r.open(t, b, r.admin, "box-a", 4000, "localhost")
	bb := r.open(t, b, r.admin, "box-b", 3000, "127.0.0.1")
	if a != "http://3000.box-a.localhost:"+shared || a4 != "http://4000.box-a.localhost:"+shared || bb != "http://3000.box-b.localhost:"+shared {
		t.Fatalf("origins %s, %s and %s", a, a4, bb)
	}
	for _, u := range []string{a, a4, bb} {
		expectStatus(t, b, u+"/src/main.js", http.StatusOK)
	}
	cookie := &http.Cookie{Name: previewCookiePrefix + "box-a_3000", Value: cookieValue(t, b, a, "/", previewCookiePrefix+"box-a_3000")}
	for _, host := range []string{"4000.box-a.localhost", "3000.box-b.localhost", "box-a.localhost", "3000.localhost", "03000.box-a.localhost", "x.3000.box-a.localhost", "127.0.0.1"} {
		other := tabs(t)
		u, _ := url.Parse("http://" + host + ":" + shared + "/")
		other.Jar.SetCookies(u, []*http.Cookie{cookie})
		expectStatus(t, other, u.String(), http.StatusUnauthorized)
	}
	if n := len(r.s.boxPorts); n != 0 {
		t.Errorf("%d box ports opened for names", n)
	}
	for box, want := range map[string]string{"a-": "80.a_.localhost", "xn--a": "80.xn__a.localhost", "xn--": "80.xn__.localhost", "a--b": "80.a--b.localhost"} {
		at := boxPort{box, 80}
		name := previewName(at)
		got, ok, err := r.s.previewAt(&http.Request{Host: name}, 0)
		if name != want || got != at || !ok || err != nil {
			t.Errorf("%q has the name %q, which is %+v, %v, %v", box, name, got, ok, err)
		}
	}
}

// An app gets its paths as the browser sent them, and its own WebSocket at any.
func TestPreviewPathsAreTheApps(t *testing.T) {
	lo, hi := freePorts(t, 1)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	b := tabs(t)
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res := r.link(t, r.admin, "box-a", 3000, lead)
	expectStatus(t, b, res.URL, http.StatusFound)
	for _, path := range []string{"/", "/a//b", "//a", "/a/../b", "/@scope%2Fpkg", "/_s/a/box-b/3000/", "/_hutch_share", "/_hutch_waker"} {
		u, _ := url.Parse(res.PreviewOrigin)
		u.Path, _ = url.PathUnescape(path)
		u.RawPath = path
		resp, err := b.Do(&http.Request{Method: http.MethodGet, URL: u, Header: http.Header{}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("X-Seen-URI"); resp.StatusCode != http.StatusOK || got != path {
			t.Errorf("%s = %d, and the app got %q", path, resp.StatusCode, got)
		}
	}
}

// A box keeps its port across a restart and another box's removal, the port of
// a removed box closes and isn't the next one given out, and a box whose port
// is taken is told as it moves.
func TestPreviewPortKept(t *testing.T) {
	dir := t.TempDir()
	lo, hi := freePorts(t, 4)
	r := newPreviewRig(t, dir, lo, hi)
	b := tabs(t)
	a := r.open(t, b, r.admin, "box-a", 3000, lead)
	bb := r.open(t, b, r.admin, "box-b", 3000, lead)
	if err := r.s.store.deleteBox("box-b", "removed"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(portOf(t, bb)))
		if err != nil {
			break
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatal("a removed box's port is still open")
		}
		time.Sleep(10 * time.Millisecond)
	}
	expectStatus(t, b, a+"/", http.StatusOK)

	r.closePorts()
	r.api.Close()
	r.preview.Close()
	r.s.store.close()
	// newShareEnv makes box-b again, a new box with box-a's neighbour free.
	r = newPreviewRig(t, dir, lo, hi)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = r.s.listenPreview(ctx, "127.0.0.1:0") }()
	for range 500 {
		var c net.Conn
		var err error
		if c, err = net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(portOf(t, a))); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	expectStatus(t, b, a+"/", http.StatusOK)
	next := r.link(t, r.admin, "box-b", 3000, lead)
	if portOf(t, next.PreviewOrigin) == portOf(t, bb) || next.Note != "" {
		t.Fatalf("the new box-b got %s (%q); the removed one had %s", next.PreviewOrigin, next.Note, bb)
	}
	if got := r.link(t, r.admin, "box-a", 3000, lead); got.PreviewOrigin != a || got.Note != "" {
		t.Fatalf("box-a moved from %s: %+v", a, got)
	}

	r.closePorts()
	taken, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(portOf(t, a)))
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	if failed := r.s.restoreBoxPorts(nil); failed[boxPort{"box-a", 3000}] == nil {
		t.Fatalf("restore with box-a's port taken: %v", failed)
	}
	moved := r.link(t, r.admin, "box-a", 3000, lead)
	if moved.PreviewOrigin == a || !strings.Contains(moved.Note, strconv.Itoa(portOf(t, a))) {
		t.Fatalf("box-a with its port taken: %+v", moved)
	}
}

func TestPreviewNoPortFree(t *testing.T) {
	lo, hi := freePorts(t, 1)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	r.link(t, r.admin, "box-a", 3000, lead)
	if code, body := r.linkStatus(t, r.admin, "box-b", 3000, lead); code == http.StatusOK || !strings.Contains(body, "api.preview_ports") {
		t.Fatalf("link with no port free = %d %s", code, body)
	}
}

// socket opens a WebSocket to a box port with the cookie a browser holds, and
// checks it echoes.
func socket(t *testing.T, origin, path, cookie string, hdr ...string) (stream, error) {
	t.Helper()
	h := http.Header{"Cookie": {cookie}}
	for i := 0; i+1 < len(hdr); i += 2 {
		h.Set(hdr[i], hdr[i+1])
	}
	u, _ := url.Parse(origin)
	c, err := ws.Dial(t.Context(), "ws://127.0.0.1:"+u.Port()+path, h)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = c.Close() })
	in := make(stream, 8)
	go func() {
		defer close(in)
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			in <- string(data)
		}
	}()
	if err := c.WriteText([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	expect(t, in, "echo:hi")
	return in, nil
}

// A grant, and what it holds open, ends with the sign-in that made it, with its
// box, and when the box's inbound is locked.
func TestPreviewGrantEnds(t *testing.T) {
	lo, hi := freePorts(t, 4)
	for name, end := range map[string]func(t *testing.T, r *previewRig, tokenID string){
		"token revoked": func(t *testing.T, r *previewRig, id string) {
			if err := r.s.store.deleteAPIToken(id); err != nil {
				t.Fatal(err)
			}
		},
		"token expired": func(t *testing.T, r *previewRig, id string) {
			if _, err := r.s.store.writeDB.Exec(`UPDATE api_tokens SET expires = ? WHERE id = ?`, time.Now().UTC().Add(-time.Second), id); err != nil {
				t.Fatal(err)
			}
		},
		"box removed": func(t *testing.T, r *previewRig, _ string) {
			if err := r.s.store.deleteBox("box-a", "removed"); err != nil {
				t.Fatal(err)
			}
		},
		"inbound locked": func(t *testing.T, r *previewRig, _ string) {
			if err := r.s.store.setBoxNetwork("box-a", keys.EgressOpen, nil, api.InboundLocked); err != nil {
				t.Fatal(err)
			}
			// Unlocking doesn't bring the grant back.
			if err := r.s.store.setBoxNetwork("box-a", keys.EgressOpen, nil, api.InboundProxy); err != nil {
				t.Fatal(err)
			}
		},
		"grant expired": func(t *testing.T, r *previewRig, _ string) {
			if _, err := r.s.store.writeDB.Exec(`UPDATE preview_grants SET expires = ?`, time.Now().UTC().Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPreviewRig(t, t.TempDir(), lo, hi)
			tok, err := r.s.createToken(api.TokenCreateParams{Name: "tabs", Scopes: []string{"boxes:write"}})
			if err != nil {
				t.Fatal(err)
			}
			b := tabs(t)
			a := r.open(t, b, tok.Secret, "box-a", 3000, lead)
			cookie := previewCookiePrefix + "box-a_3000"
			open, err := socket(t, a, "/ws", cookie+"="+cookieValue(t, b, a, "/", cookie))
			if err != nil {
				t.Fatal(err)
			}
			end(t, r, tok.Token.ID)
			open.ended(t, "the preview's WebSocket")
			// A removed box's port closes, so there may be nothing to answer.
			if resp, err := b.Get(a + "/"); err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					t.Error("a new request still gets the box")
				}
			}
		})
	}
}

// A grant made by a Tailscale sign-in ends when api.tailscale_allow no longer
// lets it in.
func TestPreviewGrantEndsWithTailscaleAccess(t *testing.T) {
	lo, hi := freePorts(t, 2)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	config := func(allow string) {
		setMachine(t, r.s, fmt.Sprintf("api.preview_ports = \"%d-%d\"\napi.tailscale_allow = %s\n", lo, hi, allow))
	}
	fw := &fakeWhoIs{peers: map[string]*apitype.WhoIsResponse{"100.64.0.1": tsPeer("laptop", "alice@example.com")}}
	r.s.whoIsFn = fw.whoIs
	r.s.ownAddrsFn = func(context.Context, bool) ([]netip.Addr, error) { return nil, nil }
	config(`["alice@example.com"]`)

	req := httptest.NewRequest(http.MethodGet, "http://"+lead+":7420/v1/boxes/box-a/ports/3000/link", nil)
	req.RemoteAddr = "100.64.0.1:40000"
	req.Header.Set(scriptHeader, "1")
	w := httptest.NewRecorder()
	r.s.HTTPHandler().ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), viaTailnetKey{}, true)))
	var res previewLinkHTTPResponse
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || w.Code != http.StatusOK {
		t.Fatalf("link = %d %s", w.Code, w.Body)
	}
	b := tabs(t)
	if code, body := get(t, b, res.URL); code != http.StatusOK {
		t.Fatalf("open = %d %s", code, body)
	}
	cookie := previewCookiePrefix + "box-a_3000"
	open, err := socket(t, res.PreviewOrigin, "/ws", cookie+"="+cookieValue(t, b, res.PreviewOrigin, "/", cookie))
	if err != nil {
		t.Fatal(err)
	}
	config(`["bob@example.com"]`)
	open.ended(t, "the preview's WebSocket")
	expectStatus(t, b, res.PreviewOrigin+"/", http.StatusUnauthorized)
}

// What another page sends is refused, and a preview goes only where its link
// was made for.
func TestPreviewRefusesOtherPages(t *testing.T) {
	lo, hi := freePorts(t, 2)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	b := tabs(t)
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res := r.link(t, r.admin, "box-a", 3000, lead)
	resp, err := b.Get(res.URL + `&next=/\evil.example`)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/" ||
		resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("exchange = %d %v", resp.StatusCode, resp.Header)
	}
	a := res.PreviewOrigin
	name := previewCookiePrefix + "box-a_3000"
	cookie := name + "=" + cookieValue(t, b, a, "/", name)
	do := func(hdr, value string) *http.Response {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, a+"/", nil)
		req.Header.Set(hdr, value)
		resp, err := b.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if got := do("Origin", a); got.StatusCode != http.StatusOK || got.Header.Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Errorf("own origin = %d %v", got.StatusCode, got.Header)
	}
	for _, origin := range []string{"http://" + lead + ":1", "https://" + strings.TrimPrefix(a, "http://"), "null"} {
		if got := do("Origin", origin); got.StatusCode != http.StatusForbidden {
			t.Errorf("Origin %s = %d, want 403", origin, got.StatusCode)
		}
	}
	if got := do("Service-Worker", "script"); got.StatusCode != http.StatusForbidden {
		t.Errorf("a service worker's script = %d, want 403", got.StatusCode)
	}
	if _, err := socket(t, a, "/ws", cookie, "Origin", "http://"+lead+":1"); err == nil {
		t.Error("another page's WebSocket was let in")
	}
}

// The tailnet node's preview ports answer HTTP and HTTPS, and a grant made over
// HTTPS has a cookie of its own that plain HTTP doesn't take.
func TestPreviewHTTPAndTLSOnOnePort(t *testing.T) {
	lo, hi := freePorts(t, 2)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	first := r.link(t, r.admin, "box-a", 3000, lead)
	cert := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(cert.Close)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := portOf(t, first.PreviewOrigin)
	hs := &http.Server{Handler: r.s.boxPortHandler(port)}
	go func() { _ = hs.Serve(serveTLSToo(ln, &tls.Config{Certificates: cert.TLS.Certificates})) }()
	t.Cleanup(func() { _ = hs.Close() })

	// A connection that sends nothing holds nobody else up.
	idle, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()

	b := tabs(t)
	b.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	plain := tabs(t)
	code, _ := url.Parse(first.URL)
	at := func(scheme string) string { return scheme + "://" + ln.Addr().String() }
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := b.Get(at("https") + code.RequestURI())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if c := resp.Cookies(); len(c) != 1 || c[0].Name != "__Host-"+previewCookiePrefix+"box-a_3000" || !c[0].Secure {
		t.Fatalf("cookies over HTTPS: %v", c)
	}
	expectStatus(t, b, at("https")+"/", http.StatusOK)
	expectStatus(t, plain, at("http")+"/", http.StatusUnauthorized)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, at("http")+"/", nil)
	req.AddCookie(resp.Cookies()[0])
	got, err := plain.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got.Body.Close()
	if got.StatusCode != http.StatusUnauthorized {
		t.Errorf("an HTTPS grant over HTTP = %d", got.StatusCode)
	}
}

// Shares have one origin, so nothing but the path keeps one box's page from
// another's; revoking a share or locking inbound ends what it holds open.
func TestSharesOfTwoBoxesInOneBrowser(t *testing.T) {
	lo, hi := freePorts(t, 1)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	origin := r.preview.URL
	b := browser(t)
	connect := func(path string) stream {
		t.Helper()
		in, err := socket(t, origin, path+"ws", shareCookieName+"="+cookieValue(t, b, origin, path, shareCookieName))
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	sa, sb := r.share(t, "box-a", 3000, ""), r.share(t, "box-b", 3000, "")
	a, bb := openShare(t, b, sa.URL), openShare(t, b, sb.URL)
	expectStatus(t, b, origin+a, http.StatusOK)
	expectStatus(t, b, origin+bb, http.StatusOK)

	// What box-a's page can ask for, knowing its own path and box-b's name.
	key := strings.TrimSuffix(a, "/box-a/3000/")
	for _, p := range []string{key + "/box-b/3000/", "/_s/" + strings.Repeat("0", 32) + "/box-b/3000/", "/box-b/3000/"} {
		expectStatus(t, b, origin+p, http.StatusUnauthorized)
	}
	expectStatus(t, tabs(t), origin+bb, http.StatusUnauthorized)
	// A preview's name serves no share.
	_, port, _ := net.SplitHostPort(r.s.previewListen)
	expectStatus(t, tabs(t), strings.Replace(sa.URL, origin, "http://3000.box-a.localhost:"+port, 1), http.StatusUnauthorized)

	openA, openB := connect(a), connect(bb)
	if code, body := r.call(t, r.admin, http.MethodDelete, "/v1/boxes/box-b/shares/"+sb.Share.ID, ""); code != http.StatusOK {
		t.Fatalf("revoke = %d %s", code, body)
	}
	openB.ended(t, "a revoked share's WebSocket")
	expectStatus(t, b, origin+a, http.StatusOK)
	if err := r.s.store.setBoxNetwork("box-a", keys.EgressOpen, nil, api.InboundLocked); err != nil {
		t.Fatal(err)
	}
	openA.ended(t, "a locked box's shared WebSocket")
}

// An app that takes a WebSocket only from its own origin takes one from the
// address Hutch serves it at, and still sees any other origin.
func TestAppChecksWebSocketOrigin(t *testing.T) {
	lo, hi := freePorts(t, 1)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	b := tabs(t)
	preview := r.open(t, b, r.admin, "box-a", 3000, lead)
	previewCookieName := previewCookiePrefix + "box-a_3000"
	share := openShare(t, b, r.share(t, "box-a", 3000, "").URL)
	const v1 = "/v1/boxes/box-a/ports/3000/"
	// {own} is the origin the request is sent to.
	for _, way := range []struct {
		name, origin, path string
		hdr                []string
		foreign            string
	}{
		{"preview", preview, "/", []string{"Cookie", previewCookieName + "=" + cookieValue(t, b, preview, "/", previewCookieName)}, "refused as a request from another page"},
		{"share", r.preview.URL, share, []string{"Cookie", shareCookieName + "=" + cookieValue(t, b, r.preview.URL, share, shareCookieName)}, "refused as a request from another page"},
		{"v1 token", r.api.URL, v1, []string{"Authorization", "Bearer " + r.admin}, "app refused Origin "},
		{"v1 cookie", r.api.URL, v1, []string{"Cookie", sessionCookieName + "=" + r.admin}, "origin_forbidden"},
	} {
		u, _ := url.Parse(way.origin)
		own := "http://127.0.0.1:" + u.Port()
		dial := func(path, origin string) error {
			hdr := http.Header{"Origin": {origin}}
			hdr.Set(way.hdr[0], way.hdr[1])
			c, err := ws.Dial(t.Context(), "ws://127.0.0.1:"+u.Port()+way.path+path, hdr)
			if err == nil {
				_ = c.Close()
			}
			return err
		}
		if err := dial("ws", own); err != nil {
			t.Errorf("%s, own origin: %v", way.name, err)
		}
		for _, origin := range []string{"http://evil.example", "null"} {
			if err := dial("ws", origin); err == nil || !strings.Contains(err.Error(), way.foreign) {
				t.Errorf("%s, Origin %s: %v, want %q", way.name, origin, err, way.foreign)
			}
		}
	}
}

// ?token= is Hutch's login on /v1 alone: on a preview or a share it is the
// app's, and Vite's hot reload needs it.
func TestTokenInQueryIsTheAppsOnPreviews(t *testing.T) {
	lo, hi := freePorts(t, 1)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	b := tabs(t)
	preview := r.open(t, b, r.admin, "box-a", 3000, lead)
	share := openShare(t, b, r.share(t, "box-a", 3000, "").URL)
	for u, want := range map[string]string{
		preview + "/?token=apps":                                   "token=apps",
		r.preview.URL + share + "?token=apps":                      "token=apps",
		r.api.URL + "/v1/boxes/box-a/ports/3000/?token=" + r.admin: "",
	} {
		resp, err := b.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("X-Seen-Query"); resp.StatusCode != http.StatusOK || got != want {
			t.Errorf("%s: %d, the app got %q, want %q", strings.Split(u, "?")[0], resp.StatusCode, got, want)
		}
	}
}

// A preview grant alone never wakes a box: a tab left open would keep it running.
// A new link does, and so does the asleep page's button.
func TestPreviewLeavesASleepingBoxAsleep(t *testing.T) {
	lo, hi := freePorts(t, 2)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	b := tabs(t)
	a := r.open(t, b, r.admin, "box-a", 3000, lead)
	desktop := r.open(t, b, r.admin, "box-a", 6080, lead)
	name := previewCookiePrefix + "box-a_3000"
	cookie := name + "=" + cookieValue(t, b, a, "/", name)
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	sleep := func() {
		t.Helper()
		box, err := r.s.store.box("box-a")
		if err != nil {
			t.Fatal(err)
		}
		box.State = api.BoxAsleep
		if err := r.s.store.putBox(box); err != nil {
			t.Fatal(err)
		}
	}
	do := func(method, u string, header ...string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, u, nil)
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := b.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, string(body)
	}
	wakes := func(want int32) {
		t.Helper()
		if got := r.wakes.Load(); got != want {
			t.Fatalf("wakes = %d, want %d", got, want)
		}
	}
	page := a + "/app?q=1&wake=1"
	sleep()

	for _, req := range [][]string{
		{http.MethodGet, a + "/"},
		{http.MethodGet, page},
		{http.MethodGet, page, "X-Hutch-Wake", "1"},
		{http.MethodGet, page, "Accept", "text/html", "Sec-Fetch-Mode", "cors"},
		{http.MethodPost, page, "Accept", "text/html"},
	} {
		resp, body := do(req[0], req[1], req[2:]...)
		if resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"box_asleep"`) {
			t.Errorf("%v = %d %q, want the box_asleep refusal", req, resp.StatusCode, body)
		}
	}
	if _, err := socket(t, a, "/ws", cookie); err == nil {
		t.Error("a WebSocket reached the sleeping box")
	}
	resp, body := do(http.MethodGet, page, "Accept", "text/html,*/*", "Sec-Fetch-Mode", "navigate")
	action := `action="/_hutch_wake/app?q=1&amp;wake=1"`
	if resp.StatusCode != http.StatusConflict || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") ||
		resp.Header.Get("Referrer-Policy") != "same-origin" || !strings.Contains(body, "box-a is asleep") || !strings.Contains(body, action) {
		t.Fatalf("page load = %d %v %q", resp.StatusCode, resp.Header, body)
	}
	// A desktop's open viewer reloads on a 401, and so gets the asleep page.
	if resp, body := do(http.MethodGet, desktop+"/api/status"); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, `"box_asleep"`) {
		t.Errorf("the desktop's background request = %d %q", resp.StatusCode, body)
	}
	if resp, _ := do(http.MethodHead, desktop+"/"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the viewer's probe = %d", resp.StatusCode)
	}
	if resp, body := do(http.MethodGet, desktop+"/", "Accept", "text/html", "Sec-Fetch-Mode", "navigate"); resp.StatusCode != http.StatusConflict || !strings.Contains(body, "box-a is asleep") {
		t.Errorf("the desktop's page load = %d %q", resp.StatusCode, body)
	}
	button := a + "/_hutch_wake/app?q=1&wake=1"
	if resp, _ := do(http.MethodPost, button, "Origin", "http://"+lead+":1"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("another page's wake = %d, want 403", resp.StatusCode)
	}
	if resp, _ := do(http.MethodGet, button); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("reopening the button's address = %d", resp.StatusCode)
	}
	// The way back from it is never to another site.
	if resp, _ := do(http.MethodGet, a+"/_hutch_wake//evil.example/x"); resp.StatusCode != http.StatusSeeOther || strings.HasPrefix(resp.Header.Get("Location"), "//") {
		t.Errorf("waking at //evil.example = %d %v", resp.StatusCode, resp.Header)
	}
	// A dial for a request let through just before the box slept.
	if c, err := r.s.dialBoxPort(context.WithValue(t.Context(), noWakeKey{}, true), "box-a", 3000); err == nil {
		c.Close()
		t.Error("the dial reached a sleeping box")
	}
	wakes(0)

	// A wake that has to wait for room says so on the page.
	setMachine(t, r.s, fmt.Sprintf("api.preview_ports = \"%d-%d\"\nlimits.awake_boxes = 1\nports.wake_wait = \"1s\"\n", lo, hi))
	resp, body = do(http.MethodPost, button, "Origin", a)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "waiting for room") || !strings.Contains(body, action) {
		t.Fatalf("a wake with no room = %d %q", resp.StatusCode, body)
	}
	wakes(0)
	setMachine(t, r.s, fmt.Sprintf("api.preview_ports = \"%d-%d\"\n", lo, hi))

	resp, _ = do(http.MethodPost, button, "Origin", a)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/app?q=1&wake=1" {
		t.Fatalf("button = %d %v", resp.StatusCode, resp.Header)
	}
	wakes(1)

	sleep()
	b.CheckRedirect = nil
	r.open(t, b, r.admin, "box-a", 3000, lead)
	wakes(2)

	// hutch forward's dial still wakes.
	sleep()
	c, err := r.s.dialBoxPort(t.Context(), "box-a", 3000)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	wakes(3)
}
