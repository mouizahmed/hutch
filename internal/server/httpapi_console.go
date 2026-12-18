package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const (
	sessionCookieName = "hutch_session"
	// secureSessionCookieName is the session cookie over HTTPS. It has a name
	// of its own because a browser won't let an HTTP page on the same host
	// replace a Secure cookie, so signing in on the tailnet node's HTTP port
	// would fail after signing in on its HTTPS one.
	secureSessionCookieName = "__Host-hutch_session"
	previewCookieName       = "hutch_preview"
	sessionTokenTTL         = 12 * time.Hour
	webCodeTTL              = 2 * time.Minute
	previewCodeTTL          = 2 * time.Minute
	previewGrantTTL         = 12 * time.Hour
)

type webCodeEntry struct {
	expires time.Time
}

type previewCodeEntry struct {
	box     string
	port    int
	expires time.Time
}

// previewGrant is one browser's access on the preview origin: the box ports it
// was given links to (each checked against its token when issued), as
// "<box>/<port>", until it expires. Opening another link adds to it.
type previewGrant struct {
	expires time.Time
	ports   map[string]bool
}

func previewKey(box string, port any) string { return fmt.Sprintf("%s/%v", box, port) }

// isCookieAuth reports whether r authenticated as a browser, by the session
// cookie or by Tailscale identity, rather than an explicit Authorization:
// Bearer header.
func isCookieAuth(r *http.Request) bool {
	if bearerSecret(r) != "" {
		return false
	}
	if tailscaleCaller(r) != nil && r.URL.Query().Get("token") == "" {
		return true
	}
	c, err := sessionCookie(r)
	return err == nil && strings.TrimSpace(c.Value) != ""
}

func secureRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// sessionCookie is the console's session cookie for the request's scheme.
func sessionCookie(r *http.Request) (*http.Cookie, error) {
	if secureRequest(r) {
		return r.Cookie(secureSessionCookieName)
	}
	return r.Cookie(sessionCookieName)
}

// checkNoWake prevents accidental box wakes from browser views. When a box is
// not running, callers using a browser session cookie (or passing ?wake=0 /
// X-Hutch-Wake: 0) receive 409 box_asleep unless they explicitly opt in with
// ?wake=1 or X-Hutch-Wake: 1. CLI/SDK/MCP Bearer callers retain auto-wake by
// default unless they opt out with wake=0.
func (s *Server) checkNoWake(w http.ResponseWriter, r *http.Request, id string) bool {
	b, err := s.store.box(id)
	if err != nil {
		return true // let downstream handler emit 404
	}
	if b.State == api.BoxRunning {
		return true
	}
	qWake := strings.TrimSpace(r.URL.Query().Get("wake"))
	hWake := strings.TrimSpace(r.Header.Get("X-Hutch-Wake"))
	explicitAllow := qWake == "1" || strings.EqualFold(qWake, "true") || hWake == "1" || strings.EqualFold(hWake, "true")
	explicitBlock := qWake == "0" || strings.EqualFold(qWake, "false") || hWake == "0" || strings.EqualFold(hWake, "false")
	if explicitAllow {
		return true
	}
	if explicitBlock || isCookieAuth(r) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": fmt.Sprintf("box %q is %s; pass wake=1 to wake it", id, b.State),
			"code":  "box_asleep",
			"state": b.State,
		})
		return false
	}
	return true
}

// withRunningBox runs fn for the box in the path only once checkNoWake lets it:
// the box is running, or the caller may wake it.
func (s *Server) withRunningBox(fn authedHandler) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
		if s.checkNoWake(w, r, r.PathValue("id")) {
			fn(w, r, tok)
		}
	}
}

// enrichBox attaches lead-side cached network policy without waking the box.
func (s *Server) enrichBox(b api.Box) api.Box {
	egress, domains, inbound := s.store.boxNetwork(b.ID)
	if egress != "" {
		b.Egress = egress
	} else if b.Egress == "" {
		b.Egress = keys.EgressOpen
	}
	if len(domains) > 0 {
		b.Domains = domains
	}
	b.Inbound = inbound
	b.Profile = s.boxProfile(b.ID)
	if a, login, err := s.boxGitHub(b.ID); err == nil && a != nil && login {
		b.GitHub = a.Login
	}
	return b
}

// ── Browser session & one-time `hutch web` login code ───────────────────────

func (s *Server) webLogin(ctx context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	listen, active := s.httpAPIStatus()
	var tailnetURL string
	if st, err := s.tailnetStatusNow(ctx); err == nil && st.State == api.TailnetRunning {
		tailnetURL = st.URL
	}
	if !active {
		listen = ""
	}
	if listen == "" && tailnetURL == "" {
		return nil, fmt.Errorf("HTTP API is disabled; enable it with: hutch config set --machine api.listen 127.0.0.1:7420 (then restart hutchd), or join a tailnet with hutch machine tailnet up")
	}
	code := "wl_" + randomHex(16)
	exp := time.Now().UTC().Add(webCodeTTL)
	s.mu.Lock()
	if s.webCodes == nil {
		s.webCodes = map[string]webCodeEntry{}
	}
	now := time.Now().UTC()
	for k, v := range s.webCodes {
		if now.After(v.expires) {
			delete(s.webCodes, k)
		}
	}
	s.webCodes[code] = webCodeEntry{expires: exp}
	previewListen := s.resolvePreviewListenLocked()
	s.mu.Unlock()
	return api.WebLoginResult{
		Code:          code,
		Listen:        listen,
		PreviewListen: previewListen,
		ExpiresAt:     exp,
		TailnetURL:    tailnetURL,
	}, nil
}

func (s *Server) consumeWebCode(code string) bool {
	code = strings.TrimSpace(code)
	if code == "" {
		return false
	}
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.webCodes[code]
	if !ok {
		return false
	}
	delete(s.webCodes, code)
	return !now.After(entry.expires)
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, secret string, maxAge int) {
	name := sessionCookieName
	if secureRequest(r) {
		name = secureSessionCookieName
	}
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    secret,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secureRequest(r),
		MaxAge:   maxAge,
	})
}

type sessionHTTPRequest struct {
	Code  string `json:"code"`
	Token string `json:"token"`
}

type sessionHTTPResponse struct {
	Authenticated bool          `json:"authenticated"`
	Token         *api.APIToken `json:"token"`
	PreviewListen string        `json:"preview_listen"`
	AuthMethod    string        `json:"auth_method" doc:"How the request signed in: token (Authorization: Bearer), session (the console's cookie), or tailscale (a caller api.tailscale_allow lets in, with neither)"`
	// Tailscale is set whenever the caller came over the tailnet with
	// api.tailscale_allow set, whichever way it signed in.
	Tailscale *tailscaleIdentity `json:"tailscale,omitempty" doc:"The caller's Tailscale identity, when api.tailscale_allow checked it"`
}

type signedOutHTTPResponse struct {
	Authenticated bool `json:"authenticated"`
}

