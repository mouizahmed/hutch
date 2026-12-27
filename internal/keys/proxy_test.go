package keys

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

func proxied(t *testing.T, table Table, upstream *httptest.Server, host string) (*Proxy, *http.Client) {
	t.Helper()
	p := NewProxy()
	cert, key, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	table.CACert, table.CAKey = cert, key
	if err := p.Set(table); err != nil {
		t.Fatal(err)
	}
	// The transport does its own TLS, as toward a real host, so it negotiates
	// HTTP/2 when upstream offers it. httptest's certificate is for example.com.
	upTLS := upstream.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	upTLS.ServerName, upTLS.NextProtos = "example.com", nil
	p.transport.TLSClientConfig = upTLS
	p.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", upstream.Listener.Addr().String())
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(cert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DialContext: func(context.Context, string, string) (net.Conn, error) {
		s, c := net.Pipe()
		go p.intercept(s, "box", host, host+":443", nil)
		return c, nil
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return p, &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

const realRefresh = "rt-REAL-refresh-token-value-0123456789"

func refreshLogin(tokenURL string) Login {
	return Login{Name: "agent", Adapter: "agent", Hosts: []string{"auth.example"}, TokenURL: tokenURL, Secrets: []Secret{
		{Key: "accesstoken", Real: "at-REAL-access-token-value-0123456789", Placeholders: []string{"at-hutch-access"}},
		{Key: "refreshtoken", Real: realRefresh, Placeholders: []string{"rt-hutch-refresh"}},
	}}
}

// A refresh-shaped body anywhere but the token URL, or headers a host echoes,
// must not get a real value back to the box.
func TestNoRealValueEchoed(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Access-Control-Allow-Origin", r.Header.Get("Origin"))
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<p>" + r.Header.Get("Authorization") + " " + string(body) + "</p>"))
	}))
	defer upstream.Close()
	_, client := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}},
		Logins: []Login{refreshLogin("https://auth.example/oauth/token")}}, upstream, "auth.example")
	for _, path := range []string{"/markdown", "/oauth/token"} {
		body := `{"grant_type":"refresh_token","refresh_token":"at-hutch-access","text":"rt-hutch-refresh at-hutch-access"}`
		r, _ := http.NewRequest(http.MethodPost, "https://auth.example"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer at-hutch-access")
		r.Header.Set("Origin", "rt-hutch-refresh")
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		all := string(got) + resp.Header.Get("Access-Control-Allow-Origin")
		if strings.Contains(all, "REAL") {
			t.Errorf("%s: a real value reached the box: %s", path, all)
		}
		if !strings.Contains(string(got), "Bearer at-hutch-access") {
			t.Errorf("%s: the echoed auth header wasn't scrubbed back to its placeholder: %s", path, got)
		}
	}
}

