package keys

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sync/singleflight"
)

func NewCA() (cert, key []byte, err error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "Hutch keys proxy"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(20, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return nil, nil, err
	}
	kb, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), nil
}

type Proxy struct {
	// Refreshed stores a refresh's new real values and placeholders, and the
	// expiry the provider gave them (zero if it gave none). Writes are retried
	// in refresh order; the server pushes the new table with Set.
	Refreshed func(ctx context.Context, login string, changes []Change, expiresAt time.Time) error
	Lead      Lead
	// Revoked is told of a login whose refresh the provider refused outright
	// (invalid_grant): it needs hutch login.
	Revoked func(login string)
	// RefreshInjected refreshes an injected (MCP OAuth) login on a 401 and
	// returns its new real access token.
	RefreshInjected func(ctx context.Context, login string) (string, error)

	mu            sync.Mutex
	table         Table
	ca            *tls.Certificate
	caCert        *x509.Certificate
	certs         map[string]*tls.Certificate
	certGroup     singleflight.Group
	listeners     map[string]net.Listener
	listen        func(ns, addr string) (net.Listener, error)
	listenerBoxes map[string]string
	refreshes     map[string]*refreshState
	transport     *http.Transport
	// pending holds refreshes not yet in a table from the server, by login: they
	// stay applied over whatever older table arrives until it has them.
	pending    map[string][]pendingChange
	identities map[[2]string]Token // from the lead, by box and host
	// busy counts refreshes gone upstream and not yet stored; draining refuses
	// new ones (a handover).
	busy     int
	draining bool
	stopOnce sync.Once
	stopCh   chan struct{}
	usage    usageTracker
	upgrades map[*upgrade]struct{}
}

// upgrade is an open WebSocket made with a login. Its headers were set once, at
// the handshake, so it stays on the account they named.
type upgrade struct {
	login   string
	headers map[string]string
	close   context.CancelFunc
}

type pendingChange struct {
	Change
	source string
}

type refreshState struct {
	view string
	sync.Mutex
	at      time.Time
	answer  RefreshAnswer
	refresh string // the real refresh token it left current
	storeMu sync.Mutex
	queue   []storeCall
}

// storeCall is one refresh's store, kept in order until the server has it.
type storeCall struct {
	login     Login
	changes   []Change
	expiresAt time.Time
}

func NewProxy() *Proxy {
	p := &Proxy{
		certs:         map[string]*tls.Certificate{},
		listeners:     map[string]net.Listener{},
		listen:        listenIn,
		listenerBoxes: map[string]string{},
		refreshes:     map[string]*refreshState{},
		pending:       map[string][]pendingChange{},
		identities:    map[[2]string]Token{},
		upgrades:      map[*upgrade]struct{}{},
		stopCh:        make(chan struct{}),
	}
	p.transport = &http.Transport{
		DialContext:         dialer(nil),
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
	}
	return p
}

func (p *Proxy) Set(t Table) error {
	if len(t.IdentitySeed) != 0 && len(t.IdentitySeed) != ed25519.SeedSize {
		return fmt.Errorf("keys proxy: invalid identity seed")
	}
	var ca *tls.Certificate
	if len(t.CAKey) > 0 {
		pair, err := tls.X509KeyPair(t.CACert, t.CAKey)
		if err != nil {
			return fmt.Errorf("keys proxy CA: %w", err)
		}
		ca = &pair
	}
	block, _ := pem.Decode(t.CACert)
	if block == nil {
		return errors.New("keys proxy CA: no certificate")
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.caCert == nil || !p.caCert.Equal(caCert) {
		p.certs = map[string]*tls.Certificate{}
	}
	p.table, p.ca, p.caCert = t, ca, caCert
	p.applyPending()
	p.closeSwitched()
	return nil
}

// trackUpgrade is ctx for a WebSocket made with l, ended when l moves to another
// account. done forgets it.
func (p *Proxy) trackUpgrade(ctx context.Context, l Login) (_ context.Context, done func()) {
	ctx, cancel := context.WithCancel(ctx)
	u := &upgrade{login: l.Name, headers: l.SetHeaders, close: cancel}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.upgrades[u] = struct{}{}
	p.closeSwitched() // l may have moved since it was read
	return ctx, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.upgrades, u)
		cancel()
	}
}

// closeSwitched closes the WebSockets whose login is now on another account; the
// agent reconnects on that one. A token refresh leaves them open. Called with mu held.
func (p *Proxy) closeSwitched() {
	for u := range p.upgrades {
		i := slices.IndexFunc(p.table.Logins, func(l Login) bool { return l.Name == u.login })
		if i >= 0 && !maps.Equal(p.table.Logins[i].SetHeaders, u.headers) {
			u.close()
		}
	}
}

func (p *Proxy) applyPending() {
	for name, changes := range p.pending {
		latest := map[string]Change{}
		for _, c := range changes {
			latest[c.Key] = c.Change
		}
		confirmed := true
		for i, l := range p.table.Logins {
			if l.refreshName() != name {
				continue
			}
			loginConfirmed := true
			for _, c := range latest {
				if !slices.ContainsFunc(l.Secrets, func(s Secret) bool { return s.Key == c.Key }) {
					continue
				}
				loginConfirmed = loginConfirmed && slices.ContainsFunc(l.Secrets, func(s Secret) bool { return s.Key == c.Key && s.Real == c.New })
			}
			if loginConfirmed {
				continue
			}
			confirmed = false
			for _, change := range changes {
				c := change.Change
				if change.source != l.Name {
					// Other views use the new real token with their own
					// placeholders, even if the source's account switches.
					if !slices.ContainsFunc(l.Secrets, func(sec Secret) bool { return sec.Key == c.Key }) {
						continue
					}
					c.Placeholder = ""
				}
				l.Secrets = ApplyChanges(l.Secrets, []Change{c})
			}
			p.table.Logins = slices.Clone(p.table.Logins)
			p.table.Logins[i] = l
		}
		if confirmed {
			delete(p.pending, name)
		}
	}
}