func (s *Server) httpSessionCreate(w http.ResponseWriter, r *http.Request) {
	if !sameOriginAllowed(r) {
		writeJSONErrorCode(w, http.StatusForbidden, "origin_forbidden", "cross-origin session creation is not allowed")
		return
	}
	req, err := decodeBody[sessionHTTPRequest](r, false)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	if code := strings.TrimSpace(req.Code); code != "" {
		if !s.consumeWebCode(code) {
			writeJSONErrorCode(w, http.StatusUnauthorized, "invalid_code", "login code is invalid or expired")
			return
		}
		res, err := s.createSessionToken("web console session", sessionTokenTTL)
		if err != nil {
			writeErr(w, err)
			return
		}
		setSessionCookie(w, r, res.Secret, int(sessionTokenTTL.Seconds()))
		writeJSON(w, http.StatusOK, sessionHTTPResponse{Authenticated: true, Token: &res.Token, PreviewListen: s.resolvePreviewListen(), AuthMethod: "session", Tailscale: tailscaleCaller(r)})
		return
	}
	if tokSecret := strings.TrimSpace(req.Token); tokSecret != "" {
		tok, err := s.authenticateToken(tokSecret)
		if err != nil {
			writeJSONErrorCode(w, http.StatusUnauthorized, "unauthorized", "invalid or expired token")
			return
		}
		setSessionCookie(w, r, tokSecret, int(sessionTokenTTL.Seconds()))
		writeJSON(w, http.StatusOK, sessionHTTPResponse{Authenticated: true, Token: tok, PreviewListen: s.resolvePreviewListen(), AuthMethod: "session", Tailscale: tailscaleCaller(r)})
		return
	}
	writeJSONErrorCode(w, http.StatusBadRequest, "invalid", "code or token is required")
}

func (s *Server) httpSessionGet(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	method := "session"
	switch {
	case bearerSecret(r) != "":
		method = "token"
	case strings.HasPrefix(tok.ID, tailscaleTokenPrefix):
		method = "tailscale"
	}
	writeJSON(w, http.StatusOK, sessionHTTPResponse{Authenticated: true, Token: tok, PreviewListen: s.resolvePreviewListen(), AuthMethod: method, Tailscale: tailscaleCaller(r)})
}

func (s *Server) httpSessionDelete(w http.ResponseWriter, r *http.Request) {
	if !sameOriginAllowed(r) {
		writeJSONErrorCode(w, http.StatusForbidden, "origin_forbidden", "cross-origin sign-out is not allowed")
		return
	}
	if c, err := sessionCookie(r); err == nil && strings.TrimSpace(c.Value) != "" {
		if tok, err := s.authenticateToken(c.Value); err == nil && tok.Session {
			_ = s.store.deleteAPIToken(tok.ID)
		}
	}
	setSessionCookie(w, r, "", -1)
	writeJSON(w, http.StatusOK, signedOutHTTPResponse{Authenticated: false})
}

// ── Separate Preview Origin (`api.preview_listen`) ──────────────────────────

func (s *Server) resolvePreviewListenLocked() string {
	if s.previewListen != "" {
		return s.previewListen
	}
	if addr := strings.TrimSpace(s.cfg.PreviewListen); addr != "" {
		return addr
	}
	return ""
}

func (s *Server) resolvePreviewListen() string {
	s.mu.Lock()
	addr := s.previewListen
	s.mu.Unlock()
	if addr != "" {
		return addr
	}
	if addr = strings.TrimSpace(s.cfg.PreviewListen); addr != "" {
		return addr
	}
	if cfg, err := s.settings(); err == nil {
		return strings.TrimSpace(cfg.String("api.preview_listen"))
	}
	return ""
}

// nextPort is the address after an API listen address (7420 gives 7421): the
// preview origin hutchd uses unless api.preview_listen names one, so box apps
// never share the console's origin.
func nextPort(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	n, perr := strconv.Atoi(port)
	if err != nil || perr != nil || n <= 0 || n >= 65535 {
		return ""
	}
	return net.JoinHostPort(host, strconv.Itoa(n+1))
}

func (s *Server) webEnabled() bool {
	if cfg, err := s.settings(); err == nil {
		return cfg.Bool("api.web")
	}
	return true
}

func (s *Server) listenPreview(ctx context.Context, addr string) error {
	ln, err := s.listenHere("box previews", "api.preview_listen", addr)
	if err != nil {
		return err
	}
	actual := ln.Addr().String()
	s.mu.Lock()
	s.previewListen = actual
	s.mu.Unlock()
	log.Printf("box preview proxy listening on %s (isolated origin)", actual)

	srv := &http.Server{
		Handler:           s.PreviewHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("preview proxy serve: %w", err)
	}
	return nil
}

// previewLinkHTTPResponse is a link to a box port. With a preview listener it
// is on that separate origin, with a one-time code; otherwise it is a path here.
type previewLinkHTTPResponse struct {
	URL            string `json:"url"`
	PreviewOrigin  string `json:"preview_origin,omitempty"`
	SeparateOrigin bool   `json:"separate_origin"`
}

func (s *Server) httpPortPreviewLink(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	portStr := r.PathValue("port")
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", "invalid port")
		return
	}
	_, _, inbound := s.store.boxNetwork(id)
	if inbound == api.InboundLocked {
		writeJSONErrorCode(w, http.StatusForbidden, "inbound_locked", "inbound port previews are locked for this box")
		return
	}
	if !s.checkNoWake(w, r, id) {
		return
	}
	previewListen := s.resolvePreviewListen()
	if p := s.tailnetPreviewPort(); previewListen == "" && p != "" && viaTailnet(r) {
		previewListen = net.JoinHostPort("", p)
	}
	if previewListen == "" {
		writeJSON(w, http.StatusOK, previewLinkHTTPResponse{URL: fmt.Sprintf("/v1/boxes/%s/ports/%d/", url.PathEscape(id), port)})
		return
	}
	code := "pv_" + randomHex(16)
	now := time.Now().UTC()
	s.mu.Lock()
	if s.previewCodes == nil {
		s.previewCodes = map[string]previewCodeEntry{}
	}
	for k, v := range s.previewCodes {
		if now.After(v.expires) {
			delete(s.previewCodes, k)
		}
	}
	s.previewCodes[code] = previewCodeEntry{box: id, port: port, expires: now.Add(previewCodeTTL)}
	s.mu.Unlock()

	previewOrigin := requestOrigin(r)(previewListen)
	nextPath := fmt.Sprintf("/%s/%d/", url.PathEscape(id), port)
	link := fmt.Sprintf("%s/_hutch_preview?code=%s&next=%s", previewOrigin, url.QueryEscape(code), url.QueryEscape(nextPath))
	writeJSON(w, http.StatusOK, previewLinkHTTPResponse{URL: link, PreviewOrigin: previewOrigin, SeparateOrigin: true})
}

// PreviewHandler serves box port previews on a dedicated listener/origin
// (`api.preview_listen`) so previewed web apps can never access the console's
// `hutch_session` cookie or call `/v1/*` APIs.
func (s *Server) PreviewHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_hutch_preview", s.httpPreviewExchange)
	mux.HandleFunc("GET /_hutch_share", s.httpShareExchange)
	mux.HandleFunc("/{id}/{port}", s.httpIsolatedPreviewPort)
	mux.HandleFunc("/{id}/{port}/{rest...}", s.httpIsolatedPreviewPort)
	return s.hostCheck(mux)
}