func TestRefresh(t *testing.T) {
	var mu sync.Mutex
	upstreamRefreshes, nextRefresh := 0, realRefresh
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/oauth/token" || req["refresh_token"] != nextRefresh {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant","sent":"` + req["refresh_token"] + `"}`))
			return
		}
		upstreamRefreshes++
		nextRefresh = "rt-REAL-rotated-refresh-token-012345678"
		json.NewEncoder(w).Encode(map[string]any{"access_token": "at-REAL-new-access-token-value-01234", "refresh_token": nextRefresh, "expires_in": 3600})
	}))
	defer upstream.Close()
	p, client := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}}, Reuse: time.Minute,
		Logins: []Login{refreshLogin("https://auth.example/oauth/token")}}, upstream, "auth.example")
	var stored [][]Change
	fails := 1
	p.Refreshed = func(ctx context.Context, login string, changes []Change, expiresAt time.Time) error {
		mu.Lock()
		defer mu.Unlock()
		if fails > 0 {
			fails--
			return io.ErrUnexpectedEOF
		}
		stored = append(stored, changes)
		return nil
	}
	refresh := func() map[string]any {
		r, _ := http.NewRequest(http.MethodPost, "https://auth.example/oauth/token", strings.NewReader(`{"grant_type":"refresh_token","refresh_token":"rt-hutch-refresh"}`))
		r.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || json.Unmarshal(data, &m) != nil || bytes.Contains(data, []byte("REAL")) {
			t.Fatalf("refresh answered %d: %s", resp.StatusCode, data)
		}
		return m
	}
	first, second := refresh(), refresh()
	if first["refresh_token"] != "rt-hutch-refresh" || first["access_token"] != second["access_token"] {
		t.Errorf("answers: %v, %v", first, second)
	}
	mu.Lock()
	if upstreamRefreshes != 1 {
		t.Errorf("upstream refreshed %d times", upstreamRefreshes)
	}
	mu.Unlock()
	// Storing failed once: the proxy kept the rotated token, and keeps it over
	// an older table until the server's has it.
	if err := p.Set(Table{CACert: p.table.CACert, CAKey: p.table.CAKey, Grants: map[string][]string{"box": {"agent"}},
		Logins: []Login{refreshLogin("https://auth.example/oauth/token")}}); err != nil {
		t.Fatal(err)
	}
	if sec, _ := p.allLogins()[0].refreshSecret(); sec.Real != "rt-REAL-rotated-refresh-token-012345678" {
		t.Errorf("an older table dropped the rotated refresh token: %s", sec.Real)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(stored)
		mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the refresh was never stored")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A box's refresh passes the provider's expires_in to the server as an expiry;
// a response without one passes zero so no stale expiry stays stored.
func TestRefreshReportsExpiry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response map[string]any
		wantExp  bool
	}{
		{"with expires_in", map[string]any{"access_token": "at-REAL-new-access-token-value-01234", "refresh_token": "rt-REAL-new-refresh-token-value-01234", "expires_in": 900}, true},
		{"without expires_in", map[string]any{"access_token": "at-REAL-new-access-token-value-01234", "refresh_token": "rt-REAL-new-refresh-token-value-01234"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(tc.response)
			}))
			defer upstream.Close()
			p, client := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}},
				Logins: []Login{refreshLogin("https://auth.example/oauth/token")}}, upstream, "auth.example")
			t.Cleanup(p.Shutdown)
			got := make(chan time.Time, 1)
			p.Refreshed = func(_ context.Context, _ string, _ []Change, expiresAt time.Time) error {
				got <- expiresAt
				return nil
			}
			r, _ := http.NewRequest(http.MethodPost, "https://auth.example/oauth/token", strings.NewReader(`{"grant_type":"refresh_token","refresh_token":"rt-hutch-refresh"}`))
			r.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			select {
			case expiresAt := <-got:
				if !tc.wantExp {
					if !expiresAt.IsZero() {
						t.Fatalf("response without expires_in stored expiry %v", expiresAt)
					}
					return
				}
				left := time.Until(expiresAt)
				if expiresAt.IsZero() || left < 14*time.Minute || left > 16*time.Minute {
					t.Fatalf("stored expiry %v (%s from now), want about 15m", expiresAt, left)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the refresh was never stored")
			}
		})
	}
}

// Credentials only go to the host the box connected to.
func TestHostMustMatchConnect(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(r.Header.Get("Authorization")))
	}))
	defer upstream.Close()
	_, client := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}},
		Logins: []Login{refreshLogin("")}}, upstream, "auth.example")
	r, _ := http.NewRequest(http.MethodGet, "https://auth.example/", nil)
	r.Host = "other.example"
	r.Header.Set("Authorization", "Bearer at-hutch-access")
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("status %d for a mismatched Host", resp.StatusCode)
	}
}

func TestScrubReader(t *testing.T) {
	s := scrubberOf([]Login{refreshLogin("")})
	in := "data: x " + realRefresh + " y\n\ndata: z\n\n"
	got, err := io.ReadAll(s.reader(iotest.OneByteReader(strings.NewReader(in))))
	if err != nil || strings.Contains(string(got), "REAL") || !strings.Contains(string(got), "rt-hutch-refresh") {
		t.Errorf("scrubbed: %q, %v", got, err)
	}
	pr, pw := io.Pipe()
	r := s.reader(pr)
	go pw.Write([]byte("data: done\n\n"))
	buf := make([]byte, 64)
	n, _ := r.Read(buf)
	if string(buf[:n]) != "data: done\n\n" {
		t.Errorf("held back %q", buf[:n])
	}
	pw.Close()
}

// A WebSocket through the proxy works toward a host that also speaks HTTP/2,
// as chatgpt.com does: the box gets a clean 101 (one "Connection: Upgrade",
// no "Connection: close", which WebSocket clients refuse), the host gets the
// real token, and the box only ever sees its placeholder, in messages too.
// Go sends the upgrade itself over HTTP/1.1; other requests use HTTP/2.
func TestWebSocketThroughProxy(t *testing.T) {
	const real, placeholder = "sk-REAL-websocket-token-0123456789", "sk-hutch-websocket-token"
	var normalProto string
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			normalProto = r.Proto
			w.Write([]byte("plain"))
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+real {
			http.Error(w, "bad token: "+r.Header.Get("Authorization"), http.StatusUnauthorized)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		rw.Flush()
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		rw.WriteString("echo " + strings.TrimSpace(line) + " " + real + "\n")
		rw.Flush()
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	_, client := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}}, Logins: []Login{{
		Name: "agent", Adapter: "agent", Hosts: []string{"chat.example"},
		Secrets: []Secret{{Key: "accesstoken", Real: real, Placeholders: []string{placeholder}}},
	}}}, upstream, "chat.example")

	req, _ := http.NewRequest(http.MethodGet, "https://chat.example/backend-api/responses", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Authorization", "Bearer "+placeholder)
	// The transport, as a WebSocket library uses it: http.Client's timeout
	// wraps an upgraded body read-only.
	resp, err := client.Transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols || !strings.EqualFold(resp.Header.Get("Connection"), "upgrade") {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("upgrade = %d (Connection %q): %s", resp.StatusCode, resp.Header.Get("Connection"), b)
	}
	conn, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		t.Fatalf("the upgraded body isn't a connection: %T", resp.Body)
	}
	if _, err := conn.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 256)
	n, _ := io.ReadAtLeast(conn, got, len("echo hello "))
	for n < len(got) && !bytes.Contains(got[:n], []byte("\n")) {
		m, err := conn.Read(got[n:])
		n += m
		if err != nil {
			break
		}
	}
	line := string(got[:n])
	if !strings.HasPrefix(line, "echo hello ") || strings.Contains(line, "REAL") || !strings.Contains(line, placeholder) {
		t.Fatalf("message back = %q", line)
	}

	r, err := client.Get("https://chat.example/plain")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if normalProto != "HTTP/2.0" {
		t.Fatalf("a plain request went upstream as %s; want HTTP/2.0", normalProto)
	}
}

// A login's SetHeaders replace what the box sent on a request its placeholder
// was swapped in, and only there: Codex's ChatGPT account ID follows the
// active sign-in, whichever account the box's files name.
func TestSetHeaders(t *testing.T) {
	// Upstream's view comes back aside: the proxy scrubs an echo of a header it
	// changed back to what the box sent.
	var mu sync.Mutex
	var seen string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = r.Header.Get("Chatgpt-Account-Id")
		mu.Unlock()
	}))
	defer upstream.Close()
	l := refreshLogin("https://auth.example/oauth/token")
	l.SetHeaders = map[string]string{"chatgpt-account-id": "acct-active"}
	_, client := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}}, Logins: []Login{l}}, upstream, "auth.example")
	for _, c := range []struct{ auth, sent, want string }{
		{"Bearer at-hutch-access", "acct-other", "acct-active"},
		{"Bearer at-hutch-access", "", ""},
		{"Bearer not-a-placeholder", "acct-other", "acct-other"},
	} {
		r, _ := http.NewRequest(http.MethodGet, "https://auth.example/backend-api/codex/responses", nil)
		r.Header.Set("Authorization", c.auth)
		if c.sent != "" {
			r.Header.Set("chatgpt-account-id", c.sent)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		mu.Lock()
		got := seen
		mu.Unlock()
		if got != c.want {
			t.Errorf("%s with %q: upstream got account %q, want %q", c.auth, c.sent, got, c.want)
		}
	}
}

// An open WebSocket is on the account its handshake named, so it's closed when its
// login moves to another one, for the agent to reconnect; a token refresh keeps it.
func TestAccountSwitchClosesWebSocket(t *testing.T) {
	accounts := make(chan string, 2)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accounts <- r.Header.Get("Chatgpt-Account-Id")
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		rw.Flush()
		io.Copy(io.Discard, rw)
	}))
	defer upstream.Close()
	table := func(token, account string) Table {
		return Table{Grants: map[string][]string{"box": {"codex"}}, Logins: []Login{{
			Name: "codex", Adapter: "codex", Hosts: []string{"chat.example"},
			Secrets:    []Secret{{Key: "accesstoken", Real: token, Placeholders: []string{"at-hutch-access"}}},
			SetHeaders: map[string]string{"chatgpt-account-id": account},
		}}}
	}
	first := table("real-token-a", "acct-a")
	p, client := proxied(t, first, upstream, "chat.example")
	set := func(next Table) {
		p.mu.Lock()
		next.CACert, next.CAKey = p.table.CACert, p.table.CAKey
		p.mu.Unlock()
		if err := p.Set(next); err != nil {
			t.Fatal(err)
		}
	}
	connect := func(want string) <-chan struct{} {
		req, _ := http.NewRequest(http.MethodGet, "https://chat.example/backend-api/codex/responses", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Authorization", "Bearer at-hutch-access")
		req.Header.Set("chatgpt-account-id", "acct-of-the-box")
		resp, err := client.Transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		if got := <-accounts; got != want || resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("connected as %q (%d), want %q", got, resp.StatusCode, want)
		}
		ended := make(chan struct{})
		go func() {
			io.Copy(io.Discard, resp.Body)
			close(ended)
		}()
		return ended
	}
	ended := connect("acct-a")
	set(table("real-token-a2", "acct-a"))
	select {
	case <-ended:
		t.Fatal("a token refresh closed the WebSocket")
	case <-time.After(200 * time.Millisecond):
	}
	set(table("real-token-b", "acct-b"))
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the WebSocket stayed open on the account switched away from")
	}
	connect("acct-b")
}

func TestCustomHeaderSwappedOnlyOnNamedHosts(t *testing.T) {
	const real = "real-brave-secret-value"
	const ph = "hutch_placeholder_brave_123"
	var mu sync.Mutex
	var gotHost, gotHeader string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHost = r.Host
		gotHeader = r.Header.Get("X-Subscription-Token")
		mu.Unlock()
	}))
	defer upstream.Close()
	l := Login{
		Name:    "default:mcp/brave",
		Adapter: "default:mcp/brave",
		Hosts:   []string{"api.search.brave.com"},
		Headers: []string{"X-Subscription-Token"},
		Secrets: []Secret{{Key: "env.BRAVE_API_KEY", Real: real, Placeholders: []string{ph}}},
	}
	table := Table{Grants: map[string][]string{"box": {"default:mcp/brave"}}, Logins: []Login{l}}
	for _, tc := range []struct {
		host string
		want string
	}{
		{"api.search.brave.com", real},
		{"other.example.com", ph},
	} {
		_, client := proxied(t, table, upstream, tc.host)
		req, _ := http.NewRequest(http.MethodGet, "https://"+tc.host+"/res", nil)
		req.Header.Set("X-Subscription-Token", ph)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.host, err)
		}
		resp.Body.Close()
		mu.Lock()
		h, hdr := gotHost, gotHeader
		mu.Unlock()
		if hdr != tc.want {
			t.Errorf("host %s (seen %s): upstream got X-Subscription-Token=%q, want %q", tc.host, h, hdr, tc.want)
		}
	}
}

func TestOpenCodeGoRefreshPublishesAfterStore(t *testing.T) {
	const host = "opencode.ai"
	const tokenPath = "/console/auth/device/token"
	l := refreshLogin("https://" + host + tokenPath)
	l.Hosts = []string{host + "/inference/go/"}
	l.Headers = []string{"X-Goog-Api-Key"}
	l.ExactHost, l.RefreshJSON = true, true
	headers := make(chan http.Header, 8)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenPath {
			var body map[string]string
			if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&body) != nil ||
				body["refresh_token"] != realRefresh || body["client_id"] != "opencode-cli" || body["grant_type"] != "refresh_token" {
				t.Error("unexpected OpenCode refresh request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"access_token":"rotated-access","refresh_token":"rotated-refresh","expires_in":86400}`))
			return
		}
		headers <- r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	p, client := proxied(t, Table{Grants: map[string][]string{"box": {"agent"}}, Logins: []Login{l}}, upstream, host)
	defer p.Shutdown()
	save := make(chan struct{})
	var allow sync.Once
	defer allow.Do(func() { close(save) })
	stored := make(chan error, 1)
	calls := 0
	p.Refreshed = func(ctx context.Context, _ string, changes []Change, _ time.Time) error {
		calls++
		if calls == 1 {
			return io.ErrUnexpectedEOF
		}
		select {
		case <-save:
		case <-ctx.Done():
			return ctx.Err()
		}
		updated := l
		updated.Secrets = ApplyChanges(l.Secrets, changes)
		if !slices.ContainsFunc(updated.Secrets, func(s Secret) bool { return s.Key == "refreshtoken" && s.Real == "rotated-refresh" }) {
			t.Error("storage did not receive the rotated refresh token")
		}
		stored <- nil
		return nil
	}
	request := func(path, token string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "https://"+host+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		ph := l.Secrets[0].Placeholders[0]
		req.Header.Set("Authorization", "Bearer "+ph)
		req.Header.Set("X-Api-Key", ph)
		req.Header.Set("X-Goog-Api-Key", ph)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		got := <-headers
		if got.Get("Authorization") != "Bearer "+token || got.Get("X-Api-Key") != token || got.Get("X-Goog-Api-Key") != token {
			t.Fatalf("wrong upstream credential on %s", path)
		}
	}
	if _, err := p.ProactiveRefresh(t.Context(), l.Name, "opencode-cli", "", p.transport); err != nil {
		t.Fatal(err)
	}
	request("/inference/go/google/v1/models", l.Secrets[0].Real)
	request("/inference/openai/v1/responses", l.Secrets[0].Placeholders[0])
	allow.Do(func() { close(save) })
	select {
	case err := <-stored:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rotated credentials were never stored")
	}
	// The proxy has them without waiting for the server's next table.
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if sec, _ := p.allLogins()[0].refreshSecret(); sec.Real == "rotated-refresh" {
			break
		}
	}
	request("/inference/go/google/v1/models", "rotated-access")
}