// addPending keeps refresh order across projections of an account.
func (p *Proxy) addPending(l Login, changes []Change) {
	name := l.refreshName()
	for _, c := range changes {
		p.pending[name] = append(p.pending[name], pendingChange{Change: c, source: l.Name})
	}
	p.applyPending()
}

// Open serves the proxy of box, whose network namespace is ns. allow lists the
// private targets (host:port) the box may reach; optional egress restricts
// outbound hosts when network.egress = "allowlist".
func (p *Proxy) Open(box, ns string, allow []string, egress ...EgressPolicy) error {
	var pol EgressPolicy
	if len(egress) > 0 {
		pol = egress[0]
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// A box opened again changes its policy: the old listener holds the port, and
	// its connections would go on under the old one.
	if old := p.listeners[ns]; old != nil {
		old.Close()
		delete(p.listeners, ns)
	}
	addr := net.JoinHostPort(Gateway, strconv.Itoa(Port))
	l, err := p.listen(ns, addr)
	// A process hutchd is starting holds a copy of the closed listener until it
	// execs, so the port can stay taken for a moment.
	for end := time.Now().Add(time.Second); errors.Is(err, syscall.EADDRINUSE) && time.Now().Before(end); {
		time.Sleep(2 * time.Millisecond)
		l, err = p.listen(ns, addr)
	}
	if err != nil {
		return fmt.Errorf("keys proxy for %s: %w", box, err)
	}
	closed, cancel := context.WithCancel(context.Background())
	h := &boxHandler{p: p, box: box, allow: allow, egress: pol, closed: closed, cut: cancel}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Minute, MaxHeaderBytes: maxHeaderBytes, ConnState: h.count}
	p.listeners[ns] = served{l, srv}
	p.listenerBoxes[ns] = box
	go srv.Serve(l)
	return nil
}

// Each connection a box holds to its proxy, and each header on it, costs the
// machine memory: a box gets so many and no more.
const (
	maxBoxConns    = 512
	maxHeaderBytes = 64 << 10
)

// count closes a box's connections past its share. A hijacked one is counted
// until its handler, which carries it, returns.
func (h *boxHandler) count(c net.Conn, state http.ConnState) {
	switch state {
	case http.StateNew:
		if h.conns.Add(1) > maxBoxConns {
			c.Close()
		}
	case http.StateClosed:
		h.conns.Add(-1)
	case http.StateActive, http.StateIdle, http.StateHijacked:
	}
}

type served struct {
	net.Listener
	srv *http.Server
}

func (s served) Close() error {
	// The listener first: the server only closes it once Serve has started.
	err := s.Listener.Close()
	s.srv.Close()
	// The server forgets a connection once it hands it over to a tunnel.
	s.srv.Handler.(*boxHandler).cut()
	return err
}

func (p *Proxy) Close(ns string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if l := p.listeners[ns]; l != nil {
		l.Close()
		delete(p.listeners, ns)
	}
	if box, ok := p.listenerBoxes[ns]; ok {
		delete(p.listenerBoxes, ns)
		for k := range p.identities {
			if k[0] == box {
				delete(p.identities, k)
			}
		}
	}
}

func (p *Proxy) Shutdown() {
	p.stopOnce.Do(func() {
		if p.stopCh != nil {
			close(p.stopCh)
		}
	})
	p.mu.Lock()
	for ns, l := range p.listeners {
		l.Close()
		delete(p.listeners, ns)
		delete(p.listenerBoxes, ns)
	}
	clear(p.identities)
	p.mu.Unlock()
	if p.transport != nil {
		p.transport.CloseIdleConnections()
	}
}

func (p *Proxy) logins(box string) ([]Login, time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Login
	for _, l := range p.table.Logins {
		if Granted(p.table.Grants[box], l.Adapter) {
			out = append(out, l)
		}
	}
	return out, p.table.Reuse
}