func (s *Server) httpPreviewExchange(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	nextPath := strings.TrimSpace(r.URL.Query().Get("next"))
	if !strings.HasPrefix(nextPath, "/") || strings.HasPrefix(nextPath, "//") {
		nextPath = "/"
	}
	now := time.Now().UTC()
	s.mu.Lock()
	entry, ok := s.previewCodes[code]
	if ok {
		delete(s.previewCodes, code)
	}
	var grantID string
	if ok && !now.After(entry.expires) {
		if s.previewGrants == nil {
			s.previewGrants = map[string]previewGrant{}
		}
		for k, g := range s.previewGrants {
			if now.After(g.expires) {
				delete(s.previewGrants, k)
			}
		}
		// Add to this browser's grant, so previews it has open keep working.
		var g previewGrant
		if c, err := r.Cookie(previewCookieName); err == nil {
			var had bool
			if g, had = s.previewGrants[c.Value]; had && !now.After(g.expires) {
				grantID = c.Value
			}
		}
		if grantID == "" {
			grantID = "pg_" + randomHex(16)
			g = previewGrant{ports: map[string]bool{}}
		}
		g.expires = now.Add(previewGrantTTL)
		g.ports[previewKey(entry.box, entry.port)] = true
		s.previewGrants[grantID] = g
	}
	s.mu.Unlock()
	if grantID == "" {
		http.Error(w, "preview link is invalid or expired; open it again from the Hutch Console", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     previewCookieName,
		Value:    grantID,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		MaxAge:   int(previewGrantTTL.Seconds()),
	})
	http.Redirect(w, r, nextPath, http.StatusFound)
}

func (s *Server) httpIsolatedPreviewPort(w http.ResponseWriter, r *http.Request) {
	// A share link's grant opens its own box port, and wakes the box.
	shared, hadShare := s.shareGranted(r)
	if shared {
		s.proxyBoxPortRequest(w, r, fmt.Sprintf("/%s/%s", r.PathValue("id"), r.PathValue("port")), false, true)
		return
	}
	c, err := r.Cookie(previewCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		if hadShare {
			shareRefused(w, http.StatusUnauthorized, "this share link was revoked or has expired; ask for a new one")
			return
		}
		http.Error(w, "unauthorized preview session; open preview from Hutch Console", http.StatusUnauthorized)
		return
	}
	now := time.Now().UTC()
	s.mu.Lock()
	g, ok := s.previewGrants[strings.TrimSpace(c.Value)]
	s.mu.Unlock()
	if !ok || now.After(g.expires) {
		http.Error(w, "preview session expired; open preview again from Hutch Console", http.StatusUnauthorized)
		return
	}
	if !g.ports[previewKey(r.PathValue("id"), r.PathValue("port"))] {
		http.Error(w, "no preview link for this port; open it from Hutch Console", http.StatusForbidden)
		return
	}
	s.proxyBoxPortRequest(w, r, fmt.Sprintf("/%s/%s", r.PathValue("id"), r.PathValue("port")), false, false)
}

// ── Live 3-way Network Policy (`GET/PATCH /v1/boxes/{id}/network`) ──────────

