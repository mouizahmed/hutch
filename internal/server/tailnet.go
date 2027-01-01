package server

import (
	"cmp"
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tailscale.com/envknob"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"
	"tailscale.com/types/logger"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The lead can join a tailnet itself, as an embedded Tailscale node (tsnet), so
// a lead behind NAT serves the console, /v1 and previews to the operator's
// devices without tailscaled installed. The node's state lives in the
// database, sealed, so it moves with the lead in a handover and comes up there
// as the same node under the same name.

const (
	// tailnetAPIPort is the node's API port when api.listen doesn't name one;
	// previews take the port after it.
	tailnetAPIPort = "7420"
	// tailnetWait is how long joining waits for the node to run, or to have an
	// approval link, before answering with its state.
	tailnetWait = 15 * time.Second
)

type tailnetNode struct {
	srv      *tsnet.Server
	hostname string
	apiPort  string
	// previewPort is empty when previews have no origin of their own.
	previewPort string
	cancel      context.CancelFunc
	done        chan struct{} // closed once the listeners have stopped

	mu sync.Mutex
	// names are the node's MagicDNS name and its first label, which the host
	// check accepts; err is why the node or a listener failed.
	names []string
	err   string
	// https is set while the node serves the API on port 443 too.
	https bool
	// boxPorts is guarded by Server.previewMu.
	boxPorts map[int]*http.Server
}

func (n *tailnetNode) setErr(err error) {
	n.mu.Lock()
	n.err = err.Error()
	n.mu.Unlock()
}

type tailnetConfig struct {
	hostname, controlURL string
	authKey              []byte // sealed; nil when none was given
}

func (s *store) tailnet() (*tailnetConfig, error) {
	var c tailnetConfig
	err := s.readDB.QueryRow(`SELECT hostname, control_url, auth_key FROM tailnet WHERE id = 1`).Scan(&c.hostname, &c.controlURL, &c.authKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

func (s *store) putTailnet(c tailnetConfig) error {
	_, err := s.execOnDisk(`INSERT INTO tailnet (id, hostname, control_url, auth_key) VALUES (1, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET hostname = excluded.hostname, control_url = excluded.control_url, auth_key = excluded.auth_key`,
		c.hostname, c.controlURL, c.authKey)
	return err
}

func (s *store) deleteTailnet() error {
	err := s.onDisk(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM tailnet`); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM tailnet_state`)
		return err
	})
	if err == nil {
		s.changed()
	}
	return err
}

// tailnetStore is the node's ipn.StateStore: its keys and preferences, each
// sealed, in the database.
type tailnetStore struct{ st *store }

func (t tailnetStore) ReadState(id ipn.StateKey) ([]byte, error) {
	var sealed []byte
	err := t.st.readDB.QueryRow(`SELECT value FROM tailnet_state WHERE key = ?`, string(id)).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ipn.ErrStateNotExist
	}
	if err != nil {
		return nil, err
	}
	return t.st.userKey.Open("tailnet/"+string(id), sealed)
}