// Hosts lists the hosts box reaches through its logins, whatever its egress
// mode: each a name, with its port when that isn't 443.
func (p *Proxy) Hosts(box string) []string {
	out := []string{}
	logins, _ := p.logins(box)
	for _, l := range logins {
		for _, target := range l.Hosts {
			host, port, _ := splitTarget(target)
			if port != "443" {
				host = net.JoinHostPort(host, port)
			}
			out = append(out, host)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

type boxHandler struct {
	p      *Proxy
	box    string
	allow  []string
	egress EgressPolicy
	closed context.Context // done when this policy's listener is closed
	cut    context.CancelFunc
	conns  atomic.Int32
}

func (h *boxHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		http.Error(w, "the Hutch keys proxy takes HTTPS (CONNECT) only", http.StatusMethodNotAllowed)
		return
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	host = strings.ToLower(host)
	logins, _ := h.p.logins(h.box)
	var mine []Login
	for _, l := range logins {
		if l.ForTarget(host, port) {
			mine = append(mine, l)
		}
	}
	if !h.egress.AllowsHost(host, port, h.allow, len(mine) > 0) {
		http.Error(w, fmt.Sprintf("egress to %q is blocked by network.egress = %s", host, h.egress.Mode), http.StatusForbidden)
		return
	}
	var up net.Conn
	if len(mine) == 0 && !(port == "443" && h.p.identifies(h.box, host)) {
		if up, err = dialer(h.allow)(r.Context(), "tcp", r.Host); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
	}
	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		if up != nil {
			up.Close()
		}
		return
	}
	defer h.conns.Add(-1)
	defer context.AfterFunc(h.closed, func() {
		conn.Close()
		if up != nil {
			up.Close()
		}
	})()
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		conn.Close()
		if up != nil {
			up.Close()
		}
		return
	}
	in := buffered(conn, buf)
	if up != nil {
		if err := tunnel(in, up, h.egress.tunnelName(host, port, h.allow)); err != nil {
			log.Printf("keys proxy: %s: cut the tunnel to %s: %v", h.box, r.Host, err)
		}
		return
	}
	h.p.intercept(in, h.box, host, r.Host, h.allow)
}

// buffered keeps what the server read past the CONNECT request.
func buffered(conn net.Conn, buf *bufio.ReadWriter) net.Conn {
	n := buf.Reader.Buffered()
	if n == 0 {
		return conn
	}
	b, _ := buf.Reader.Peek(n)
	return &prefixConn{Conn: conn, r: io.MultiReader(bytes.NewReader(bytes.Clone(b)), conn)}
}

// tunnel copies both ways. With a name, nothing of conn's reaches up unless
// namedFor passes it, and its error is returned.
func tunnel(conn, up net.Conn, name string) error {
	defer conn.Close()
	defer up.Close()
	refused := make(chan error, 1)
	go func() {
		var from io.Reader = conn
		if name != "" {
			var err error
			if from, err = namedFor(conn, name); err != nil {
				refused <- err
				conn.Close()
				up.Close()
				return
			}
		}
		io.Copy(up, from)
		if c, ok := up.(interface{ CloseWrite() error }); ok {
			c.CloseWrite()
		}
	}()
	io.Copy(conn, up)
	select {
	case err := <-refused:
		return err
	default:
		return nil
	}
}

func (p *Proxy) intercept(conn net.Conn, box, host, hostport string, allow []string) {
	_, port, _ := net.SplitHostPort(hostport)
	tc := tls.Server(conn, &tls.Config{
		NextProtos:     []string{"http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) { return p.cert(hello.Context(), host) },
	})
	if err := tc.Handshake(); err != nil {
		log.Printf("keys proxy: %s: TLS with %s: %v (does the box trust the machine's CA?)", box, host, err)
		conn.Close()
		return
	}
	transport := p.transport
	if len(allow) > 0 {
		transport = p.transport.Clone()
		transport.DialContext = dialer(allow)
		defer transport.CloseIdleConnections()
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "https", hostport, strings.TrimSuffix(hostport, ":443")
			// Ask for identity and also decode supported encodings in the
			// response filter, including when a server ignores this request.
			r.Out.Header.Set("Accept-Encoding", "identity")
			r.Out.Header.Del("Sec-WebSocket-Extensions")
		},
		ModifyResponse: func(resp *http.Response) error {
			// Keep the values actually sent too: the table can rotate before
			// this response arrives.
			scrub, _ := resp.Request.Context().Value(responseScrubberKey{}).(*scrubber)
			if scrub == nil {
				scrub = scrubberOf(nil)
			}
			scrub.include(p.allLogins())
			if err := scrub.response(resp); err != nil {
				return err
			}
			if resp.StatusCode == http.StatusSwitchingProtocols {
				// The scrubbed body is the upgraded connection, not a body of unknown
				// length: written to the box with ContentLength -1, the 101 would get
				// "Connection: close" beside "Connection: Upgrade", which WebSocket
				// clients refuse.
				resp.ContentLength, resp.Close = 0, false
			}
			if login, _ := resp.Request.Context().Value(requestLoginKey{}).(string); login != "" {
				p.usage.recordRequest(box, login, resp.StatusCode >= 400)
				ct := strings.ToLower(resp.Header.Get("Content-Type"))
				if resp.Body != nil && resp.StatusCode < 400 && (strings.Contains(ct, "application/json") || strings.Contains(ct, "text/event-stream")) {
					resp.Body = &usageTapReader{rc: resp.Body, box: box, login: login, track: &p.usage}
				}
			}
			return nil
		},
		Transport:     transport,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Credentials go to the host the box connected to, never another one
		// behind the same address.
		if rh, rp, err := net.SplitHostPort(r.Host); (err == nil && (!strings.EqualFold(rh, host) || rp != port)) || (err != nil && (!strings.EqualFold(r.Host, host) || port != "443")) {
			http.Error(w, "the Host header must name the host the connection is to", http.StatusMisdirectedRequest)
			return
		}
		// A keep-alive connection must see rotations and revoked grants too.
		current, reuse := p.logins(box)
		var logins []Login
		for _, l := range current {
			if l.ForRequest(host, port, r.URL.EscapedPath()) {
				logins = append(logins, l)
			}
		}
		// Identity is for HTTPS on 443 only, so a service on another port of the
		// same host can't replay its token at the one it's for.
		if port != "443" {
			r.Header.Del(IdentityHeader)
		} else if err := p.addIdentity(r.Context(), r.Header, box, host, time.Now()); err != nil {
			http.Error(w, "could not sign the box's identity", http.StatusBadGateway)
			return
		}
		if l, body, ok := refreshRequest(r, host, port, logins); ok {
			p.refresh(w, r, box, hostport, l, body, reuse, transport)
			return
		}
		before := r.Header.Clone()
		matchedLogin := swapHeaders(r.Header, logins)
		setLoginHeaders(r.Header, logins, matchedLogin)
		injected, hasInject := pickInjectedLogin(logins, host, port, r.URL.EscapedPath())
		if hasInject {
			tok := injected.accessToken()
			r.Header.Set("Authorization", "Bearer "+tok)
			// Skip usage tracking so SSE streams aren't wrapped.
			matchedLogin = ""
		}
		scrub := scrubberOf(logins)
		scrub.sentHeaders(before, r.Header)
		reqCtx := context.WithValue(r.Context(), responseScrubberKey{}, scrub)
		if matchedLogin != "" {
			reqCtx = context.WithValue(reqCtx, requestLoginKey{}, matchedLogin)
			if r.Header.Get("Upgrade") != "" {
				i := slices.IndexFunc(logins, func(l Login) bool { return l.Name == matchedLogin })
				var done func()
				reqCtx, done = p.trackUpgrade(reqCtx, logins[i])
				defer done()
			}
		}
		if hasInject && p.RefreshInjected != nil && (r.Body == nil || r.GetBody != nil || r.ContentLength <= 1<<20) {
			p.serveInjectedWithRetry(w, r.WithContext(reqCtx), rp, injected)
			return
		}
		rp.ServeHTTP(w, r.WithContext(reqCtx))
	})
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Minute, MaxHeaderBytes: maxHeaderBytes}
	srv.Serve(&oneListener{c: tc, done: make(chan struct{})})
}