func (s *Server) grantedLoginHosts(boxID string) []string {
	var out []string
	seen := map[string]bool{}
	res, err := s.authStatus(context.Background(), nil, nil)
	if err != nil {
		return out
	}
	st, ok := res.(api.AuthStatusResult)
	if !ok {
		return out
	}
	for _, e := range st.Entries {
		if e.Health == "missing" || e.Health == "revoked" {
			continue
		}
		for _, h := range e.Hosts {
			h = strings.TrimSpace(h)
			if h != "" && !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	sort.Strings(out)
	_ = boxID
	return out
}

func (s *Server) httpBoxNetworkGet(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	b, err := s.store.box(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	egress, domains, inbound := s.store.boxNetwork(id)
	source := map[string]string{"egress": "default", "domains": "default", "inbound": "default"}
	if egress != "" {
		source["egress"] = "box"
	} else {
		egress = keys.EgressOpen
	}
	if len(domains) > 0 {
		source["domains"] = "box"
	}
	if inbound != api.InboundProxy {
		source["inbound"] = "box"
	}
	applied := "on_wake"
	if b.State == api.BoxRunning {
		applied = "live"
	}
	if domains == nil {
		domains = []string{}
	}
	writeJSON(w, http.StatusOK, networkHTTPResponse{ID: id, Egress: egress, Domains: domains, Inbound: inbound, Source: source, LoginsHosts: s.grantedLoginHosts(id), Applied: applied})
}

type networkPatchHTTPRequest struct {
	Egress  *string   `json:"egress"`
	Domains *[]string `json:"domains"`
	Inbound *string   `json:"inbound"`
}

// networkHTTPResponse is a box's network settings. Source says, per setting,
// whether the box set it or it is the default; Applied is live when a running
// box has them now, on_wake when they take effect at its next wake.
type networkHTTPResponse struct {
	ID          string            `json:"id"`
	Egress      keys.EgressMode   `json:"egress"`
	Domains     []string          `json:"domains"`
	Inbound     api.InboundMode   `json:"inbound"`
	Source      map[string]string `json:"source"`
	LoginsHosts []string          `json:"logins_hosts"`
	Applied     string            `json:"applied"`
}

func (s *Server) httpBoxNetworkPatch(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	b, err := s.store.box(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	curEgress, curDomains, curInbound := s.store.boxNetwork(id)
	req, err := decodeBody[networkPatchHTTPRequest](r, false)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	egress := string(curEgress)
	if req.Egress != nil {
		egress = *req.Egress
	}
	// Switching to deny drops the domains, unless the request names some.
	nextDomains := curDomains
	if req.Domains != nil {
		nextDomains = *req.Domains
	} else if m, _ := keys.ParseEgressMode(egress); m == keys.EgressDeny {
		nextDomains = nil
	}
	mode, normDomains, err := validateEgressRequest(egress, nextDomains)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	if mode == "" {
		mode = keys.EgressOpen
	}
	nextInbound := curInbound
	if req.Inbound != nil {
		if nextInbound, err = api.ParseInboundMode(*req.Inbound); err != nil {
			writeJSONErrorCode(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
	}

	applied := "on_wake"
	if b.State == api.BoxRunning {
		if wk, err := s.workerFor(id); err == nil {
			var updated api.Box
			if err := rpc.Call(r.Context(), wk.sess, api.BoxNetwork, api.NetworkParams{
				ID:      id,
				Egress:  mode,
				Domains: normDomains,
			}, &updated); err != nil {
				writeErr(w, err)
				return
			}
			applied = "live"
		}
	}
	if err := s.store.setBoxNetwork(id, mode, normDomains, nextInbound); err != nil {
		writeErr(w, err)
		return
	}
	if normDomains == nil {
		normDomains = []string{}
	}
	writeJSON(w, http.StatusOK, networkHTTPResponse{ID: id, Egress: mode, Domains: normDomains, Inbound: nextInbound,
		Source: map[string]string{"egress": "box", "domains": "box", "inbound": "box"}, LoginsHosts: s.grantedLoginHosts(id), Applied: applied})
}

// ── Fork (`POST /v1/boxes/{id}/fork`) ───────────────────────────────────────

// forkHTTPRequest is a fork's options: its name, branch and machine, whether
// a running source is checkpointed first ("now", the default) or forked from
// its last snapshot, its size, its network if not the source's, and its ttl.
type forkHTTPRequest struct {
	Name    string   `json:"name"`
	Branch  string   `json:"branch"`
	Worker  string   `json:"worker"`
	From    string   `json:"from" doc:"now (the default) checkpoints a running source first; snapshot forks from its last snapshot"`
	VCPUs   int      `json:"vcpus"`
	MemMiB  int      `json:"mem_mib"`
	Egress  string   `json:"egress"`
	Domains []string `json:"domains"`
	// Credentials are the logins the fork is granted; defaults depend on the token.
	Credentials []string `json:"credentials" doc:"Logins the fork is granted. Unset grants none for non-admin tokens, or keeps the source's for admins and console sessions. Explicit grants require logins scope; [] grants none, which only a source with no logins allows. A fork can't be granted a login its source lacks."`
	Profile     string   `json:"profile,omitempty" doc:"Credential profile the fork's logins come from; empty keeps its source's"`
	// TTL, like "1h", is how long the fork lives before the lead removes it. A
	// fork never takes its source's.
	TTL string `json:"ttl" doc:"How long the fork lives, like 1h or 2d. The lead removes it, running or asleep, with its snapshots, when that passes; the box's expires field says when. A fork never takes its source's ttl."`
}

func (s *Server) httpForkBox(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[forkHTTPRequest](r, true)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	forked, status, replayed, err := s.forkBoxIdempotent(r.Context(), tok, idempotencyKeyFromHeader(r), r.PathValue("id"), req)
	switch {
	case err == nil:
		if replayed {
			w.Header().Set(idempotentReplayHeader, "true")
		}
		writeJSON(w, http.StatusCreated, s.enrichBox(forked))
	case status == http.StatusForbidden:
		writeJSONErrorCode(w, status, "forbidden", err.Error())
	case status == http.StatusBadRequest:
		writeJSONErrorCode(w, status, "invalid", err.Error())
	case errors.Is(err, errIdempotencyMismatch):
		writeJSONErrorCode(w, status, "idempotency_mismatch", err.Error())
	default:
		writeErr(w, err)
	}
}

// forkBoxIdempotent is forkBoxFromReq run once per idempotency key; the source
// box is part of the request the key is checked against.
func (s *Server) forkBoxIdempotent(ctx context.Context, tok *api.APIToken, key, srcID string, req forkHTTPRequest) (api.Box, int, bool, error) {
	fingerprint := struct {
		Source string          `json:"source"`
		Req    forkHTTPRequest `json:"req"`
	}{srcID, req}
	return idempotentOp(ctx, s, api.OpFork, strings.TrimSpace(req.Name), func(ctx context.Context) (api.Box, int, bool, error) {
		return idempotent(s, tok, idemForkBox, key, fingerprint, func() (api.Box, int, error) {
			return s.forkBoxFromReq(ctx, tok, srcID, req)
		})
	})
}

// forkBoxFromReq forks box srcID; an error comes with its HTTP status when it
// isn't the error's kind's.
func (s *Server) forkBoxFromReq(ctx context.Context, tok *api.APIToken, srcID string, req forkHTTPRequest) (api.Box, int, error) {
	if !tok.AllowsBox(srcID) {
		return api.Box{}, http.StatusForbidden, errors.New("forbidden")
	}
	src, err := s.store.box(srcID)
	if err != nil {
		return api.Box{}, 0, err
	}
	// A bad ttl is refused before a running source is checkpointed.
	if _, err := parseTokenTTL(req.TTL); err != nil {
		return api.Box{}, http.StatusBadRequest, err
	}
	newID := strings.TrimSpace(req.Name)
	if newID == "" {
		newID = srcID + "-fork-" + randomHex(2)
	}
	if !tok.AllowsBox(newID) {
		return api.Box{}, http.StatusForbidden, errors.New("forbidden")
	}

	// Inherit source network policy unless overridden.
	egressMode, domains, inbound := s.store.boxNetwork(srcID)
	if strings.TrimSpace(req.Egress) != "" || len(req.Domains) > 0 {
		var verr error
		egressMode, domains, verr = validateEgressRequest(req.Egress, req.Domains)
		if verr != nil {
			return api.Box{}, http.StatusBadRequest, verr
		}
	}

	logins, status, err := s.requestLogins(tok, req.Credentials, srcID)
	if err != nil {
		return api.Box{}, status, err
	}
	// Nor is it for a profile the token may not use.
	if _, err := s.grantsFor(ctx, logins, req.Profile, srcID, ""); err != nil {
		return api.Box{}, 0, err
	}

	// Checkpoint a running box first when from == "now" (or default for running boxes)
	// so the CoW clone captures current disk & memory state.
	if src.State == api.BoxRunning && (req.From == "" || strings.EqualFold(req.From, "now")) {
		wk, err := s.workerFor(srcID)
		if err != nil {
			return api.Box{}, 0, err
		}
		var snapBox api.Box
		if err := rpc.Call(ctx, wk.sess, api.BoxSnapshot, api.IDParams{ID: srcID}, &snapBox); err != nil {
			return api.Box{}, 0, err
		}
		if snapBox.Generation > 0 {
			snapBox.Worker = wk.id
			_ = s.store.putBox(snapBox)
		}
	}

	raw, err := json.Marshal(api.ForkParams{
		ID:          newID,
		Source:      srcID,
		Branch:      strings.TrimSpace(req.Branch),
		Worker:      strings.TrimSpace(req.Worker),
		Credentials: logins,
		Profile:     req.Profile,
		Egress:      egressMode,
		Domains:     domains,
		TTL:         req.TTL,
	})
	if err != nil {
		return api.Box{}, 0, err
	}
	res, err := s.boxFork(ctx, raw, nil)
	if err != nil {
		return api.Box{}, 0, err
	}
	forked := res.(api.Box)
	if egressMode != "" || len(domains) > 0 || inbound != "" {
		_ = s.store.setBoxNetwork(forked.ID, egressMode, domains, inbound)
	}

	// Optional vCPU/RAM override via boxResize.
	if (req.VCPUs > 0 && req.VCPUs != forked.VCPUs) || (req.MemMiB > 0 && req.MemMiB != forked.MemMiB) {
		rraw, _ := json.Marshal(api.ResizeParams{ID: forked.ID, VCPUs: req.VCPUs, MemMiB: req.MemMiB})
		if rres, rerr := s.boxResize(ctx, rraw, nil); rerr == nil {
			if rb, ok := rres.(api.Box); ok {
				rb.Expires = forked.Expires
				forked = rb
			}
		}
	}
	return forked, 0, nil
}

// ── Snapshots (`POST /v1/boxes/{id}/snapshot`, `GET /v1/snapshots`, fork/restore) ──

func boxSnapshotView(b api.Box) api.Snapshot {
	kind := "sleep"
	id := fmt.Sprintf("%s@%d", b.ID, b.Generation)
	if b.Kind == api.BoxVersion {
		kind = "template"
		id = b.ID
	} else if b.State == api.BoxRunning {
		kind = "checkpoint"
	}
	bucketState := "none"
	if b.Uploaded > 0 && b.Uploaded >= b.Generation {
		bucketState = "uploaded"
	} else if b.Uploaded > 0 {
		bucketState = "pending"
	}
	workerName := b.Machine
	if workerName == "" {
		workerName = b.Worker
	}
	return api.Snapshot{
		ID:         id,
		Kind:       kind,
		Box:        b.ID,
		Project:    b.Project,
		Generation: b.Generation,
		Branch:     b.Branch,
		Created:    b.Created,
		Class:      b.Class,
		Worker:     workerName,
		Local:      b.Worker != "",
		Bucket:     bucketState,
		VCPUs:      b.VCPUs,
		MemMiB:     b.MemMiB,
	}
}

func (s *Server) httpSnapshotBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	b, err := s.store.box(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if b.State != api.BoxRunning {
		writeJSONErrorCode(w, http.StatusConflict, "box_asleep", "an asleep box is already its latest snapshot")
		return
	}
	wk, err := s.workerFor(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	var updated api.Box
	if err := rpc.Call(r.Context(), wk.sess, api.BoxSnapshot, api.IDParams{ID: id}, &updated); err != nil {
		writeErr(w, err)
		return
	}
	updated.Worker, updated.Project = wk.id, userProject(updated.Project)
	_ = s.store.putBox(updated)
	writeJSON(w, http.StatusCreated, boxSnapshotView(updated))
}

func (s *Server) httpListSnapshots(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	res, err := s.boxList(r.Context(), nil, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	boxFilter := strings.TrimSpace(r.URL.Query().Get("box"))
	kindFilter := strings.TrimSpace(r.URL.Query().Get("kind"))
	projectFilter := strings.TrimSpace(r.URL.Query().Get("project"))

	boxes := res.([]api.Box)
	out := make([]api.Snapshot, 0)
	for _, b := range boxes {
		if !tok.AllowsBox(b.ID) || !tok.AllowsProject(b.Project) {
			continue
		}
		if b.Kind == api.BoxTemplate || b.Kind == api.BoxDefault {
			continue
		}
		if b.Generation <= 0 && b.Kind != api.BoxVersion {
			continue
		}
		snap := boxSnapshotView(b)
		if boxFilter != "" && snap.Box != boxFilter {
			continue
		}
		if kindFilter != "" && snap.Kind != kindFilter {
			continue
		}
		if projectFilter != "" && snap.Project != projectFilter {
			continue
		}
		out = append(out, snap)
	}
	writeJSON(w, http.StatusOK, out)
}

func snapshotSourceBox(sid string) string {
	if box, _, ok := strings.Cut(sid, "@"); ok {
		return box
	}
	return sid
}

func (s *Server) httpForkSnapshot(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	sid := r.PathValue("sid")
	boxID := snapshotSourceBox(sid)
	if !tok.AllowsBox(boxID) {
		writeJSONErrorCode(w, http.StatusForbidden, "forbidden", "forbidden")
		return
	}
	if tok.Project != "" {
		if b, err := s.store.box(boxID); err != nil || !tok.AllowsProject(b.Project) {
			writeJSONErrorCode(w, http.StatusForbidden, "forbidden", "forbidden")
			return
		}
	}
	r.SetPathValue("id", boxID)
	s.httpForkBox(w, r, tok)
}

type restoreSnapshotHTTPRequest struct {
	Mode string `json:"mode" doc:"new_box (the default) or in_place"`
	Name string `json:"name" doc:"The new box's ID, for new_box"`
	// Profile is the credential profile the new box takes.
	Profile string `json:"profile,omitempty" doc:"Credential profile the new box's logins come from, for new_box; empty keeps the snapshot's box's"`
}

func (s *Server) httpRestoreSnapshot(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	sid := r.PathValue("sid")
	boxID := snapshotSourceBox(sid)
	if !tok.AllowsBox(boxID) {
		writeJSONErrorCode(w, http.StatusForbidden, "forbidden", "forbidden")
		return
	}
	if tok.Project != "" {
		if b, err := s.store.box(boxID); err != nil || !tok.AllowsProject(b.Project) {
			writeJSONErrorCode(w, http.StatusForbidden, "forbidden", "forbidden")
			return
		}
	}
	req, err := decodeBody[restoreSnapshotHTTPRequest](r, true)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" || mode == "new_box" {
		id := cmp.Or(strings.TrimSpace(req.Name), boxID+"-restored-"+randomHex(2))
		if !tok.AllowsBox(id) {
			writeJSONErrorCode(w, http.StatusForbidden, "forbidden", "forbidden")
			return
		}
		logins, status, err := s.requestLogins(tok, nil, boxID)
		if err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
		raw, _ := json.Marshal(api.ForkParams{ID: id, Source: boxID, Credentials: logins, Profile: req.Profile})
		res, err := s.boxFork(r.Context(), raw, nil)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.enrichBox(res.(api.Box)))
		return
	}
	if mode == "in_place" {
		b, err := s.store.box(boxID)
		if err != nil {
			writeErr(w, err)
			return
		}
		if b.State == api.BoxRunning {
			writeJSONErrorCode(w, http.StatusConflict, "box_running", "sleep the box before restoring in place")
			return
		}
		raw, _ := json.Marshal(api.IDParams{ID: boxID})
		res, err := s.boxWake(r.Context(), raw, nil)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.enrichBox(res.(api.Box)))
		return
	}
	writeJSONErrorCode(w, http.StatusBadRequest, "invalid", fmt.Sprintf("invalid restore mode %q (want \"in_place\" or \"new_box\")", req.Mode))
}

// ── Thread rename/delete, Worker drain/undrain, Agents, Usage, Config validate ──

type threadRenameHTTPRequest struct {
	Title string `json:"title"`
}

type threadRenamedHTTPResponse struct {
	Box   string `json:"box"`
	N     int    `json:"n"`
	Title string `json:"title"`
}

func (s *Server) httpRenameThread(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", "invalid thread number")
		return
	}
	req, err := decodeBody[threadRenameHTTPRequest](r, false)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	if !s.checkNoWake(w, r, id) {
		return
	}
	raw, _ := json.Marshal(api.ThreadTarget{Box: id, N: n, Title: strings.TrimSpace(req.Title)})
	if _, err := s.threadRename(r.Context(), raw, nil); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, threadRenamedHTTPResponse{Box: id, N: n, Title: strings.TrimSpace(req.Title)})
}

func (s *Server) httpDeleteThread(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", "invalid thread number")
		return
	}
	if !s.checkNoWake(w, r, id) {
		return
	}
	raw, _ := json.Marshal(api.ThreadTarget{Box: id, N: n})
	if _, err := s.threadRm(r.Context(), raw, nil); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deletedHTTPResponse{Deleted: true})
}

type workerDrainHTTPResponse struct {
	ID       string `json:"id"`
	Draining bool   `json:"draining"`
}

type workerLogsHTTPResponse struct {
	ID   string `json:"id"`
	Logs string `json:"logs"`
}

func (s *Server) httpWorkerDrain(draining bool) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
		id := r.PathValue("id")
		if err := s.store.setDraining(id, draining); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, workerDrainHTTPResponse{ID: id, Draining: draining})
	}
}

