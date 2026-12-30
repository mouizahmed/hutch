package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"tailscale.com/client/tailscale/apitype"

	"github.com/mouizahmed/hutch/internal/api"
)

type consoleBrowser struct {
	url, agent string
	cookie     *http.Cookie
	tailnet    bool
}

func (b *consoleBrowser) header() http.Header {
	h := http.Header{"User-Agent": {b.agent}, scriptHeader: {"1"}}
	if b.cookie != nil {
		h.Set("Cookie", b.cookie.Name+"="+b.cookie.Value)
	}
	if b.tailnet {
		h.Set("X-Test-Tailnet", "1")
	}
	return h
}

func (b *consoleBrowser) do(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, b.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = b.header()
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	req.Header.Set("X-Real-Ip", "203.0.113.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.MaxAge < 0 {
			b.cookie = nil
		} else {
			b.cookie = c
		}
	}
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func (b *consoleBrowser) signIn(t *testing.T, field, secret string) string {
	t.Helper()
	code, body := b.do(t, http.MethodPost, "/v1/session", `{"`+field+`":"`+secret+`"}`)
	if code != http.StatusOK {
		t.Fatalf("sign in with a %s: %d %s", field, code, body)
	}
	return body
}

func serving(s *Server) *Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.httpListen, s.httpActive = "127.0.0.1:7420", true
	return s
}