type responseScrubberKey struct{}
type requestLoginKey struct{}

// maxCerts bounds the certificate cache: login hosts include their subdomains,
// so a box could otherwise grow it without end.
const maxCerts = 1024

func (p *Proxy) cert(ctx context.Context, host string) (*tls.Certificate, error) {
	p.mu.Lock()
	c := p.certs[host]
	p.mu.Unlock()
	if c != nil && time.Until(c.Leaf.NotAfter) > time.Hour {
		return c, nil
	}
	ch := p.certGroup.DoChan(host, func() (any, error) {
		p.mu.Lock()
		c, caCert := p.certs[host], p.caCert
		p.mu.Unlock()
		if c != nil && time.Until(c.Leaf.NotAfter) > time.Hour {
			return c, nil
		}
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		pub, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
		if err != nil {
			return nil, err
		}
		signCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		var der []byte
		if p.Lead != nil {
			der, err = p.Lead.Cert(signCtx, host, pub)
		} else {
			der, err = p.SignCert(host, pub)
		}
		if err != nil {
			return nil, err
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		c = &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}
		p.mu.Lock()
		if len(p.certs) >= maxCerts {
			p.certs = map[string]*tls.Certificate{}
		}
		if p.caCert != nil && p.caCert.Equal(caCert) {
			p.certs[host] = c
		}
		p.mu.Unlock()
		return c, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*tls.Certificate), nil
	}
}

func realOf(logins []Login) map[string]string {
	m := map[string]string{}
	for _, l := range logins {
		for _, s := range l.Secrets {
			for _, ph := range s.Placeholders {
				m[ph] = s.Real
			}
		}
	}
	return m
}

func hasSwapPlaceholders(logins []Login) bool {
	for _, l := range logins {
		if l.Inject {
			continue
		}
		for _, s := range l.Secrets {
			for _, ph := range s.Placeholders {
				if ph != "" {
					return true
				}
			}
		}
	}
	return false
}

func pickInjectedLogin(logins []Login, host, port, path string) (Login, bool) {
	var best Login
	bestLen := -1
	for _, l := range logins {
		if !l.Inject || l.accessToken() == "" {
			continue
		}
		ok, plen := l.matchPrefix(host, port, path)
		if ok && plen > bestLen {
			best, bestLen = l, plen
		}
	}
	return best, bestLen >= 0
}

func (p *Proxy) serveInjectedWithRetry(w http.ResponseWriter, r *http.Request, rp *httputil.ReverseProxy, injected Login) {
	var bodyBytes []byte
	if r.Body != nil && r.GetBody == nil && r.ContentLength <= 1<<20 {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
		if err != nil || len(bodyBytes) > 1<<20 {
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(bodyBytes), r.Body))
			rp.ServeHTTP(w, r)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}
	rec := &unauthorizedCatcher{ResponseWriter: w}
	rp.ServeHTTP(rec, r)
	if !rec.caught401 {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), p.refreshTimeout())
	newTok, err := p.RefreshInjected(ctx, injected.Name)
	cancel()
	if err != nil || newTok == "" || newTok == injected.accessToken() {
		rec.flush()
		return
	}
	r2 := r.Clone(r.Context())
	if r.GetBody != nil {
		if b, gerr := r.GetBody(); gerr == nil {
			r2.Body = b
		}
	} else if bodyBytes != nil {
		r2.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}
	if scrub, _ := r2.Context().Value(responseScrubberKey{}).(*scrubber); scrub != nil {
		scrub.include([]Login{{Inject: true, Secrets: []Secret{{Key: Norm("access_token"), Real: newTok}}}})
	}
	r2.Header = r.Header.Clone()
	r2.Header.Set("Authorization", "Bearer "+newTok)
	rp.ServeHTTP(w, r2)
}

// unauthorizedCatcher holds back a 401 so the request can be retried with a
// refreshed token. It keeps its own headers until the status is known, so a
// held 401's headers never mix into the retry's response.
type unauthorizedCatcher struct {
	http.ResponseWriter
	header    http.Header
	buf       bytes.Buffer
	caught401 bool
	wroteHdr  bool
}

func (u *unauthorizedCatcher) Header() http.Header {
	if u.header == nil {
		u.header = http.Header{}
	}
	return u.header
}

func (u *unauthorizedCatcher) WriteHeader(code int) {
	if code == http.StatusUnauthorized {
		u.caught401 = true
		return
	}
	u.wroteHdr = true
	maps.Copy(u.ResponseWriter.Header(), u.Header())
	u.ResponseWriter.WriteHeader(code)
}

func (u *unauthorizedCatcher) Write(p []byte) (int, error) {
	if !u.wroteHdr && !u.caught401 {
		u.WriteHeader(http.StatusOK)
	}
	if u.caught401 {
		return u.buf.Write(p)
	}
	return u.ResponseWriter.Write(p)
}

func (u *unauthorizedCatcher) Flush() {
	if !u.caught401 {
		if f, ok := u.ResponseWriter.(http.Flusher); ok {
			f.Flush()
		}
	}
}

func (u *unauthorizedCatcher) flush() {
	if !u.caught401 {
		return
	}
	maps.Copy(u.ResponseWriter.Header(), u.Header())
	u.ResponseWriter.WriteHeader(http.StatusUnauthorized)
	_, _ = u.ResponseWriter.Write(u.buf.Bytes())
}

func isAuthHeader(name string, logins []Login) bool {
	for _, n := range AuthHeaders {
		if strings.EqualFold(name, n) {
			return true
		}
	}
	for _, l := range logins {
		for _, n := range l.Headers {
			if strings.EqualFold(name, n) {
				return true
			}
		}
	}
	return false
}