// httpWorkerLogs answers a machine's hutchd log: as JSON, or with follow=true
// as server-sent events, one "log" event per line.
func (s *Server) httpWorkerLogs(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	q := r.URL.Query()
	p := api.MachineLogsParams{ID: r.PathValue("id"), Lines: parseClampedInt(q.Get("lines"), 0, 0, 1<<20), Since: q.Get("since"),
		Follow: strings.EqualFold(q.Get("follow"), "true") || q.Get("follow") == "1"}
	wk, err := s.worker(p.ID)
	if err != nil {
		writeErr(w, rpc.Errorf(rpc.NotFound, "%v", err))
		return
	}
	if !p.Follow {
		var stdout bytes.Buffer
		if _, err := rpc.Exec(r.Context(), wk.sess, api.MachineLogs, p, &stdout, io.Discard); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, workerLogsHTTPResponse{ID: p.ID, Logs: stdout.String()})
		return
	}
	flush := startSSE(w)
	err = rpc.Stream(r.Context(), wk.sess, api.MachineLogs, p, func(f rpc.Frame) error {
		if f.Type != rpc.FrameStdout {
			return nil
		}
		for _, line := range strings.Split(strings.TrimSuffix(string(f.Data), "\n"), "\n") {
			if _, err := fmt.Fprintf(w, "event: log\ndata: %s\n\n", line); err != nil {
				return err
			}
		}
		flush()
		return nil
	})
	if err != nil && r.Context().Err() == nil {
		b, _ := json.Marshal(map[string]string{"error": err.Error()})
		fmt.Fprintf(w, "event: error\ndata: %s\n\n", b)
	}
}