// Only a refusal of the sign-in still in use ends it, and a spent refresh token
// is always replaced.
func TestOpenCodeGoRefreshAnswers(t *testing.T) {
	const host, tokenPath = "opencode.ai", "/console/auth/device/token"
	l := refreshLogin("https://" + host + tokenPath)
	l.RefreshJSON = true
	other := l
	other.Secrets = slices.Clone(l.Secrets)
	for i := range other.Secrets {
		other.Secrets[i].Real += "-other"
	}
	for _, tc := range []struct {
		name, answer    string
		status          int
		switched        bool
		revoked, stored bool
	}{
		{"refused", `{"error":"invalid_grant"}`, 400, false, true, false},
		{"refused after a switch", `{"error":"invalid_grant"}`, 400, true, false, false},
		{"temporary", `{"error":"temporarily_unavailable"}`, 400, false, false, false},
		{"no expiry", `{"access_token":"new-access","refresh_token":"new-refresh"}`, 200, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p *Proxy
			table := Table{Grants: map[string][]string{"box": {"agent"}}, Logins: []Login{l}}
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.switched {
					p.mu.Lock()
					next := p.table
					p.mu.Unlock()
					next.Logins = []Login{other}
					if err := p.Set(next); err != nil {
						t.Error(err)
					}
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.answer)
			}))
			defer upstream.Close()
			p, _ = proxied(t, table, upstream, host)
			defer p.Shutdown()
			revoked, stored := false, false
			p.Revoked = func(string) { revoked = true }
			p.Refreshed = func(_ context.Context, _ string, changes []Change, expiresAt time.Time) error {
				stored = slices.ContainsFunc(changes, func(c Change) bool { return c.New == "new-refresh" }) && time.Until(expiresAt) > time.Hour
				return nil
			}
			p.ProactiveRefresh(t.Context(), l.Name, "opencode-cli", "", p.transport)
			if revoked != tc.revoked || stored != tc.stored {
				t.Fatalf("revoked %v, stored %v", revoked, stored)
			}
		})
	}
}