func replaceLoginsString(v string, logins []Login, lazySwaps *map[string]string) (string, string) {
	var matchedPh, matchedReal, matchedLogin string
	matches := 0
	for _, l := range logins {
		for _, s := range l.Secrets {
			for _, ph := range s.Placeholders {
				if ph == "" || !strings.Contains(v, ph) {
					continue
				}
				if matches == 0 {
					matchedPh, matchedReal, matchedLogin = ph, s.Real, l.Name
					matches = 1
				} else if ph != matchedPh {
					matches = 2
					break
				}
			}
			if matches > 1 {
				break
			}
		}
		if matches > 1 {
			break
		}
	}
	switch matches {
	case 0:
		return v, ""
	case 1:
		return strings.ReplaceAll(v, matchedPh, matchedReal), matchedLogin
	default:
		if *lazySwaps == nil {
			*lazySwaps = realOf(logins)
		}
		return string(Replace([]byte(v), *lazySwaps)), matchedLogin
	}
}

// swapHeaders replaces placeholders of logins in their auth headers, including
// inside Basic auth (git's), with their real values. Other headers keep
// placeholders, so a host that echoes them can't hand a real value back.
// It returns the name of the first matched login, if any.
func swapHeaders(h http.Header, logins []Login) string {
	if !hasSwapPlaceholders(logins) {
		return ""
	}
	var lazySwaps map[string]string
	var matched string
	for k, vs := range h {
		if !isAuthHeader(k, logins) {
			continue
		}
		for i, v := range vs {
			var hit string
			v, hit = replaceLoginsString(v, logins, &lazySwaps)
			if matched == "" && hit != "" {
				matched = hit
			}
			if scheme, b, ok := strings.Cut(v, " "); ok && strings.EqualFold(scheme, "Basic") {
				if raw, err := base64.StdEncoding.DecodeString(b); err == nil {
					rawStr := string(raw)
					if replaced, bhit := replaceLoginsString(rawStr, logins, &lazySwaps); replaced != rawStr {
						v = "Basic " + base64.StdEncoding.EncodeToString([]byte(replaced))
						if matched == "" && bhit != "" {
							matched = bhit
						}
					}
				}
			}
			h[k][i] = v
		}
	}
	return matched
}

func setLoginHeaders(h http.Header, logins []Login, name string) {
	if name == "" {
		return
	}
	for _, l := range logins {
		if l.Name != name {
			continue
		}
		for k, v := range l.SetHeaders {
			if h.Get(k) != "" {
				h.Set(k, v)
			}
		}
		return
	}
}

// refreshRequest recognises an OAuth 2 refresh (grant_type=refresh_token) to a
// login's token URL whose refresh token is that login's refresh-token
// placeholder. It leaves r's body readable.
func refreshRequest(r *http.Request, host, port string, logins []Login) (Login, []byte, bool) {
	ct := r.Header.Get("Content-Type")
	if r.Method != http.MethodPost || !strings.Contains(ct, "json") && !strings.Contains(ct, "form") {
		return Login{}, nil, false
	}
	var candidates []Login
	for _, l := range logins {
		u, err := url.Parse(l.TokenURL)
		if err != nil || !l.Refreshes() || l.RefreshJSON || u.Scheme != "https" || !strings.EqualFold(u.Hostname(), host) || cmp.Or(u.Port(), "443") != port || u.Path != r.URL.Path {
			continue
		}
		candidates = append(candidates, l)
	}
	if len(candidates) == 0 {
		return Login{}, nil, false
	}
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
	if err != nil || len(body) > limit {
		return Login{}, nil, false
	}
	fields := map[string]string{}
	if strings.Contains(ct, "json") {
		var m map[string]any
		json.Unmarshal(body, &m)
		for k, v := range m {
			if s, ok := v.(string); ok {
				fields[k] = s
			}
		}
	} else if q, err := url.ParseQuery(string(body)); err == nil {
		for k := range q {
			fields[k] = q.Get(k)
		}
	}
	if fields["grant_type"] != "refresh_token" {
		return Login{}, nil, false
	}
	for _, l := range candidates {
		if sec, ok := l.refreshSecret(); ok && slices.Contains(sec.Placeholders, fields["refresh_token"]) {
			return l, body, true
		}
	}
	return Login{}, nil, false
}

// refresh answers a box's token refresh for login l. A worker's proxy has the
// lead perform it, so two machines never race a rotating refresh token.
func (p *Proxy) refresh(w http.ResponseWriter, r *http.Request, box, hostport string, l Login, body []byte, reuse time.Duration, transport *http.Transport) {
	var a RefreshAnswer
	var err error
	if p.Lead != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), p.refreshTimeout())
		a, err = p.Lead.Refresh(ctx, RefreshCall{Box: box, Login: l.Name, HostPort: hostport, URI: r.URL.RequestURI(), Header: r.Header, Body: body})
		cancel()
		if err == nil && len(a.Changes) > 0 {
			p.mu.Lock()
			p.addPending(l, a.Changes)
			p.mu.Unlock()
		}
	} else {
		a, err = p.refreshed(r.Context(), box, hostport, l, r, body, reuse, transport)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	copyHeader(w.Header(), a.Header)
	w.WriteHeader(a.Status)
	w.Write(a.Body)
}