func (t tailnetStore) WriteState(id ipn.StateKey, bs []byte) error {
	return t.st.onDisk(func(tx *sql.Tx) error {
		if bs == nil {
			_, err := tx.Exec(`DELETE FROM tailnet_state WHERE key = ?`, string(id))
			return err
		}
		_, err := tx.Exec(`INSERT INTO tailnet_state (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, string(id), t.st.userKey.Seal("tailnet/"+string(id), bs))
		return err
	})
}

// tailnetHostname is the name a new node takes: hutch-<machine>, as a DNS label.
func tailnetHostname(machine string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(machine) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		return "hutch"
	}
	return strings.TrimRight(("hutch-" + name)[:min(63, len("hutch-"+name))], "-")
}

// tailnetPorts are the node's API and preview ports: those of api.listen and
// the preview listener, or 7420 and 7421 with no api.listen. Preview is empty
// when previews have no origin of their own.
func (s *Server) tailnetPorts() (apiPort, previewPort string) {
	apiAddr := s.resolveHTTPListen()
	apiPort = tailnetAPIPort
	if _, p, err := net.SplitHostPort(apiAddr); err == nil && p != "" && p != "0" {
		apiPort = p
	} else {
		apiAddr = net.JoinHostPort("", apiPort)
	}
	paddr := s.resolvePreviewListen()
	if paddr == "" {
		paddr = nextPort(apiAddr)
	}
	if _, p, err := net.SplitHostPort(paddr); err == nil && p != "0" {
		previewPort = p
	}
	return apiPort, previewPort
}

func validControlURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return rpc.Errorf(rpc.Invalid, "control_url must be an http(s) URL, like https://headscale.example.com")
	}
	return nil
}

func (s *Server) startTailnet(ctx context.Context) error {
	c, err := s.store.tailnet()
	if err != nil || c == nil {
		return err
	}
	s.tailnetMu.Lock()
	defer s.tailnetMu.Unlock()
	if s.tailnetNode != nil {
		return nil
	}
	n, err := s.newTailnetNode(ctx, c)
	if err != nil {
		return err
	}
	s.tailnetNode = n
	return nil
}

// newTailnetNode starts a node for c and serves the API, the console and
// previews on it. Joining goes on in the background.
func (s *Server) newTailnetNode(ctx context.Context, c *tailnetConfig) (*tailnetNode, error) {
	// No logs go to log.tailscale.com from hutchd.
	envknob.SetNoLogsNoSupport()
	var authKey string
	if c.authKey != nil {
		k, err := s.store.userKey.Open("tailnet/auth-key", c.authKey)
		if err != nil {
			return nil, fmt.Errorf("tailnet auth key: %w", err)
		}
		authKey = string(k)
	}
	dir := filepath.Join(s.cfg.Dir, "tailnet")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	srv := &tsnet.Server{
		Dir:        dir,
		Store:      tailnetStore{s.store},
		Hostname:   c.hostname,
		AuthKey:    authKey,
		ControlURL: c.controlURL,
		// The approval link is in the status, not repeated in the log.
		UserLogf: logger.Discard,
		Logf:     logger.Discard,
	}
	if err := srv.Start(); err != nil {
		srv.Close()
		return nil, fmt.Errorf("tailnet: %w", err)
	}
	apiPort, previewPort := s.tailnetPorts()
	nctx, cancel := context.WithCancel(ctx)
	n := &tailnetNode{srv: srv, hostname: c.hostname, apiPort: apiPort, previewPort: previewPort, cancel: cancel, done: make(chan struct{}), boxPorts: map[int]*http.Server{}}
	type served struct {
		port string
		h    http.Handler
	}
	var serve []served
	serve = append(serve, served{apiPort, s.HTTPHandler()})
	if previewPort != "" && previewPort != apiPort {
		serve = append(serve, served{previewPort, s.PreviewHandler()})
	}
	var wg sync.WaitGroup
	for _, sv := range serve {
		listen := func(port string) (net.Listener, error) { return srv.Listen("tcp", ":"+port) }
		if sv.port != apiPort {
			listen = n.listen
		}
		ln, err := listen(sv.port)
		if err != nil {
			cancel()
			srv.Close()
			return nil, fmt.Errorf("tailnet: listen on port %s: %w", sv.port, err)
		}
		wg.Go(func() {
			if err := serveTailnet(nctx, ln, sv.h); err != nil {
				n.setErr(err)
			}
		})
	}
	wg.Go(func() { s.serveTailnetHTTPS(nctx, n) })
	go func() { wg.Wait(); close(n.done) }()
	go s.watchTailnet(nctx, n)
	s.restoreBoxPorts(n)
	log.Printf("tailnet: node %s started; serving the API on port %s", c.hostname, apiPort)
	return n, nil
}

// listen is a preview port: the node's certificate is good on any port.
func (n *tailnetNode) listen(port string) (net.Listener, error) {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return nil, err
	}
	ln, err := n.srv.Listen("tcp", ":"+port)
	if err != nil {
		return nil, err
	}
	return serveTLSToo(ln, &tls.Config{GetCertificate: lc.GetCertificate}), nil
}

func serveTailnet(ctx context.Context, ln net.Listener, h http.Handler) error {
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return context.WithValue(context.Background(), viaTailnetKey{}, true)
		}}
	go func() {
		<-ctx.Done()
		sctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = hs.Shutdown(sctx)
	}()
	if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && ctx.Err() == nil {
		return err
	}
	return nil
}

// serveTailnetHTTPS also serves the API and the console on port 443, with the
// tailnet's certificate for the node's MagicDNS name, once the node runs on a
// tailnet with HTTPS certificates on (MagicDNS and HTTPS in its admin
// console). Phones need HTTPS for the console's service worker and Web Push.
// Without certificates, as on most Headscale servers, the node serves HTTP on
// the API port only, and this waits in case they're turned on.
func (s *Server) serveTailnetHTTPS(ctx context.Context, n *tailnetNode) {
	if n.apiPort == "443" || n.previewPort == "443" {
		return
	}
	lc, err := n.srv.LocalClient()
	if err != nil {
		return
	}
	var domain string
	for wait := time.Duration(0); ; {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = 2 * time.Second
		st, err := lc.StatusWithoutPeers(ctx)
		if err != nil || st.BackendState != ipn.Running.String() {
			continue
		}
		if domain = certDomain(st); domain != "" {
			break
		}
		wait = 30 * time.Second
	}
	ln, err := n.srv.ListenTLS("tcp", ":443")
	if err != nil {
		log.Printf("tailnet: HTTPS: %v", err)
		return
	}
	// The first certificate comes from the control server, which takes
	// seconds: get it now rather than on the first visit.
	go func() {
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if err := s.certFn(cctx, n, domain); err != nil && ctx.Err() == nil {
			log.Printf("tailnet: HTTPS certificate for %s: %v", domain, err)
		}
	}()
	n.mu.Lock()
	n.https = true
	n.mu.Unlock()
	log.Printf("tailnet: serving the console at https://%s/", domain)
	if err := serveTailnet(ctx, ln, s.HTTPHandler()); err != nil {
		log.Printf("tailnet: HTTPS: %v", err)
	}
	n.mu.Lock()
	n.https = false
	n.mu.Unlock()
}

// certDomain is the name a tailnet gives the node certificates for, "" without HTTPS.
func certDomain(st *ipnstate.Status) string {
	if st.CurrentTailnet == nil || !st.CurrentTailnet.MagicDNSEnabled || len(st.CertDomains) == 0 {
		return ""
	}
	return st.CertDomains[0]
}

// nodeCert returns once n has its certificate, which may have to be issued.
func nodeCert(ctx context.Context, n *tailnetNode, domain string) error {
	lc, err := n.srv.LocalClient()
	if err == nil {
		_, _, err = lc.CertPair(ctx, domain)
	}
	return err
}

// tailnetHTTPS is the node and the name it has a certificate for, or "".
func (s *Server) tailnetHTTPS(ctx context.Context) (*tailnetNode, string) {
	s.tailnetMu.Lock()
	n := s.tailnetNode
	s.tailnetMu.Unlock()
	if n == nil || n.previewPort == "" {
		return nil, ""
	}
	lc, err := n.srv.LocalClient()
	if err != nil {
		return nil, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil || st.BackendState != ipn.Running.String() {
		return nil, ""
	}
	domain := certDomain(st)
	if domain == "" {
		return nil, ""
	}
	if err := s.certFn(ctx, n, domain); err != nil {
		log.Printf("tailnet: HTTPS certificate for %s: %v", domain, err)
		return nil, ""
	}
	return n, domain
}

// watchTailnet keeps the node's names current for the host check.
func (s *Server) watchTailnet(ctx context.Context, n *tailnetNode) {
	lc, err := n.srv.LocalClient()
	if err != nil {
		n.setErr(err)
		return
	}
	w, err := lc.WatchIPNBus(ctx, ipn.NotifyInitialState|ipn.NotifyInitialStatus|ipn.NotifyNoPrivateKeys)
	if err != nil {
		if ctx.Err() == nil {
			n.setErr(err)
		}
		return
	}
	defer w.Close()
	last := ""
	for {
		note, err := w.Next()
		if err != nil {
			return
		}
		if note.ErrMessage != nil {
			n.setErr(errors.New(*note.ErrMessage))
		}
		if note.State == nil && note.SelfChange == nil && note.InitialStatus == nil {
			continue
		}
		st, err := lc.StatusWithoutPeers(ctx)
		if err != nil || st.Self == nil {
			continue
		}
		dns := strings.TrimSuffix(st.Self.DNSName, ".")
		var names []string
		if dns != "" {
			short, _, _ := strings.Cut(dns, ".")
			names = []string{strings.ToLower(dns), strings.ToLower(short)}
		}
		n.mu.Lock()
		n.names = names
		if st.BackendState == ipn.Running.String() {
			n.err = ""
		}
		n.mu.Unlock()
		if st.BackendState == ipn.Running.String() && dns != last {
			last = dns
			log.Printf("tailnet: running as %s", dns)
		}
	}
}

// close stops the node and its listeners. With logout, it leaves the tailnet
// first, so the node is gone from it.
func (n *tailnetNode) close(logout bool) {
	if logout {
		if lc, err := n.srv.LocalClient(); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := lc.Logout(ctx); err != nil {
				log.Printf("tailnet: log out: %v", err)
			}
			cancel()
		}
	}
	n.cancel()
	n.srv.Close()
	select {
	case <-n.done:
	case <-time.After(10 * time.Second):
	}
}

// stopTailnet closes the running node, keeping its state: the lead is moving to
// another machine, which runs it from there.
func (s *Server) stopTailnet() {
	s.tailnetMu.Lock()
	n := s.tailnetNode
	s.tailnetNode = nil
	s.tailnetMu.Unlock()
	if n != nil {
		n.close(false)
	}
}

func (s *Server) isTailnetHost(host string) bool {
	s.tailnetMu.Lock()
	n := s.tailnetNode
	s.tailnetMu.Unlock()
	if n == nil {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, name := range n.names {
		if name == host {
			return true
		}
	}
	return false
}

func (s *Server) tailnetStatusNow(ctx context.Context) (api.TailnetStatus, error) {
	c, err := s.store.tailnet()
	if err != nil {
		return api.TailnetStatus{}, err
	}
	if c == nil {
		return api.TailnetStatus{State: api.TailnetOff}, nil
	}
	st := api.TailnetStatus{State: api.TailnetStarting, Hostname: c.hostname, ControlURL: c.controlURL, AuthKeyStored: c.authKey != nil}
	s.tailnetMu.Lock()
	n := s.tailnetNode
	startErr := s.tailnetErr
	s.tailnetMu.Unlock()
	if n == nil {
		if startErr != "" {
			st.State, st.Error = api.TailnetError, startErr
		}
		return st, nil
	}
	n.mu.Lock()
	st.Error = n.err
	https := n.https
	n.mu.Unlock()
	lc, err := n.srv.LocalClient()
	if err != nil {
		st.State, st.Error = api.TailnetError, err.Error()
		return st, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ts, err := lc.StatusWithoutPeers(ctx)
	if err != nil {
		st.State, st.Error = api.TailnetError, err.Error()
		return st, nil
	}
	switch ts.BackendState {
	case ipn.Running.String():
		st.State = api.TailnetRunning
	case ipn.NeedsLogin.String():
		st.State = api.TailnetNeedsLogin
	case ipn.NeedsMachineAuth.String():
		st.State = api.TailnetNeedsApprove
	case ipn.Stopped.String():
		st.State = api.TailnetStopped
	}
	st.AuthURL = ts.AuthURL
	for _, ip := range ts.TailscaleIPs {
		st.IPs = append(st.IPs, ip.String())
	}
	if ts.Self != nil {
		st.DNSName = strings.TrimSuffix(ts.Self.DNSName, ".")
	}
	if st.State == api.TailnetRunning {
		// The control server can leave the approval link in the status after
		// it was used.
		st.Error, st.AuthURL = "", ""
		host := st.DNSName
		if host == "" && len(st.IPs) > 0 {
			host = st.IPs[0]
		}
		switch {
		case https && st.DNSName != "":
			st.URL = "https://" + st.DNSName + "/"
		case host != "":
			st.URL = "http://" + net.JoinHostPort(host, n.apiPort) + "/"
		}
	}
	return st, nil
}

func (s *Server) tailnetUp(ctx context.Context, p api.TailnetUpParams) (api.TailnetStatus, error) {
	p.AuthKey = strings.TrimSpace(p.AuthKey)
	p.ControlURL = strings.TrimRight(strings.TrimSpace(p.ControlURL), "/")
	if strings.ContainsAny(p.AuthKey, " \t\r\n") {
		return api.TailnetStatus{}, rpc.Errorf(rpc.Invalid, "auth_key has whitespace in it")
	}
	if err := validControlURL(p.ControlURL); err != nil {
		return api.TailnetStatus{}, err
	}
	cur, err := s.tailnetStatusNow(ctx)
	if err != nil {
		return api.TailnetStatus{}, err
	}
	if cur.State == api.TailnetRunning {
		return api.TailnetStatus{}, rpc.Errorf(rpc.Conflict, "already on the tailnet as %s; leave it first (hutch machine tailnet down)", cmp.Or(cur.DNSName, cur.Hostname))
	}
	c, err := s.store.tailnet()
	if err != nil {
		return api.TailnetStatus{}, err
	}
	var hostname string
	if c != nil {
		hostname = c.hostname
	} else {
		name := s.localID()
		if ws, err := s.store.workers(); err == nil {
			for _, w := range ws {
				if w.ID == name {
					name = w.Name
				}
			}
		}
		hostname = tailnetHostname(name)
	}
	// A node that never got in starts over, with these settings.
	s.stopTailnet()
	if err := s.store.deleteTailnet(); err != nil {
		return api.TailnetStatus{}, err
	}
	next := tailnetConfig{hostname: hostname, controlURL: p.ControlURL}
	if p.AuthKey != "" {
		next.authKey = s.store.userKey.Seal("tailnet/auth-key", []byte(p.AuthKey))
	}
	if err := s.store.putTailnet(next); err != nil {
		return api.TailnetStatus{}, err
	}
	s.tailnetMu.Lock()
	s.tailnetErr = ""
	s.tailnetMu.Unlock()
	if err := s.startTailnet(s.runCtx()); err != nil {
		s.tailnetMu.Lock()
		s.tailnetErr = err.Error()
		s.tailnetMu.Unlock()
		return api.TailnetStatus{}, err
	}
	s.store.event("", "tailnet", "joining the tailnet as "+hostname)
	deadline := time.Now().Add(tailnetWait)
	for {
		st, err := s.tailnetStatusNow(ctx)
		if err != nil {
			return api.TailnetStatus{}, err
		}
		switch {
		case st.State == api.TailnetRunning, st.State == api.TailnetNeedsApprove, st.State == api.TailnetError,
			st.State == api.TailnetNeedsLogin && st.AuthURL != "",
			time.Now().After(deadline):
			return st, nil
		}
		select {
		case <-ctx.Done():
			return st, nil
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (s *Server) tailnetDown() error {
	s.tailnetMu.Lock()
	n := s.tailnetNode
	s.tailnetNode = nil
	s.tailnetErr = ""
	s.tailnetMu.Unlock()
	if n != nil {
		n.close(true)
	}
	if err := s.store.deleteTailnet(); err != nil {
		return err
	}
	os.RemoveAll(filepath.Join(s.cfg.Dir, "tailnet"))
	s.store.event("", "tailnet", "left the tailnet")
	return nil
}

type viaTailnetKey struct{}

func viaTailnet(r *http.Request) bool {
	v, _ := r.Context().Value(viaTailnetKey{}).(bool)
	return v
}

func (s *Server) httpTailnetGet(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	st, err := s.tailnetStatusNow(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) httpTailnetUp(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.TailnetUpParams](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	st, err := s.tailnetUp(r.Context(), p)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// httpTailnetDown leaves the tailnet. Asked over the tailnet itself, it answers
// first (202), since leaving cuts the connection the answer would go back on.
func (s *Server) httpTailnetDown(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	if viaTailnet(r) {
		writeJSON(w, http.StatusAccepted, api.TailnetStatus{State: api.TailnetOff})
		go func() {
			time.Sleep(time.Second)
			if err := s.tailnetDown(); err != nil {
				log.Printf("tailnet: leave: %v", err)
			}
		}()
		return
	}
	writeResult(w, http.StatusOK, api.TailnetStatus{State: api.TailnetOff}, s.tailnetDown())
}

func (s *Server) doctorTailnet(ctx context.Context) api.Check {
	c := api.Check{Area: "machine", Name: "tailnet", Status: "ok"}
	st, err := s.tailnetStatusNow(ctx)
	switch {
	case err != nil:
		c.Status, c.Detail, c.Fix = "fail", err.Error(), "see journalctl -u hutchd on the lead"
	case st.State == api.TailnetOff:
		c.Detail = "off: the console is reached by api.listen (hutch machine tailnet up joins a tailnet)"
	case st.State == api.TailnetRunning:
		c.Detail = fmt.Sprintf("%s (%s), console at %s", cmp.Or(st.DNSName, st.Hostname), strings.Join(st.IPs, ", "), st.URL)
	case st.State == api.TailnetNeedsLogin:
		c.Status, c.Detail = "warn", st.Hostname+" needs a login"
		c.Fix = "open " + cmp.Or(st.AuthURL, "the approval link from hutch machine tailnet up") + ", or hutch machine tailnet down, then up --auth-key"
	case st.State == api.TailnetNeedsApprove:
		c.Status, c.Detail, c.Fix = "warn", st.Hostname+" waits for approval in the tailnet's admin console", "approve the device in your tailnet's admin console"
	case st.State == api.TailnetStarting:
		c.Status, c.Detail, c.Fix = "warn", st.Hostname+" is starting", "run hutch doctor again in a few seconds"
	default:
		c.Status, c.Detail, c.Fix = "fail", cmp.Or(st.Error, st.State), "hutch machine tailnet down, then hutch machine tailnet up"
	}
	return c
}