func (s *Server) machineMetricsRPC(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.IDParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	res, err := s.machineMetrics(p.ID)
	if err != nil {
		return nil, rpc.Errorf(rpc.NotFound, "%v", err)
	}
	return res, nil
}

func (s *Server) httpWorkerMetrics(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := s.machineMetrics(r.PathValue("id"))
	if err != nil {
		writeErr(w, rpc.Errorf(rpc.NotFound, "%v", err))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type enrollHTTPRequest struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	SSH     string `json:"ssh"`
}

// enrollHTTPResponse is what joins a machine: JoinCmd to run on it, or CLICmd
// to run here with SSH access to it.
type enrollHTTPResponse struct {
	Lead    string `json:"lead"`
	Token   string `json:"token"`
	Name    string `json:"name"`
	JoinCmd string `json:"join_cmd"`
	CLICmd  string `json:"cli_cmd"`
}

func (s *Server) httpWorkerEnroll(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	req, err := decodeBody[enrollHTTPRequest](r, true)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	addr := strings.TrimSpace(req.Address)
	if addr == "" {
		// Fall back to the HTTP host the browser reached (e.g. Tailscale IP / MagicDNS).
		host := r.Host
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			host = h
		}
		addr = host
	}
	raw, _ := json.Marshal(api.MachineTokenParams{
		Address: addr,
		SSH:     strings.TrimSpace(req.SSH),
	})
	res, err := s.machineToken(r.Context(), raw, nil)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "enroll_failed", err.Error())
		return
	}
	tok := res.(api.MachineTokenResult)
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "worker-02"
	}
	writeJSON(w, http.StatusCreated, enrollHTTPResponse{
		Lead:    tok.Lead,
		Token:   tok.Token,
		Name:    name,
		JoinCmd: fmt.Sprintf("sudo hutchd join --lead %s --token %s --name %s && sudo systemctl restart hutchd", tok.Lead, tok.Token, name),
		CLICmd:  fmt.Sprintf("hutch machine add %s --name %s", firstNonEmpty(strings.TrimSpace(req.SSH), "<ssh-host>"), name),
	})
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (s *Server) httpWorkerRemove(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	lost := strings.EqualFold(r.URL.Query().Get("lost"), "true") || r.URL.Query().Get("lost") == "1"
	raw, _ := json.Marshal(api.MachineRmParams{ID: id, Lost: lost})
	if _, err := s.workerRm(r.Context(), raw, nil); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deletedHTTPResponse{Deleted: true})
}

type workerLeadHTTPRequest struct {
	Address string `json:"address" doc:"The host the other machines dial to reach the new lead. Its own machine.address wins; without either, its SSH host, else the address its link connection comes from"`
}

type workerLeadHTTPResponse struct {
	ID         string `json:"id" doc:"The machine that leads now"`
	Name       string `json:"name"`
	Address    string `json:"address" doc:"The host the other machines dial it at"`
	ConsoleURL string `json:"console_url" doc:"Where the console is served next: the same URL over the lead's tailnet node, which moves with the lead, else the new lead's own api.listen; empty when it has none"`
}