// refreshed performs a refresh for login l, one at a time per login: within
// reuse of the last one it answers from that; otherwise it refreshes the real
// login upstream, has the new values stored, and answers with placeholders.
func (p *Proxy) refreshed(ctx context.Context, box, hostport string, l Login, r *http.Request, body []byte, reuse time.Duration, transport *http.Transport) (RefreshAnswer, error) {
	p.mu.Lock()
	st := p.refreshes[l.refreshName()]
	if st == nil {
		st = &refreshState{}
		p.refreshes[l.refreshName()] = st
	}
	p.mu.Unlock()
	st.Lock()
	defer st.Unlock()

	// Another box's refresh may have changed the login while this one waited.
	found := false
	for _, x := range p.allLogins() {
		if x.Name == l.Name && x.refreshName() == l.refreshName() {
			l = x
			found = true
			break
		}
	}
	if !found {
		return RefreshAnswer{}, fmt.Errorf("login %q was removed", l.Name)
	}
	sec, _ := l.refreshSecret()
	current := sec.Real
	if st.view == l.Name && st.answer.Body != nil && time.Since(st.at) < reuse && st.refresh == current {
		return st.answer, nil
	}
	done, err := p.Refreshing()
	if err != nil {
		return RefreshAnswer{}, err
	}
	defer done()
	// Only the refresh token becomes real, as sent (JSON or form-encoded).
	swaps := map[string]string{}
	for _, ph := range sec.Placeholders {
		swaps[ph] = sec.Real
		swaps[url.QueryEscape(ph)] = url.QueryEscape(sec.Real)
	}
	// Once sent, the provider may rotate the refresh token: the answer must be
	// read and kept whatever the box does meanwhile.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.refreshTimeout())
	defer cancel()
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+hostport+r.URL.RequestURI(), bytes.NewReader(Replace(body, swaps)))
	if err != nil {
		return RefreshAnswer{}, err
	}
	out.Header = r.Header.Clone()
	out.Header.Set("Accept-Encoding", "identity")
	out.Header.Del("Content-Length")
	out.Host = strings.TrimSuffix(hostport, ":443")
	swapHeaders(out.Header, []Login{l})
	resp, err := transport.RoundTrip(out)
	if err != nil {
		return RefreshAnswer{}, err
	}
	defer resp.Body.Close()
	decoded, err := decodedResponse(resp)
	if err != nil {
		return RefreshAnswer{}, err
	}
	defer decoded.Close()
	data, err := io.ReadAll(io.LimitReader(decoded, (1<<20)+1))
	if err != nil {
		return RefreshAnswer{}, err
	}
	if len(data) > 1<<20 {
		return RefreshAnswer{}, errors.New("upstream refresh response is too large")
	}
	var m map[string]any
	if resp.StatusCode != http.StatusOK || json.Unmarshal(data, &m) != nil {
		// A refused refresh (a revoked login) reaches the box, without real
		// values, and the agent asks to log in again.
		log.Printf("keys proxy: %s's refresh for %s refused upstream (%d): hutch login %s", l.Name, box, resp.StatusCode, l.Adapter)
		p.refused(l, sec.Real, data)
		scrub := scrubberOf(append([]Login{l}, p.allLogins()...))
		h := http.Header{}
		copyHeader(h, resp.Header)
		scrub.header(h)
		return RefreshAnswer{Status: resp.StatusCode, Header: h, Body: scrub.bytes(data)}, nil
	}
	expiresAt, hasExpiry := responseExpiry(m)
	changes := Placeholdered(m, l)
	if len(changes) > 0 || hasExpiry {
		p.keep(ctx, st, l, changes, expiresAt)
	}
	log.Printf("keys proxy: refreshed %s's login for %s", l.Name, box)
	data, _ = json.Marshal(m)
	// Extra response fields can repeat old or newly issued values. Include
	// both generations, after substituting the top-level OAuth token fields.
	scrub := scrubberOf(append([]Login{l, {Secrets: ApplyChanges(l.Secrets, changes)}}, p.allLogins()...))
	data, _ = ReplaceFile("refresh.json", data, scrub.reals)
	st.at, st.refresh, st.view = time.Now(), current, l.Name
	for _, c := range changes {
		if c.Key == Norm("refresh_token") {
			st.refresh = c.New
		}
	}
	st.answer = RefreshAnswer{Status: resp.StatusCode, Header: http.Header{"Content-Type": {resp.Header.Get("Content-Type")}}, Body: data, Changes: changes}
	return st.answer, nil
}

// ProactiveRefresh refreshes loginName's OAuth token ahead of expiry on the
// lead, sharing the same per-login single-flight lock as reactive box refreshes
// so a proactive refresh can never race a rotating refresh token.
func (p *Proxy) ProactiveRefresh(ctx context.Context, loginName, clientID, clientSecret string, transport http.RoundTripper) (time.Time, error) {
	if p.Lead != nil {
		return time.Time{}, errors.New("proactive refresh runs on the lead only")
	}
	p.mu.Lock()
	i := slices.IndexFunc(p.table.Logins, func(l Login) bool { return l.Name == loginName })
	if i < 0 {
		p.mu.Unlock()
		return time.Time{}, fmt.Errorf("login %q not found", loginName)
	}
	name := p.table.Logins[i].refreshName()
	st := p.refreshes[name]
	if st == nil {
		st = &refreshState{}
		p.refreshes[name] = st
	}
	p.mu.Unlock()
	st.Lock()
	defer st.Unlock()

	var l Login
	found := false
	for _, x := range p.allLogins() {
		if x.Name == loginName && x.refreshName() == name {
			l = x
			found = true
			break
		}
	}
	if !found {
		return time.Time{}, fmt.Errorf("login %q not found", loginName)
	}
	if !l.Refreshes() {
		return time.Time{}, fmt.Errorf("login %q has no token_url", loginName)
	}
	if l.RefreshJSON {
		st.storeMu.Lock()
		pending := len(st.queue) != 0
		st.storeMu.Unlock()
		if pending {
			return time.Time{}, errors.New("waiting to store rotated OAuth tokens")
		}
	}
	sec, ok := l.refreshSecret()
	if !ok || sec.Real == "" {
		return time.Time{}, fmt.Errorf("login %q has no refresh_token", loginName)
	}
	done, err := p.Refreshing()
	if err != nil {
		return time.Time{}, err
	}
	defer done()

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {sec.Real},
	}
	if clientID != "" {
		form.Set("client_id", clientID)
	}
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.refreshTimeout())
	defer cancel()
	body, contentType := form.Encode(), "application/x-www-form-urlencoded"
	if l.RefreshJSON {
		fields := map[string]string{}
		for k := range form {
			fields[k] = form.Get(k)
		}
		data, _ := json.Marshal(fields)
		body, contentType = string(data), "application/json"
	}
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, l.TokenURL, strings.NewReader(body))
	if err != nil {
		return time.Time{}, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	rt := transport
	if rt == nil {
		rt = p.transport
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return time.Time{}, err
	}
	defer resp.Body.Close()
	decoded, err := decodedResponse(resp)
	if err != nil {
		return time.Time{}, err
	}
	defer decoded.Close()
	data, err := io.ReadAll(io.LimitReader(decoded, (1<<20)+1))
	if err != nil {
		return time.Time{}, err
	}
	if len(data) > 1<<20 {
		return time.Time{}, errors.New("upstream refresh response is too large")
	}
	var m map[string]any
	if resp.StatusCode != http.StatusOK || json.Unmarshal(data, &m) != nil {
		p.refused(l, sec.Real, data)
		return time.Time{}, fmt.Errorf("upstream refresh returned %d", resp.StatusCode)
	}
	expiresAt, hasExpiry := responseExpiry(m)
	if l.RefreshJSON && expiresAt.IsZero() {
		// The old refresh token is spent: keep the new one, and refresh again in a day.
		expiresAt, hasExpiry = time.Now().UTC().Add(24*time.Hour), true
	}
	changes := Placeholdered(m, l)
	if l.RefreshJSON && len(changes) == 0 {
		return time.Time{}, errors.New("the refresh answered without tokens")
	}
	if len(changes) > 0 || hasExpiry {
		p.keep(rctx, st, l, changes, expiresAt)
	}
	st.at, st.refresh, st.view, st.answer = time.Now(), sec.Real, l.Name, RefreshAnswer{}
	for _, c := range changes {
		if c.Key == Norm("refresh_token") {
			st.refresh = c.New
		}
	}
	return expiresAt, nil
}