func loginCode(t *testing.T, s *Server) string {
	t.Helper()
	serving(s)
	res, err := s.webLogin(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.(api.WebLoginResult).Code
}

func listedSessions(t *testing.T, b *consoleBrowser) []api.BrowserSession {
	t.Helper()
	code, body := b.do(t, http.MethodGet, "/v1/sessions", "")
	var out []api.BrowserSession
	if err := json.Unmarshal([]byte(body), &out); code != http.StatusOK || err != nil {
		t.Fatalf("list sessions: %d %s", code, body)
	}
	return out
}

func currentSession(t *testing.T, b *consoleBrowser) api.BrowserSession {
	t.Helper()
	for _, s := range listedSessions(t, b) {
		if s.Current {
			return s
		}
	}
	t.Fatal("the caller's own session isn't marked")
	return api.BrowserSession{}
}

func TestSessionsAreListedAndSignedOut(t *testing.T) {
	rig := newAccessRig(t, time.Hour, time.Hour)
	admin := newToken(t, rig.s, api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	laptop := &consoleBrowser{url: rig.url, agent: "laptop-browser"}
	phone := &consoleBrowser{url: rig.url, agent: "phone-browser" + strings.Repeat("x", 1000)}
	for _, b := range []*consoleBrowser{laptop, phone} {
		b.signIn(t, "code", loginCode(t, rig.s))
	}

	got := listedSessions(t, laptop)
	if len(got) != 2 || got[0].ID == got[1].ID || got[0].UserAgent == got[1].UserAgent {
		t.Fatalf("sessions = %+v", got)
	}
	for _, s := range got {
		if s.Address != "127.0.0.1" || len(s.UserAgent) > 300 || s.Expires.Sub(s.Created) != sessionTokenTTL || s.Current != (s.UserAgent == "laptop-browser") {
			t.Fatalf("session = %+v", s)
		}
	}
	if _, body := laptop.do(t, http.MethodGet, "/v1/tokens", ""); strings.Contains(body, got[0].ID) || strings.Contains(body, got[1].ID) || !strings.Contains(body, `"admin"`) {
		t.Fatalf("keys = %s", body)
	}

	onLaptop := rig.open(t, "laptop", laptop.header())
	onPhone := rig.open(t, "phone", phone.header())
	stillWorks := rig.bystander(t)
	phoneID := currentSession(t, phone).ID
	if code, body := laptop.do(t, http.MethodDelete, "/v1/sessions/"+phoneID, ""); code != http.StatusOK {
		t.Fatalf("sign out the phone: %d %s", code, body)
	}
	rig.ended(t, onPhone)
	onLaptop.works(t)
	if n := len(listedSessions(t, laptop)); n != 1 {
		t.Fatalf("%d sessions left", n)
	}
	key, _ := rig.s.authenticateToken(admin)
	if code, _ := laptop.do(t, http.MethodDelete, "/v1/sessions/"+key.ID, ""); code != http.StatusNotFound {
		t.Fatalf("a key was signed out as a session: %d", code)
	}

	if code, body := laptop.do(t, http.MethodDelete, "/v1/sessions", ""); code != http.StatusOK || !strings.Contains(body, `"ended":1`) {
		t.Fatalf("sign out all: %d %s", code, body)
	}
	rig.ended(t, onLaptop)
	stillWorks()
	if laptop.cookie != nil {
		t.Fatal("the caller's cookie was left")
	}
	if _, err := rig.s.authenticateToken(admin); err != nil {
		t.Fatal("signing out ended a key:", err)
	}
}

func TestSigningInAgainReplacesTheSession(t *testing.T) {
	rig := newAccessRig(t, time.Hour, time.Hour)
	b := &consoleBrowser{url: rig.url, agent: "b"}
	b.signIn(t, "code", loginCode(t, rig.s))
	first := currentSession(t, b).ID
	b.signIn(t, "code", loginCode(t, rig.s))
	if got := listedSessions(t, b); len(got) != 1 || got[0].ID == first {
		t.Fatalf("sessions = %+v", got)
	}
	if _, err := rig.s.createSessionToken(nil, -time.Hour, "old", ""); err != nil {
		t.Fatal(err)
	}
	if got := listedSessions(t, b); len(got) != 1 {
		t.Fatalf("sessions = %+v", got)
	}
}

func TestPastedKeysSessionIsNoMoreThanTheKey(t *testing.T) {
	rig := newAccessRig(t, time.Hour, time.Hour)
	if _, err := rig.s.store.addTestEnvironment("github.com/acme/alpha", "alpha"); err != nil {
		t.Fatal(err)
	}
	key, err := rig.s.createToken(api.TokenCreateParams{Name: "narrow", TTL: "1h", Scopes: []string{"boxes:read", "events", "exec"},
		Boxes: []string{"box-1"}, Environment: "alpha", Profiles: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	b := &consoleBrowser{url: rig.url, agent: "b"}
	var signedIn struct{ Token api.APIToken }
	if err := json.Unmarshal([]byte(b.signIn(t, "token", key.Secret)), &signedIn); err != nil {
		t.Fatal(err)
	}
	if b.cookie.Value == key.Secret {
		t.Fatal("the key was kept in the cookie")
	}
	// A field added to APIToken is the key's here too, unless it's named.
	session, want := signedIn.Token, key.Token
	want.ID, want.Session, want.Created, want.LastUsed = session.ID, true, session.Created, session.LastUsed
	if session.ID == key.Token.ID || !reflect.DeepEqual(session, want) {
		t.Fatalf("session = %+v, key = %+v", session, key.Token)
	}
	for _, path := range []string{"/v1/sessions", "/v1/tokens", "/v1/config"} {
		if code, body := b.do(t, http.MethodGet, path, ""); code != http.StatusForbidden {
			t.Fatalf("GET %s with a narrow key's session: %d %s", path, code, body)
		}
	}
	if code, body := b.do(t, http.MethodPost, "/v1/boxes", `{"image":"base"}`); code != http.StatusForbidden {
		t.Fatalf("a create: %d %s", code, body)
	}
	cookie := b.cookie.Value
	if code, _ := b.do(t, http.MethodPost, "/v1/session", `{"token":"`+cookie+`"}`); code != http.StatusUnauthorized {
		t.Fatalf("a session made a session: %d", code)
	}

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, rig.url+"/v1/events", nil)
	req.Header = b.header()
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatal(resp, err)
	}
	defer resp.Body.Close()
	ended := make(stream)
	go func() {
		defer close(ended)
		_, _ = io.Copy(io.Discard, resp.Body)
	}()
	if err := rig.s.store.deleteAPIToken(key.Token.ID); err != nil {
		t.Fatal(err)
	}
	ended.ended(t, "the event stream")
	if code, _ := b.do(t, http.MethodGet, "/v1/session", ""); code != http.StatusUnauthorized {
		t.Fatalf("after revoking the key: %d", code)
	}
	if got, _ := rig.s.store.listSessions(); len(got) != 0 {
		t.Fatalf("sessions = %+v", got)
	}
	if _, err := rig.s.createSessionToken(&key.Token, time.Hour, "", ""); !errors.Is(err, errTokenInvalid) {
		t.Fatalf("a revoked key's session: %v", err)
	}
}

func TestEnvironmentLimitedAdminCantSeeSessions(t *testing.T) {
	s, ts := setupEnvironmentTokenTestServer(t)
	token := newToken(t, s, api.TokenCreateParams{Name: "e", Scopes: []string{"admin"}, Environment: "alpha"})
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		wantStatus(t, doHTTPJSON(t, method, ts.URL+"/v1/sessions", token, nil), http.StatusForbidden, method)
	}
}

func TestNoSessionWhereTailscaleSignsYouIn(t *testing.T) {
	rig := newTailnetRig(t, time.Hour, time.Hour)
	if res, err := serving(rig.s).webLogin(t.Context(), nil, nil); err != nil || !res.(api.WebLoginResult).Tailscale {
		t.Fatalf("web login = %+v, %v", res, err)
	}

	b := &consoleBrowser{url: rig.url, agent: "b"}
	b.signIn(t, "code", loginCode(t, rig.s))
	b.tailnet = true
	code := loginCode(t, rig.s)
	if body := b.signIn(t, "code", code); !strings.Contains(body, `"auth_method":"tailscale"`) || b.cookie != nil {
		t.Fatalf("cookie %v, %s", b.cookie, body)
	}
	if got := listedSessions(t, b); len(got) != 0 {
		t.Fatalf("sessions = %+v", got)
	}
	if status, body := b.do(t, http.MethodPost, "/v1/session", `{"code":"`+code+`"}`); status != http.StatusUnauthorized {
		t.Fatalf("the code worked twice: %d %s", status, body)
	}

	// A pasted key keeps its own limits, so it gets a session, under the device's name.
	b.signIn(t, "token", newToken(t, rig.s, api.TokenCreateParams{Name: "reader", Scopes: []string{"boxes:read"}}))
	if status, _ := b.do(t, http.MethodGet, "/v1/sessions", ""); status != http.StatusForbidden {
		t.Fatalf("a narrow key from an allowed device: %d", status)
	}
	got, err := rig.s.store.listSessions()
	if err != nil || len(got) != 1 || got[0].Address != "laptop" {
		t.Fatalf("sessions = %+v, %v", got, err)
	}
}

func TestSessionAddressIsTheTailscaleDeviceName(t *testing.T) {
	s := newTestServer(t)
	s.whoIsFn = (&fakeWhoIs{peers: nil}).whoIs
	r, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/session", nil)
	r.RemoteAddr = "100.64.0.1:4000"
	if got := s.callerAddress(r); got != "100.64.0.1" {
		t.Fatalf("unknown device: %q", got)
	}
	s.whoIsFn = (&fakeWhoIs{peers: map[string]*apitype.WhoIsResponse{"100.64.0.1": tsPeer("phone", "a@example.com")}}).whoIs
	s.ownAddrsFn = func(context.Context, bool) ([]netip.Addr, error) { return nil, nil }
	if got := s.callerAddress(r); got != "phone" {
		t.Fatalf("known device: %q", got)
	}
}

// A box's preview shares the console's host, so it can add a cookie of the
// console's name, which the browser then sends first.
func TestAnotherCookieOfTheSameNameDoesNotSignYouOut(t *testing.T) {
	rig := newAccessRig(t, time.Hour, time.Hour)
	b := &consoleBrowser{url: rig.url, agent: "b"}
	b.signIn(t, "code", loginCode(t, rig.s))
	real := *b.cookie
	b.cookie.Value = "planted; " + real.Name + "=" + real.Value
	if code, body := b.do(t, http.MethodGet, "/v1/session", ""); code != http.StatusOK {
		t.Fatalf("with a second cookie: %d %s", code, body)
	}
	if code, body := b.do(t, http.MethodDelete, "/v1/session", ""); code != http.StatusOK {
		t.Fatalf("sign out: %d %s", code, body)
	}
	if _, err := rig.s.authenticateToken(real.Value); err == nil {
		t.Fatal("signing out left the session")
	}
}