// httpWorkerLead hands the lead to a connected machine, like hutch machine
// lead. It answers once that machine has the database, before this one leaves
// the tailnet and restarts as its worker. The handover pauses writes itself,
// so the route is outside handoverGate.
func (s *Server) httpWorkerLead(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	req, err := decodeBody[workerLeadHTTPRequest](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	id := r.PathValue("id")
	p := api.MachineLeadParams{ID: id, Address: strings.TrimSpace(req.Address)}
	if p.Address == "" {
		p.Address = s.workerHost(id)
	}
	answered := false
	// A browser going away mustn't call the handover off halfway.
	err = s.handOver(context.WithoutCancel(r.Context()), p, nil, func(lead api.Worker, address string) {
		answered = true
		// The handler returns after the tailnet node has gone, so the answer
		// mustn't need its return to end.
		writeJSONNow(w, workerLeadHTTPResponse{ID: id, Name: lead.Name, Address: address, ConsoleURL: s.nextConsoleURL(r, id, address)})
		if viaTailnet(r) {
			// The answer goes back over the node this machine is about to stop.
			time.Sleep(500 * time.Millisecond)
		}
	})
	switch {
	case err != nil && answered:
		log.Printf("handover: %v", err)
	case err != nil:
		writeErr(w, err)
	}
}

// writeJSONNow answers 200 with v, sized and flushed, so the caller has the
// whole answer while the handler goes on.
func writeJSONNow(w http.ResponseWriter, v any) {
	body, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	_ = http.NewResponseController(w).Flush()
}

// workerHost is the host a connected machine is reached at, for a handover
// that names none: the host of its SSH target when that resolves here, else
// the address its link connection comes from.
func (s *Server) workerHost(id string) string {
	ws, _ := s.store.workers()
	for _, w := range ws {
		if w.ID != id || w.SSH == "" {
			continue
		}
		h := strings.TrimPrefix(w.SSH, "ssh://")
		if _, rest, ok := strings.Cut(h, "@"); ok {
			h = rest
		}
		if host, _, err := net.SplitHostPort(h); err == nil {
			h = host
		}
		if net.ParseIP(strings.Trim(h, "[]")) != nil {
			return h
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := net.DefaultResolver.LookupHost(ctx, h)
		cancel()
		if err == nil {
			return h
		}
	}
	if c, err := s.worker(id); err == nil && c.sess != nil {
		if host, _, err := net.SplitHostPort(c.sess.RemoteAddr().String()); err == nil {
			return host
		}
	}
	return ""
}

// nextConsoleURL is where the console is served once the machine id at
// address leads. The tailnet node moves with the lead, under the same name and
// addresses, so a caller that came over it stays where it is; anyone else
// goes to the new lead's own api.listen.
func (s *Server) nextConsoleURL(r *http.Request, id, address string) string {
	if viaTailnet(r) {
		return "http://" + r.Host + "/"
	}
	cfg, err := s.settingsOn(id)
	if err != nil || !cfg.Bool("api.web") {
		return ""
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(cfg.String("api.listen")))
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = address
	}
	return "http://" + net.JoinHostPort(host, port) + "/"
}

func (s *Server) httpAuthUsage(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := s.authUsage(r.Context(), nil, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpListModels(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := s.modelLists(r.Context(), r.URL.Query().Get("profile"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// httpAuthSet seals an API key, or a custom provider with its key, on hutchd.
// The key is never sent back: the answer is the login's status.
func (s *Server) httpAuthSet(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := profileBody(r, func(p *api.AuthSetParams, name string) { p.Profile = name })
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if p.Kind == "" {
		p.Kind = "api_key"
	}
	rec, err := s.authRecordFor(&p)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if rec.Profile, err = s.resolveProfile(p.Profile); err != nil {
		writeErr(w, err)
		return
	}
	entry, err := s.storeAuth(r.Context(), rec, p.APIKey)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (s *Server) httpAuthUse(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.AuthUseParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, _ := json.Marshal(p)
	res, err := s.authUse(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type authRemovedHTTPResponse struct {
	Removed string `json:"removed"`
}

// httpAuthRm removes a login, a sealed key or a provider (?name=&kind=), and
// revokes it on every machine. kind=api_key removes only a sealed key and keeps
// a captured login; kind=provider names a provider.
func (s *Server) httpAuthRm(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	q := r.URL.Query()
	p := api.AuthRmParams{Name: strings.TrimSpace(q.Get("name")), Kind: q.Get("kind"), Profile: pathProfile(r), Account: q.Get("account")}
	if p.Name == "" {
		writeJSONError(w, http.StatusBadRequest, "name is required")
		return
	}
	if p.Kind != "" && p.Kind != "api_key" && p.Kind != "provider" && p.Kind != "oauth" {
		writeJSONError(w, http.StatusBadRequest, "kind must be api_key, oauth, provider, or empty")
		return
	}
	if _, _, _, err := parseAuthTarget(p.Name, p.Kind); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, _ := json.Marshal(p)
	if _, err := s.authRm(r.Context(), raw, nil); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, authRemovedHTTPResponse{Removed: p.Name})
}

type agentAPIKeySlot struct {
	Name   string   `json:"name"`
	Env    string   `json:"env"`
	Hosts  []string `json:"hosts"`
	Label  string   `json:"label,omitempty"`
	KeyURL string   `json:"key_url,omitempty"`
}

type agentInfo struct {
	Name          string            `json:"name"`
	Builtin       bool              `json:"builtin"`
	Authenticated bool              `json:"authenticated"`
	Hosts         []string          `json:"hosts,omitempty"`
	SyncPaths     []string          `json:"sync_paths,omitempty"`
	APIKeys       []agentAPIKeySlot `json:"api_keys,omitempty"`
	Threads       int               `json:"threads"`
	// DefaultModel is the credential profile's model for the agent when a
	// thread or run gives none. Empty for the agent's own default.
	DefaultModel string `json:"default_model,omitempty"`
	// Default marks the profile's default agent, which runs when none is given.
	Default bool `json:"default,omitempty"`

	DisplayName  string                             `json:"display_name,omitempty"`
	DisplayOrder int                                `json:"display_order,omitempty"`
	Providers    map[string][]agents.CredentialKind `json:"providers,omitempty"`
	Protocols    []string                           `json:"protocols"`
	// DefaultProvider is where its threads send requests when none names a
	// provider, in the profile; empty for the agent's own credentials.
	DefaultProvider string              `json:"default_provider,omitempty"`
	Credential      api.AgentCredential `json:"credential"`
}

func (s *Server) httpListAgents(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	set, err := s.adapters()
	if err != nil {
		set = agents.Builtin()
	}
	prof, err := s.resolveProfile(r.URL.Query().Get("profile"))
	if err == nil {
		err = s.allowProfile(r.Context(), prof)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	defaultAgent := s.profileDefaultAgent(prof)
	authed := map[string]bool{}
	raw, _ := json.Marshal(api.AuthStatusParams{Profile: prof})
	if res, err := s.authStatus(r.Context(), raw, nil); err == nil {
		if st, ok := res.(api.AuthStatusResult); ok {
			for _, e := range st.Entries {
				if e.Health != "" && e.Health != "missing" {
					if e.Adapter != "" {
						authed[e.Adapter] = true
					}
					authed[e.Name] = true
				}
			}
		}
	}
	threadCounts := map[string]int{}
	if res, err := s.boxList(r.Context(), nil, nil); err == nil {
		for _, b := range res.([]api.Box) {
			for _, th := range b.Threads {
				if th.Agent != "" {
					threadCounts[th.Agent]++
				}
			}
		}
	}
	out := make([]agentInfo, 0)
	for _, a := range set.Sorted() {
		if !a.Agent() {
			continue
		}
		var paths []string
		for _, src := range a.Config {
			if src.File != "" && !slices.Contains(paths, src.File) {
				paths = append(paths, src.File)
			}
		}
		var slots []agentAPIKeySlot
		for _, slot := range a.APIKeySlotOrder {
			spec := a.APIKeys[slot]
			slots = append(slots, agentAPIKeySlot{
				Name:   slot,
				Env:    spec.Env,
				Hosts:  spec.Hosts,
				Label:  spec.Label,
				KeyURL: spec.KeyURL,
			})
		}
		info := agentInfo{
			Name:          a.Name,
			DisplayName:   a.DisplayName,
			DisplayOrder:  a.DisplayOrder,
			Providers:     a.Providers,
			Protocols:     append([]string{}, a.Protocols...),
			Builtin:       agents.Builtin()[a.Name] != nil,
			Authenticated: authed[a.Name],
			Hosts:         a.EffectiveHosts(),
			SyncPaths:     paths,
			APIKeys:       slots,
			Threads:       threadCounts[a.Name],
		}
		info.Default = defaultAgent == a.Name
		info.DefaultProvider = s.defaultProvider(prof, a.Name)
		s.keysMu.Lock()
		info.Credential, err = s.agentCredential(prof, a)
		s.keysMu.Unlock()
		if err != nil {
			writeErr(w, err)
			return
		}
		if a.Model != "" {
			info.DefaultModel = s.profileModel(prof, a.Name)
		}
		out = append(out, info)
	}
	writeJSON(w, http.StatusOK, out)
}

type configValidateHTTPRequest struct {
	Name    string `json:"name"`
	On      string `json:"on"`
	Content string `json:"content"`
}

// configValidateHTTPResponse is ok, or the errors that stop the document saving.
type configValidateHTTPResponse struct {
	OK     bool          `json:"ok"`
	Errors []configError `json:"errors"`
}

type configError struct {
	Line    int    `json:"line"`
	Key     string `json:"key,omitempty"`
	Message string `json:"message"`
}

func (s *Server) httpConfigValidate(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	req, err := decodeBody[configValidateHTTPRequest](r, false)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	layer, ok := configLayers[req.Name]
	if !ok {
		writeJSON(w, http.StatusOK, configValidateHTTPResponse{Errors: []configError{{Line: 1, Message: fmt.Sprintf("unknown config %q", req.Name)}}})
		return
	}
	d, err := config.Parse(layer, req.Name+" config", []byte(req.Content))
	if err != nil {
		writeJSON(w, http.StatusOK, configValidateHTTPResponse{Errors: []configError{{Line: 1, Message: err.Error()}}})
		return
	}
	if req.On != "" {
		if req.Name != "machine" {
			writeJSON(w, http.StatusOK, configValidateHTTPResponse{Errors: []configError{{Line: 1, Message: "only machine config is set per machine"}}})
			return
		}
		for _, k := range d.Keys() {
			if !config.PerMachine(k) {
				writeJSON(w, http.StatusOK, configValidateHTTPResponse{Errors: []configError{{Line: 1, Key: k, Message: fmt.Sprintf("%s is fleet-wide and cannot be set per machine", k)}}})
				return
			}
		}
	}
	writeJSON(w, http.StatusOK, configValidateHTTPResponse{OK: true, Errors: []configError{}})
}

// oauthAdapter is an adapter the console can log in, and how.
type oauthAdapter struct {
	Name  string           `json:"name"`
	Agent bool             `json:"agent"`
	Flow  agents.OAuthFlow `json:"flow,omitempty"` // empty: needs the advanced fields
}

// httpOAuthAdapters lists every adapter for the OAuth wizard; Flow is set on
// those that declare host-side OAuth, so the wizard needs nothing more.
func (s *Server) httpOAuthAdapters(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	set, err := s.allAdapters()
	if err != nil {
		writeErr(w, err)
		return
	}
	out := make([]oauthAdapter, 0, len(set))
	for _, a := range set.Sorted() {
		o := oauthAdapter{Name: a.Name, Agent: a.Agent()}
		if a.OAuth != nil {
			o.Flow = a.OAuth.Flow
		}
		out = append(out, o)
	}
	writeJSON(w, http.StatusOK, out)
}

// httpOAuthStart starts a host-side OAuth login. A Device Flow is then
// polled by hutchd itself, since approval can take minutes; the page asks
// GET /v1/auth/oauth/{id} for the outcome. A PKCE login finishes with
// POST /v1/auth/oauth/{id}/complete.
func (s *Server) httpOAuthStart(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := profileBody(r, func(p *api.AuthOAuthStartParams, name string) { p.Profile = name })
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.serveOAuthStart(w, r, p)
}

// serveOAuthStart starts the host-side OAuth login p asks for and answers
// with how to finish it.
func (s *Server) serveOAuthStart(w http.ResponseWriter, r *http.Request, p api.AuthOAuthStartParams) {
	sess, res, err := s.startOAuth(r.Context(), p)
	if err != nil {
		if errors.As(err, new(oauthInputError)) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
		} else {
			writeJSONError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	var ctx context.Context
	if sess.flow == agents.OAuthDevice {
		ctx, sess.cancel = context.WithDeadline(context.Background(), sess.expiresAt)
	}
	if err := s.addOAuthSession(sess); err != nil {
		if sess.cancel != nil {
			sess.cancel()
		}
		writeJSONError(w, http.StatusTooManyRequests, err.Error())
		return
	}
	if sess.cancel != nil {
		go s.pollWebDevice(ctx, sess)
	}
	writeJSON(w, http.StatusOK, res)
}

// pollWebDevice waits for the user to approve a Device Flow, seals the login,
// and leaves the outcome on the session for the page to collect.
func (s *Server) pollWebDevice(ctx context.Context, sess *oauthSession) {
	defer sess.cancel()
	live := func() bool { return s.oauthSessions[sess.id] == sess }
	tok, err := auth.PollDevice(ctx, sess.deviceCfg, sess.deviceSess)
	if errors.Is(err, context.DeadlineExceeded) {
		err = errors.New("device code expired before approval")
	}
	var entry api.AuthEntry
	if err == nil {
		s.mu.Lock()
		ok := live()
		s.mu.Unlock()
		if !ok {
			return // cancelled while the token arrived
		}
		if !s.gate.enter() {
			err = errors.New("this machine is handing the lead to another: sign in again in a minute")
		} else {
			storeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			entry, err = s.storeHostOAuthToken(storeCtx, sess, tok)
			cancel()
			s.gate.leave()
		}
	}
	s.mu.Lock()
	if live() {
		sess.done, sess.entry, sess.err = true, entry, err
		sess.expiresAt = time.Now().UTC().Add(2 * time.Minute)
	}
	s.mu.Unlock()
}

type oauthStatus struct {
	State     string         `json:"state"` // pending, done, or error
	Entry     *api.AuthEntry `json:"entry,omitempty"`
	Error     string         `json:"error,omitempty"`
	ExpiresAt time.Time      `json:"expires_at"`
}

// httpOAuthStatus reports an OAuth login. A finished one is reported once.
func (s *Server) httpOAuthStatus(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	s.mu.Lock()
	sess := s.oauthSessions[id]
	var st oauthStatus
	switch {
	case sess == nil || time.Now().UTC().After(sess.expiresAt):
	case sess.done:
		delete(s.oauthSessions, id)
		if sess.err != nil {
			st = oauthStatus{State: "error", Error: sess.err.Error()}
		} else {
			e := sess.entry
			st = oauthStatus{State: "done", Entry: &e}
		}
	default:
		st = oauthStatus{State: "pending", ExpiresAt: sess.expiresAt}
	}
	s.mu.Unlock()
	if st.State == "" {
		writeJSONError(w, http.StatusNotFound, "OAuth login not found or expired; start again")
		return
	}
	writeJSON(w, http.StatusOK, st)
}

type oauthCompleteHTTPRequest struct {
	CallbackURL string `json:"callback_url" doc:"The redirect URL the browser landed on, or the code it shows"`
}

// httpOAuthComplete finishes a PKCE login with the pasted redirect URL or
// code. A malformed paste or a state mismatch keeps the login open to retry.
func (s *Server) httpOAuthComplete(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	body, err := decodeBody[oauthCompleteHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	sess := s.oauthSessions[id]
	if sess != nil && time.Now().UTC().After(sess.expiresAt) {
		sess = nil
	}
	s.mu.Unlock()
	if sess == nil {
		writeJSONError(w, http.StatusNotFound, "OAuth login not found or expired; start again")
		return
	}
	if sess.flow != agents.OAuthPKCE {
		writeJSONError(w, http.StatusBadRequest, "a device login finishes by itself once you approve it")
		return
	}
	code, err := auth.ParseCallbackURL(strings.TrimSpace(body.CallbackURL), sess.pkceSess.State)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	if s.oauthSessions[id] != sess {
		sess = nil
	} else {
		delete(s.oauthSessions, id) // a code is good for one exchange
	}
	s.mu.Unlock()
	if sess == nil {
		writeJSONError(w, http.StatusNotFound, "OAuth login already completed")
		return
	}
	tok, err := auth.ExchangePKCE(r.Context(), sess.pkceCfg, sess.pkceSess, code)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	entry, err := s.storeHostOAuthToken(r.Context(), sess, tok)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

type oauthCancelHTTPResponse struct {
	Cancelled bool `json:"cancelled"`
}

// httpOAuthCancel drops an OAuth login and stops its poller.
func (s *Server) httpOAuthCancel(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	s.mu.Lock()
	sess := s.oauthSessions[id]
	delete(s.oauthSessions, id)
	s.mu.Unlock()
	if sess != nil && sess.cancel != nil {
		sess.cancel()
	}
	writeJSON(w, http.StatusOK, oauthCancelHTTPResponse{Cancelled: sess != nil})
}