// refused reports that l's provider ended its sign-in, unless l has another
// refresh token by now: another account, or a new sign-in.
func (p *Proxy) refused(l Login, sent string, answer []byte) {
	if p.Revoked == nil || !bytes.Contains(answer, []byte("invalid_grant")) {
		return
	}
	for _, x := range p.allLogins() {
		if sec, _ := x.refreshSecret(); x.Name == l.Name && sec.Real == sent {
			p.Revoked(l.Name)
			return
		}
	}
}

// responseExpiry reads an OAuth token response's expires_in, and reports
// whether the response named an expiry at all.
func responseExpiry(m map[string]any) (time.Time, bool) {
	v, ok := m["expires_in"]
	if !ok {
		return time.Time{}, false
	}
	secs, ok := v.(float64)
	if !ok || secs <= 0 {
		return time.Time{}, true
	}
	return time.Now().UTC().Add(time.Duration(secs) * time.Second), true
}

// keep saves a refresh before its tokens are used. The provider has ended the
// old one, so a refresh that can't be saved is used all the same.
func (p *Proxy) keep(ctx context.Context, st *refreshState, l Login, changes []Change, expiresAt time.Time) {
	st.storeMu.Lock()
	saved := len(st.queue) == 0
	st.storeMu.Unlock()
	if saved && p.Refreshed != nil {
		if err := p.Refreshed(ctx, l.refreshStoreName(), changes, expiresAt); err != nil {
			log.Printf("keys proxy: store %s's refresh: %v", l.Name, err)
			saved = false
		}
	}
	p.mu.Lock()
	if saved || !l.RefreshJSON {
		p.addPending(l, changes)
	}
	if !saved {
		p.busy++
	}
	p.mu.Unlock()
	if !saved {
		p.queueStore(st, l, changes, expiresAt)
	}
}

// queueStore preserves refresh order while allowing the box to use the new
// tokens immediately. An unavailable store must not let a later refresh overtake
// the one whose tokens it used.
func (p *Proxy) queueStore(st *refreshState, l Login, changes []Change, expiresAt time.Time) {
	st.storeMu.Lock()
	defer st.storeMu.Unlock()
	st.queue = append(st.queue, storeCall{login: l, changes: changes, expiresAt: expiresAt})
	if len(st.queue) != 1 {
		return
	}
	go func() {
		for {
			st.storeMu.Lock()
			call := st.queue[0]
			st.storeMu.Unlock()
			p.store(call.login.refreshStoreName(), call)
			if call.login.RefreshJSON {
				p.mu.Lock()
				p.addPending(call.login, call.changes)
				p.mu.Unlock()
			}
			p.done()
			st.storeMu.Lock()
			st.queue[0] = storeCall{}
			st.queue = st.queue[1:]
			done := len(st.queue) == 0
			st.storeMu.Unlock()
			if done {
				return
			}
		}
	}()
}

