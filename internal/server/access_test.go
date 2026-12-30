package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
	"github.com/mouizahmed/hutch/internal/ws"
)

// accessRig is a lead over real HTTP with one running box, whose terminal and
// port 3000 echo. A request with X-Test-Tailnet arrives over the tailnet.
type accessRig struct {
	s   *Server
	url string

	mu    sync.Mutex
	typed []string        // what the box's terminals were sent
	gone  map[string]bool // the port's WebSockets that ended at the box, by ?who=
}

func newAccessRig(t *testing.T, every, grace time.Duration) *accessRig {
	t.Helper()
	s := newTestServer(t)
	s.accessEvery, s.accessGrace = every, grace
	rig := &accessRig{s: s, gone: map[string]bool{}}

	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Upgrade(w, r)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			op, data, err := c.ReadMessage()
			if err != nil {
				break
			}
			_ = c.WriteFrame(op, append([]byte("echo:"), data...))
		}
		rig.mu.Lock()
		rig.gone[r.URL.Query().Get("who")] = true
		rig.mu.Unlock()
	}))
	t.Cleanup(guest.Close)

	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host1", Online: true}, rpc.Mux{}, rpc.Streams{
		api.BoxAttach: func(_ context.Context, _ json.RawMessage, conn net.Conn) error {
			if err := wire.Write(conn, guestproto.Response{Type: guestproto.RespOK}); err != nil {
				return err
			}
			for {
				var in guestproto.Input
				if err := wire.Read(conn, &in); err != nil {
					return nil
				}
				if in.Type != guestproto.InputStdin {
					continue
				}
				rig.mu.Lock()
				rig.typed = append(rig.typed, string(in.Data))
				rig.mu.Unlock()
				_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: append([]byte("echo:"), in.Data...)})
			}
		},
		api.BoxDial: func(_ context.Context, _ json.RawMessage, conn net.Conn) error {
			up, err := net.Dial("tcp", guest.Listener.Addr().String())
			if err != nil {
				return err
			}
			if err := wire.Write(conn, guestproto.Response{Type: guestproto.RespOK}); err != nil {
				return err
			}
			rpc.Splice(conn, up)
			return nil
		},
	})
	if err := s.store.putBox(api.Box{ID: "box-1", Worker: "w1", State: api.BoxRunning, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}

	h := s.HTTPHandler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Tailnet") != "" {
			r = r.WithContext(context.WithValue(r.Context(), viaTailnetKey{}, true))
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	rig.url = ts.URL
	return rig
}

// stream is one open connection: what it receives, closed when it ends.
type stream chan string

func (c stream) ended(t *testing.T, what string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, open := <-c:
			if !open {
				return
			}
		case <-deadline:
			t.Fatalf("%s is still open", what)
		}
	}
}

// open is a caller's terminal, event stream and port WebSocket.
type openStreams struct {
	who                string
	terminal, events   stream
	port               stream
	typeIn, sendToPort func(string)
}

func (rig *accessRig) open(t *testing.T, who string, hdr http.Header) openStreams {
	t.Helper()
	socket := func(path string) (stream, *ws.Conn) {
		c, err := ws.Dial(t.Context(), "ws"+strings.TrimPrefix(rig.url, "http")+path, hdr)
		if err != nil {
			t.Fatalf("%s: dial %s: %v", who, path, err)
		}
		t.Cleanup(func() { _ = c.Close() })
		in := make(stream, 64)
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
		return in, c
	}
	terminal, tc := socket("/v1/boxes/box-1/attach?thread=1")
	expect(t, terminal, `"ready"`)
	port, pc := socket("/v1/boxes/box-1/ports/3000/?who=" + who)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rig.url+"/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = hdr.Clone()
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: events: %v %v", who, resp, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	events := make(stream)
	go func() {
		defer close(events)
		_, _ = io.Copy(io.Discard, resp.Body)
	}()

	o := openStreams{who: who, terminal: terminal, events: events, port: port,
		typeIn:     func(s string) { _ = tc.WriteBinary([]byte(s)) },
		sendToPort: func(s string) { _ = pc.WriteText([]byte(s)) }}
	o.works(t)
	return o
}