// store has the server keep a refresh, retrying until it does: the proxy holds
// the new values meanwhile, and they're the only working ones.
func (p *Proxy) store(name string, call storeCall) {
	for wait := time.Second; ; wait = min(2*wait, time.Minute) {
		select {
		case <-p.stopCh:
			return
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), p.refreshTimeout())
		var stopDone chan struct{}
		if p.stopCh != nil {
			stopDone = make(chan struct{})
			go func() {
				select {
				case <-p.stopCh:
					cancel()
				case <-stopDone:
				}
			}()
		}
		err := p.Refreshed(ctx, name, call.changes, call.expiresAt)
		if stopDone != nil {
			close(stopDone)
		}
		cancel()
		if err == nil {
			return
		}
		log.Printf("keys proxy: store %s's refresh (trying again in %s): %v", name, wait, err)
		timer := time.NewTimer(wait)
		select {
		case <-p.stopCh:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (p *Proxy) refreshTimeout() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cmp.Or(p.table.RefreshTimeout, time.Minute)
}

func (p *Proxy) allLogins() []Login {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.table.Logins
}

// Placeholdered puts placeholders in a token response in place of every token in
// it, and returns how login l's secrets change.
func Placeholdered(m map[string]any, l Login) []Change {
	var changes []Change
	for k, v := range m {
		nw, ok := v.(string)
		if !ok || nw == "" || !strings.HasSuffix(Norm(k), "token") {
			continue
		}
		c := Change{Key: Norm(k), New: nw}
		for _, s := range l.Secrets {
			if s.Key == c.Key {
				c.Old = s.Real
				if len(s.Placeholders) > 0 {
					c.Placeholder = s.Placeholders[0]
				}
			}
		}
		// A JWT's placeholder carries its claims, so a new JWT gets a new one;
		// other values keep theirs, so every box's copy stays current.
		if c.Placeholder == "" || c.Old != nw && IsJWT(nw) {
			c.Placeholder = Placeholder(nw)
		}
		m[k] = c.Placeholder
		if c.Old != nw {
			changes = append(changes, c)
		}
	}
	return changes
}

func copyHeader(dst, src http.Header) {
	for k, vs := range src {
		if k == "Content-Length" || k == "Content-Encoding" || k == "Transfer-Encoding" {
			continue
		}
		dst[k] = append([]string(nil), vs...)
	}
}

// PublicDial connects only to public addresses: never to the machine, private
// or link-local networks, metadata services, or loopback. For connections to
// endpoints that someone other than the operator could name.
var PublicDial = dialer(nil)

// dialer connects for a box: never to the machine itself, private or link-local
// networks, or loopback, unless allow names the target (host:port).
func dialer(allow []string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := &net.Dialer{Timeout: 30 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil || NeverAllowed(ip) {
				return fmt.Errorf("%s is not reachable from a box", address)
			}
			if !Blocked(ip) {
				return nil
			}
			if len(allow) > 0 && isAllowedTarget(ctx, ip, port, allow) {
				return nil
			}
			return fmt.Errorf("%s is not reachable from a box", address)
		}}
		return d.DialContext(ctx, network, addr)
	}
}

func isAllowedTarget(ctx context.Context, targetIP net.IP, targetPort string, allow []string) bool {
	for _, a := range allow {
		host, port, err := net.SplitHostPort(a)
		if err != nil || port != targetPort {
			continue
		}
		if parsed := net.ParseIP(host); parsed != nil {
			if parsed.Equal(targetIP) {
				return true
			}
			continue
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			continue
		}
		for _, ip := range ips {
			if ip.IP.Equal(targetIP) {
				return true
			}
		}
	}
	return false
}

// Azure's WireServer: a public address that hands its VM certificates and the
// protected settings of its extensions to whoever on it asks.
var wireServer = netip.MustParseAddr("168.63.129.16")

var privatePrefixes = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
}

type hostAddrsSnapshot struct {
	at    time.Time
	addrs map[netip.Addr]struct{}
}

var (
	hostAddrsCache atomic.Pointer[hostAddrsSnapshot]
	hostAddrsMu    sync.Mutex
)

func isHostAddr(addr netip.Addr) bool {
	now := time.Now()
	snap := hostAddrsCache.Load()
	if snap == nil || now.Sub(snap.at) >= 2*time.Second {
		hostAddrsMu.Lock()
		snap = hostAddrsCache.Load()
		if snap == nil || now.Sub(snap.at) >= 2*time.Second {
			m := make(map[netip.Addr]struct{})
			if addrs, err := net.InterfaceAddrs(); err == nil {
				for _, a := range addrs {
					if n, ok := a.(*net.IPNet); ok {
						if parsed, ok := netip.AddrFromSlice(n.IP); ok {
							m[parsed.Unmap()] = struct{}{}
						}
					}
				}
			}
			snap = &hostAddrsSnapshot{at: now, addrs: m}
			hostAddrsCache.Store(snap)
		}
		hostAddrsMu.Unlock()
	}
	_, ok := snap.addrs[addr]
	return ok
}

func neverAllowedAddr(addr netip.Addr) bool {
	if addr.IsLoopback() || addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr == wireServer {
		return true
	}
	if addr.Is4() {
		b := addr.As4()
		if b[0] == 10 && (b[1] == 11 || b[1] == 12) {
			return true
		}
	}
	return isHostAddr(addr)
}

// Blocked reports whether ip is the machine's own, private, or otherwise not for
// a box to reach.
func Blocked(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if neverAllowedAddr(addr) {
		return true
	}
	for _, p := range privatePrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// NeverAllowed cannot be overridden by network.allow: the machine itself,
// metadata, loopback, and the networks used to reach other boxes.
func NeverAllowed(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	return neverAllowedAddr(addr.Unmap())
}

type prefixConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixConn) Read(b []byte) (int, error) { return c.r.Read(b) }

type oneListener struct {
	c    net.Conn
	once sync.Once
	done chan struct{}
}

func (l *oneListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() { c = &closeConn{Conn: l.c, done: l.done} })
	if c != nil {
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneListener) Close() error   { return nil }
func (l *oneListener) Addr() net.Addr { return l.c.LocalAddr() }

type closeConn struct {
	net.Conn
	done chan struct{}
	once sync.Once
}

func (c *closeConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

func (p *Proxy) done() {
	p.mu.Lock()
	p.busy--
	p.mu.Unlock()
}

// Refreshing counts a refresh that Drain waits for until done, or refuses it.
func (p *Proxy) Refreshing() (done func(), err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.draining {
		return nil, errors.New("hutchd is stopping or handing over the lead; try again in a minute")
	}
	p.busy++
	return p.done, nil
}

// Drain refuses new refreshes and waits until those under way are stored: the
// provider may already have rotated their tokens. Undrain lets them through again.
func (p *Proxy) Drain(ctx context.Context) error {
	p.mu.Lock()
	p.draining = true
	p.mu.Unlock()
	for {
		p.mu.Lock()
		busy := p.busy
		p.mu.Unlock()
		if busy == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d login refreshes not stored yet", busy)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (p *Proxy) Undrain() {
	p.mu.Lock()
	p.draining = false
	p.mu.Unlock()
}