func expect(t *testing.T, c stream, want string) {
	t.Helper()
	select {
	case got, open := <-c:
		if !open || !strings.Contains(got, want) {
			t.Fatalf("got %q (open %v), want %q", got, open, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("nothing came, want %q", want)
	}
}

func (o openStreams) works(t *testing.T) {
	t.Helper()
	o.typeIn(o.who)
	expect(t, o.terminal, "echo:"+o.who)
	o.sendToPort(o.who)
	expect(t, o.port, "echo:"+o.who)
	select {
	case <-o.events:
		t.Fatalf("%s: the event stream ended", o.who)
	default:
	}
}

func (rig *accessRig) ended(t *testing.T, o openStreams) {
	t.Helper()
	o.terminal.ended(t, o.who+"'s terminal")
	o.events.ended(t, o.who+"'s event stream")
	o.port.ended(t, o.who+"'s port WebSocket")
	eventually(t, o.who+"'s port WebSocket is still open in the box", func() bool {
		rig.mu.Lock()
		defer rig.mu.Unlock()
		return rig.gone[o.who]
	})
	o.typeIn("after the end")
}

// bystander opens another key's streams, and returns a check that they still
// work and that nothing typed after an end reached the box.
func (rig *accessRig) bystander(t *testing.T) func() {
	t.Helper()
	other := rig.open(t, "bystander", bearerHeader(newToken(t, rig.s, api.TokenCreateParams{Name: "other", Scopes: []string{"admin"}})))
	return func() {
		t.Helper()
		other.works(t)
		rig.mu.Lock()
		defer rig.mu.Unlock()
		for _, s := range rig.typed {
			if s == "after the end" {
				t.Fatal("the box was sent what was typed after access ended")
			}
		}
	}
}

func bearerHeader(secret string) http.Header {
	return http.Header{"Authorization": {"Bearer " + secret}}
}

// An hour between checks: only the change itself can end these in time.
func TestRevokingAKeyEndsItsOpenRequests(t *testing.T) {
	rig := newAccessRig(t, time.Hour, time.Hour)
	key, err := rig.s.createToken(api.TokenCreateParams{Name: "victim", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	victim := rig.open(t, "victim", bearerHeader(key.Secret))
	stillWorks := rig.bystander(t)

	waited := make(chan struct{})
	go func() {
		defer close(waited)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, rig.url+"/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hutch_wait","arguments":{"box":"box-1","thread":1,"timeout_seconds":600}}}`))
		req.Header = bearerHeader(key.Secret)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	eventually(t, "hutch_wait isn't waiting", func() bool {
		rig.s.events.mu.Lock()
		defer rig.s.events.mu.Unlock()
		return len(rig.s.events.subs) == 3 // two event streams and the wait
	})

	if err := rig.s.store.deleteAPIToken(key.Token.ID); err != nil {
		t.Fatal(err)
	}
	rig.ended(t, victim)
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("hutch_wait is still waiting")
	}
	stillWorks()
}

func TestSigningOutEndsTheSessionsOpenRequests(t *testing.T) {
	rig := newAccessRig(t, time.Hour, time.Hour)
	session, err := rig.s.createSessionToken("web console session", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cookie := http.Header{"Cookie": {sessionCookieName + "=" + session.Secret}, scriptHeader: {"1"}}
	victim := rig.open(t, "victim", cookie)
	stillWorks := rig.bystander(t)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodDelete, rig.url+"/v1/session", nil)
	req.Header = cookie
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, resp, http.StatusOK, "sign out")
	rig.ended(t, victim)
	stillWorks()
}

func TestExpiryEndsOpenRequests(t *testing.T) {
	rig := newAccessRig(t, 20*time.Millisecond, time.Hour)
	session, err := rig.s.createSessionToken("web console session", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	victim := rig.open(t, "victim", bearerHeader(session.Secret))
	stillWorks := rig.bystander(t)
	rig.ended(t, victim)
	if time.Now().Before(*session.Token.Expires) {
		t.Fatal("ended before it expired")
	}
	stillWorks()
}

// tailnetRig is an accessRig whose allowlist lets alice, the tailnet caller, in.
type tailnetRig struct {
	*accessRig
	fail  atomic.Pointer[error] // what WhoIs answers instead, when set
	asked atomic.Int32          // the failed answers so far
}

const alicesAllow = `["alice@example.com"]`

func newTailnetRig(t *testing.T, every, grace time.Duration) *tailnetRig {
	t.Helper()
	rig := &tailnetRig{accessRig: newAccessRig(t, every, grace)}
	rig.s.whoIsFn = func(context.Context, bool, string) (*apitype.WhoIsResponse, error) {
		if err := rig.fail.Load(); err != nil {
			rig.asked.Add(1)
			return nil, *err
		}
		return tsPeer("laptop", "alice@example.com"), nil
	}
	rig.s.ownAddrsFn = func(context.Context, bool) ([]netip.Addr, error) { return nil, nil }
	setTailscaleAllow(t, rig.s, alicesAllow)
	return rig
}

func (rig *tailnetRig) forget() {
	rig.s.whoIsMu.Lock()
	rig.s.whoIsCache = nil
	rig.s.whoIsMu.Unlock()
}

// failWhoIs makes every later WhoIs fail with err, and waits for some checks to
// have met it.
func (rig *tailnetRig) failWhoIs(t *testing.T, err error) {
	t.Helper()
	rig.fail.Store(&err)
	eventually(t, "nothing asked Tailscale again", func() bool {
		rig.forget()
		return rig.asked.Load() >= 10
	})
}

func TestLeavingTheTailscaleAllowlistEndsOpenRequests(t *testing.T) {
	rig := newTailnetRig(t, time.Hour, time.Hour)
	signedIn := rig.open(t, "identity", http.Header{"X-Test-Tailnet": {"1"}, scriptHeader: {"1"}})
	withToken := bearerHeader(newToken(t, rig.s, api.TokenCreateParams{Name: "alices", Scopes: []string{"admin"}}))
	withToken.Set("X-Test-Tailnet", "1")
	bringing := rig.open(t, "token", withToken)
	stillWorks := rig.bystander(t)

	setTailscaleAllow(t, rig.s, `["bob@example.com"]`)
	rig.ended(t, signedIn)
	rig.ended(t, bringing)
	stillWorks()
}

// The gate reads the allowlist before it asks Tailscale: a change in between
// must still end the request it let in.
func TestAllowlistChangedDuringSignIn(t *testing.T) {
	rig := newTailnetRig(t, time.Hour, time.Hour)
	var once sync.Once
	rig.s.whoIsFn = func(context.Context, bool, string) (*apitype.WhoIsResponse, error) {
		once.Do(func() {
			cur, err := rig.s.store.config("machine")
			if err == nil {
				_, _, err = rig.s.store.putConfig("machine", cur.Version, `api.tailscale_allow = ["bob@example.com"]`+"\n")
			}
			if err != nil {
				t.Error(err)
			}
		})
		return tsPeer("laptop", "alice@example.com"), nil
	}
	eventsEnd(t, rig.accessRig, http.Header{"X-Test-Tailnet": {"1"}, scriptHeader: {"1"}})
}

// eventsEnd asks for the event stream, which must be refused or end, and says
// whether it was let in.
func eventsEnd(t *testing.T, rig *accessRig, hdr http.Header) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, rig.url+"/v1/events", nil)
	req.Header = hdr
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return false
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Errorf("the stream stayed open: %v", err)
	}
	return resp.StatusCode == http.StatusOK
}

// The revoke comes a little later each time, so it lands on every step of a
// sign-in, until enough requests have beaten it in.
func TestRevokeRacingSignInLeavesNothingOpen(t *testing.T) {
	rig := newAccessRig(t, time.Hour, time.Hour)
	for late, admitted := time.Duration(0), 0; admitted < 20 && !t.Failed(); late += 20 * time.Microsecond {
		key, err := rig.s.createToken(api.TokenCreateParams{Name: "racer", Scopes: []string{"admin"}})
		if err != nil {
			t.Fatal(err)
		}
		in := make(chan bool)
		go func() { in <- eventsEnd(t, rig, bearerHeader(key.Secret)) }()
		time.Sleep(late)
		if err := rig.s.store.deleteAPIToken(key.Token.ID); err != nil {
			t.Fatal(err)
		}
		if <-in {
			admitted++
		}
	}
}

func TestAccessCheckFailures(t *testing.T) {
	signIn := http.Header{"X-Test-Tailnet": {"1"}, scriptHeader: {"1"}}
	t.Run("a passing one cuts nothing", func(t *testing.T) {
		rig := newTailnetRig(t, 10*time.Millisecond, time.Hour)
		o := rig.open(t, "alice", signIn)
		rig.failWhoIs(t, errors.New("tailscaled isn't running"))
		o.works(t)
		rig.fail.Store(nil)
		o.works(t)
	})
	t.Run("an unknown own address cuts nothing", func(t *testing.T) {
		rig := newTailnetRig(t, 10*time.Millisecond, time.Hour)
		var down atomic.Bool
		var asked atomic.Int32
		rig.s.ownAddrsFn = func(context.Context, bool) ([]netip.Addr, error) {
			if down.Load() {
				asked.Add(1)
				return nil, errors.New("tailscaled didn't answer")
			}
			return nil, nil
		}
		o := rig.open(t, "alice", signIn)
		down.Store(true)
		eventually(t, "nothing asked again", func() bool { rig.forget(); return asked.Load() >= 10 })
		o.works(t)
	})
	t.Run("a lasting one ends the request", func(t *testing.T) {
		rig := newTailnetRig(t, 10*time.Millisecond, 100*time.Millisecond)
		o := rig.open(t, "alice", signIn)
		rig.failWhoIs(t, errors.New("tailscaled isn't running"))
		rig.ended(t, o)
	})
	t.Run("a device gone from the tailnet ends it at once", func(t *testing.T) {
		rig := newTailnetRig(t, 10*time.Millisecond, time.Hour)
		o := rig.open(t, "alice", signIn)
		var gone error = local.ErrPeerNotFound
		rig.fail.Store(&gone)
		rig.forget()
		rig.ended(t, o)
	})
}

func TestDetachedWorkOutlivesItsKey(t *testing.T) {
	s, _, release := slowServer(t)
	s.accessEvery = 10 * time.Millisecond
	admin := newToken(t, s, api.TokenCreateParams{Name: "a", Scopes: []string{"admin"}})
	key, err := s.createToken(api.TokenCreateParams{Name: "k", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	w, body := send(t, s, key.Secret, http.MethodPost, "/v1/boxes", `{"image":"base","id":"later"}`, "Prefer", "respond-async")
	op := startedOp(t, w, body)
	if err := s.store.deleteAPIToken(key.Token.ID); err != nil {
		t.Fatal(err)
	}
	release()
	ended(t, s, admin, op)
}
