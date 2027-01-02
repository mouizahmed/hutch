package server

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Each box port's preview has an address of its own: its app is at the root, and
// one box's page can't read another's.

const (
	previewCookiePrefix = "hutch_preview_"
	previewCodeTTL      = 2 * time.Minute
	previewGrantTTL     = 12 * time.Hour
	previewWakePrefix   = "/_hutch_wake"
)

// previewBy is the sign-in that made a link; empty for the CLI's.
type previewBy struct {
	token, login string
	tags         []string
}

type boxPort struct {
	box  string
	port int
}

type previewCodeEntry struct {
	boxPort
	by      previewBy
	expires time.Time
}

// A few box names aren't host names. "_" is in none, so it stands for the "-" that stops them.
func previewName(at boxPort) string {
	label := at.box
	if strings.HasPrefix(label, "xn--") {
		label = "xn__" + label[4:]
	}
	if strings.HasSuffix(label, "-") {
		label = label[:len(label)-1] + "_"
	}
	return fmt.Sprintf("%d.%s.localhost", at.port, label)
}

func (s *Server) node() *tailnetNode {
	s.tailnetMu.Lock()
	defer s.tailnetMu.Unlock()
	return s.tailnetNode
}

func hostName(hostport string) string {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
}

func loopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || ip != nil && ip.IsLoopback()
}

// cookieName gives HTTPS a name of its own, which plain http can't set.
func cookieName(base string, r *http.Request) string {
	if secureRequest(r) {
		return "__Host-" + base
	}
	return base
}

// Cookies ignore ports, so the box and its port are in the name.
func previewCookie(r *http.Request, at boxPort) string {
	return cookieName(fmt.Sprintf("%s%s_%d", previewCookiePrefix, at.box, at.port), r)
}

type previewLinkHTTPResponse struct {
	URL            string `json:"url"`
	PreviewOrigin  string `json:"preview_origin,omitempty"`
	SeparateOrigin bool   `json:"separate_origin"`
	Note           string `json:"note,omitempty" doc:"Something to tell the user, such as that the preview has moved to another port"`
}

func (s *Server) httpPortPreviewLink(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	id := r.PathValue("id")
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || port < 1 || port > 65535 {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", "invalid port")
		return
	}
	if _, err := s.store.box(id); err != nil {
		writeErr(w, err)
		return
	}
	s.writePreviewLink(w, r, tok, port, s.previewOrigin)
}

func (s *Server) desktopBox(id string) (api.Box, error) {
	b, err := s.store.box(id)
	if err == nil && !b.Desktop {
		err = rpc.Errorf(rpc.NoDesktop, "%s has no desktop: add one to it, or for every new box of its environment, set desktop = true in its hutch.toml and publish its template", b.ID)
	}
	return b, err
}

func (s *Server) httpDesktopLink(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	if _, err := s.desktopBox(r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	s.writePreviewLink(w, r, tok, guestproto.DesktopPort, s.desktopOrigin)
}

func (s *Server) writePreviewLink(w http.ResponseWriter, r *http.Request, tok *api.APIToken, port int, originOf func(*http.Request, boxPort) (origin, note string, err error)) {
	id := r.PathValue("id")
	if _, _, inbound := s.store.boxNetwork(id); inbound == api.InboundLocked {
		writeJSONErrorCode(w, http.StatusForbidden, "inbound_locked", "inbound port previews are locked for this box")
		return
	}
	if !s.checkNoWake(w, r, id) {
		return
	}
	origin, note, err := originOf(r, boxPort{id, port})
	if err != nil {
		writeErr(w, err)
		return
	}
	if origin == "" {
		writeJSON(w, http.StatusOK, previewLinkHTTPResponse{URL: fmt.Sprintf("/v1/boxes/%s/ports/%d/", url.PathEscape(id), port)})
		return
	}
	var by previewBy
	// The CLI's socket and hutch mcp bring a token with no ID.
	if tok.ID != "" && !strings.HasPrefix(tok.ID, tailscaleTokenPrefix) {
		by.token = tok.ID
	}
	if ts := tailscaleCaller(r); ts != nil {
		by.login, by.tags = ts.Login, ts.Tags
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
	s.previewCodes[code] = previewCodeEntry{boxPort: boxPort{id, port}, by: by, expires: now.Add(previewCodeTTL)}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, previewLinkHTTPResponse{URL: origin + "/_hutch_preview?code=" + code, PreviewOrigin: origin, SeparateOrigin: true, Note: note})
}

// previewHost is how r's caller reaches this machine's preview ports; "" when
// there are none. The CLI names no host, so its is the listener's own.
func (s *Server) previewHost(r *http.Request) (scheme, host string, err error) {
	listen := s.resolvePreviewListen()
	lhost, _, _ := net.SplitHostPort(listen)
	lhost = cmp.Or(lhost, "0.0.0.0")
	cli := r.Context().Value(cliCaller{}) != nil
	if listen == "" && (s.node() == nil || !cli && !viaTailnet(r)) {
		return "", "", nil
	}
	if cli && listen == "" {
		st, err := s.tailnetStatusNow(r.Context())
		if err != nil {
			return "", "", err
		}
		u, err := url.Parse(st.URL)
		if err != nil {
			return "", "", nil
		}
		return "http", u.Hostname(), nil
	}
	if cli {
		return "http", lhost, nil
	}
	scheme, host = "http", hostName(r.Host)
	if secureRequest(r) {
		scheme = "https"
	}
	if listen != "" && loopbackHost(host) && !onLoopback(lhost) {
		host = lhost
	}
	return scheme, host, nil
}

// onLoopback is whether a listener on host takes loopback connections.
func onLoopback(host string) bool {
	ip := net.ParseIP(host)
	return loopbackHost(host) || ip != nil && ip.IsUnspecified()
}

// previewOrigin is at's, as r's caller reaches this machine; "" when previews
// have no origin of their own.
func (s *Server) previewOrigin(r *http.Request, at boxPort) (origin, note string, err error) {
	scheme, host, err := s.previewHost(r)
	if err != nil || host == "" {
		return "", "", err
	}
	if _, lport, err := net.SplitHostPort(s.resolvePreviewListen()); err == nil && onLoopback(host) {
		return "http://" + net.JoinHostPort(previewName(at), lport), "", nil
	}
	port, note, err := s.previewPort(at, s.node())
	if err != nil {
		return "", "", err
	}
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port)), note, nil
}

// desktopOrigin is previewOrigin where a browser runs the desktop's page: on
// HTTPS or localhost only.
func (s *Server) desktopOrigin(r *http.Request, at boxPort) (origin, note string, err error) {
	origin, note, err = s.previewOrigin(r, at)
	if err != nil {
		return "", "", err
	}
	scheme, host, _ := strings.Cut(origin, "://")
	secure := scheme == "https" || loopbackHost(hostName(host))
	// The CLI's localhost needs a tunnel, and the tailnet doesn't.
	if secure && r.Context().Value(cliCaller{}) == nil {
		return origin, note, nil
	}
	if node, name := s.tailnetHTTPS(r.Context()); name != "" {
		port, moved, err := s.previewPort(at, node)
		return "https://" + net.JoinHostPort(name, strconv.Itoa(port)), cmp.Or(note, moved), err
	}
	if !secure {
		return "", "", rpc.Errorf(rpc.NeedsHTTPS, "a desktop opens only over HTTPS or on localhost, and this machine has no such address: put it on a tailnet with HTTPS certificates (hutch machine tailnet up), or open its desktop from the console over an HTTPS reverse proxy or an SSH tunnel; see https://docs.usehutch.dev/networking#open-a-desktop")
	}
	return origin, note, nil
}

func (s *Server) reservedPorts(node *tailnetNode) []string {
	ports := []string{"443"}
	if cfg, err := s.settings(); err == nil {
		ports = append(ports, strconv.FormatInt(cfg.Int("machine.link_port"), 10))
	}
	for _, addr := range []string{s.resolveHTTPListen(), s.resolvePreviewListen()} {
		if _, p, err := net.SplitHostPort(addr); err == nil {
			ports = append(ports, p)
		}
	}
	if node != nil {
		ports = append(ports, node.apiPort)
	}
	return ports
}

// A new port is the next in turn, which puts off the reuse of a removed box's.
func (s *Server) previewPort(at boxPort, node *tailnetNode) (port int, note string, err error) {
	cfg, err := s.settings()
	if err != nil {
		return 0, "", err
	}
	setting := cfg.String("api.preview_ports")
	lo, hi, err := config.PortRange(setting)
	if err != nil {
		return 0, "", rpc.Errorf(rpc.Invalid, "api.preview_ports: %v", err)
	}
	reserved := s.reservedPorts(node)
	usable := func(p int) bool { return p >= lo && p <= hi && !slices.Contains(reserved, strconv.Itoa(p)) }

	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	taken, last, err := s.store.previewPorts()
	if err != nil {
		return 0, "", err
	}
	had := taken[at]
	if had != 0 {
		shared, err := s.store.shared(at, time.Now().UTC())
		if err != nil {
			return 0, "", err
		}
		err = errors.New("it isn't in api.preview_ports now, or Hutch uses it")
		if shared || usable(had) {
			err = s.openBoxPort(had, node)
		}
		if err == nil {
			return had, "", nil
		}
		// Someone has pointed a tunnel at it.
		if shared {
			return 0, "", rpc.Errorf(rpc.Unavailable, "%s's port %d is shared on port %d, which can't be listened on (%v): free that port, or revoke the shares to move it", at.box, at.port, had, err)
		}
		note = fmt.Sprintf("the preview of %s's port %d has moved off port %d, which can't be listened on (%v): tabs and bookmarks on it won't work", at.box, at.port, had, err)
		log.Print(note)
	}
	if last < lo || last > hi {
		last = hi
	}
	used := map[int]bool{}
	for _, p := range taken {
		used[p] = true
	}
	for i := range hi - lo + 1 {
		p := lo + (last-lo+1+i)%(hi-lo+1)
		if used[p] || !usable(p) || s.openBoxPort(p, node) != nil {
			continue
		}
		return p, note, s.store.setPreviewPort(at, p)
	}
	return 0, "", rpc.Errorf(rpc.Unavailable, "no preview port is free: every port of api.preview_ports (%s) has a preview or is in use; widen it, or remove a box that has one", setting)
}

// openBoxPort needs previewMu.
func (s *Server) openBoxPort(port int, node *tailnetNode) error {
	s.previewWatch.Do(func() { go s.closeGoneBoxPorts(s.runCtx()) })
	s.mu.Lock()
	listen := s.previewListen
	s.mu.Unlock()
	serve := func(ln net.Listener) *http.Server {
		hs := &http.Server{Handler: s.boxPortHandler(port), ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = hs.Serve(ln) }()
		return hs
	}
	var opened *http.Server
	if host, _, err := net.SplitHostPort(listen); err == nil && s.boxPorts[port] == nil {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return err
		}
		opened = serve(ln)
		s.boxPorts[port] = opened
	}
	if node != nil && node.boxPorts[port] == nil {
		ln, err := node.listen(strconv.Itoa(port))
		if err != nil {
			if opened != nil {
				_ = opened.Close()
				delete(s.boxPorts, port)
			}
			return err
		}
		node.boxPorts[port] = serve(ln)
	}
	return nil
}

// restoreBoxPorts opens the ports previews have and returns why any can't be.
func (s *Server) restoreBoxPorts(node *tailnetNode) map[boxPort]error {
	ports, _, err := s.store.previewPorts()
	if err != nil {
		return map[boxPort]error{{}: err}
	}
	failed := map[boxPort]error{}
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	for at, port := range ports {
		if err := s.openBoxPort(port, node); err != nil {
			failed[at] = fmt.Errorf("port %d: %w", port, err)
			log.Printf("preview of %s's port %d: %v", at.box, at.port, failed[at])
		}
	}
	return failed
}

func (s *Server) closeGoneBoxPorts(ctx context.Context) {
	tick := time.NewTicker(s.accessEvery)
	defer tick.Stop()
	for {
		changed := s.store.accessWatch()
		select {
		case <-ctx.Done():
		case <-changed:
		case <-tick.C:
		}
		node := s.node()
		s.previewMu.Lock()
		ports, _, err := s.store.previewPorts()
		if err == nil || ctx.Err() != nil {
			kept := map[int]bool{}
			for _, p := range ports {
				if kept[p] = ctx.Err() == nil; kept[p] {
					// It may have been in use before.
					_ = s.openBoxPort(p, node)
				}
			}
			maps := []map[int]*http.Server{s.boxPorts}
			if node != nil {
				maps = append(maps, node.boxPorts)
			}
			for _, m := range maps {
				for p, hs := range m {
					if !kept[p] {
						_ = hs.Close()
						delete(m, p)
					}
				}
			}
		}
		s.previewMu.Unlock()
		if ctx.Err() != nil {
			return
		}
	}
}

// PreviewHandler is apart from the console's, so a previewed app can't read the
// console's cookie or call /v1.
func (s *Server) PreviewHandler() http.Handler { return s.boxPortHandler(0) }

func (s *Server) boxPortHandler(port int) http.Handler {
	return s.previewGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.httpPreview(w, r, port) }))
}

// previewGuard refuses another page's requests: cookies ignore ports, so the
// browser sends a box's grant with them. A service worker would outlive its box
// on an address another box gets later.
func (s *Server) previewGuard(next http.Handler) http.Handler {
	return s.hostCheck(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Service-Worker") == "script" {
			http.Error(w, "service workers don't run in Hutch previews", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(r, origin) {
			http.Error(w, "refused as a request from another page", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// Port 0 is the shared listener, where the host name says which box port it is.
func (s *Server) previewAt(r *http.Request, port int) (at boxPort, ok bool, err error) {
	if port != 0 {
		return s.store.previewOn(port)
	}
	host := hostName(r.Host)
	number, rest, _ := strings.Cut(host, ".")
	at.port, _ = strconv.Atoi(number)
	at.box = strings.ReplaceAll(strings.TrimSuffix(rest, ".localhost"), "_", "-")
	return at, previewName(at) == host, nil
}

// httpPreview isn't behind a ServeMux, which would redirect an app's own paths
// that have "//" or "..".
func (s *Server) httpPreview(w http.ResponseWriter, r *http.Request, port int) {
	// Watched from before the check, so a change during it is seen.
	changed := s.store.accessWatch()
	at, ok, err := s.previewAt(r, port)
	switch {
	case err != nil:
		writeErr(w, err)
	case r.URL.Path == "/_hutch_share":
		s.httpShareExchange(w, r, at)
	case !ok:
		http.Error(w, "no preview is at this address; open it again from the Hutch Console", http.StatusUnauthorized)
	case r.URL.Path == "/_hutch_preview":
		s.httpPreviewExchange(w, r, at)
	default:
		s.httpPreviewPort(w, r, at, changed)
	}
}

func (s *Server) httpPreviewExchange(w http.ResponseWriter, r *http.Request, at boxPort) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	code := r.URL.Query().Get("code")
	now := time.Now().UTC()
	s.mu.Lock()
	entry, ok := s.previewCodes[code]
	delete(s.previewCodes, code)
	s.mu.Unlock()
	grant := "pg_" + randomHex(16)
	if ok = ok && entry.boxPort == at && !now.After(entry.expires); ok {
		if err := s.store.addPreviewGrant(hashSecret(grant), at, entry.by, now); err != nil {
			writeErr(w, err)
			return
		}
		// The sign-in that made the code may have ended since.
		_, err := s.previewGrantLive(hashSecret(grant), at)
		ok = err == nil
	}
	if !ok {
		http.Error(w, "preview link is invalid or expired; open it again from the Hutch Console", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     previewCookie(r, at),
		Value:    grant,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secureRequest(r),
		MaxAge:   int(previewGrantTTL.Seconds()),
	})
	// A new link is someone asking for the box.
	if err := s.wakeForPreview(r.Context(), at.box); err != nil {
		s.previewAsleep(w, at.box, "/", err)
		return
	}
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) wakeForPreview(ctx context.Context, box string) error {
	if !s.asleep(box) {
		return nil
	}
	cfg, err := s.settings()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Duration("ports.wake_wait"))
	defer cancel()
	_, err = s.awake(ctx, box)
	return err
}

func (s *Server) asleep(box string) bool {
	kind, _ := s.kindOf(box)
	b, err := s.store.box(box)
	return err == nil && (kind == holdSleep || kind != holdRestart && b.State.Sleeping())
}

var asleepPage = template.Must(template.New("asleep").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<title>{{.Box}} is asleep</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:32rem;margin:15vh auto;padding:0 1.5rem;overflow-wrap:anywhere}button{font:inherit;padding:.5rem 1.25rem}</style>
<h1>{{.Box}} is asleep</h1>
{{with .Failed}}<p role="alert">It didn't wake: {{.}}</p>
{{end}}<p>Wake it to see this preview.</p>
<form method="post" action="{{.Action}}"><button>Wake box</button></form>
`))

func (s *Server) previewAsleep(w http.ResponseWriter, box, path string, failed error) {
	page := struct{ Box, Action, Failed string }{Box: box, Action: previewWakePrefix + path}
	status := http.StatusConflict
	if failed != nil {
		page.Failed, status = rpc.Plain(failed), http.StatusServiceUnavailable
		if errors.Is(failed, context.DeadlineExceeded) {
			page.Failed = "it's taking a while, and may be waiting for room on its machine. Try again."
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	// With no-referrer the button's POST would say "Origin: null", which
	// previewGuard refuses.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.WriteHeader(status)
	_ = asleepPage.Execute(w, page)
}

func pageLoad(r *http.Request) bool {
	mode := r.Header.Get("Sec-Fetch-Mode")
	return r.Method == http.MethodGet && (mode == "" || mode == "navigate") &&
		strings.Contains(r.Header.Get("Accept"), "text/html")
}

// final is a definite no.
func (s *Server) previewGrantLive(hash string, at boxPort) (final bool, err error) {
	gone := errors.New("preview session expired; open preview again from Hutch Console")
	by, err := s.store.previewGrant(hash, at, time.Now().UTC())
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, gone
		}
		return false, err
	}
	if _, _, inbound := s.store.boxNetwork(at.box); inbound == api.InboundLocked {
		return true, errors.New("inbound port previews are locked for this box")
	}
	if by.token != "" {
		if live, err := s.store.tokenLive(by.token, time.Now().UTC()); err != nil || !live {
			return err == nil, gone
		}
	}
	if by.login == "" && by.tags == nil {
		return false, nil
	}
	cfg, err := s.settings()
	if err != nil {
		return false, err
	}
	allow := cfg.List("api.tailscale_allow")
	// With the list emptied, a token is enough again, and identity alone isn't.
	if len(allow) == 0 && by.token != "" || tailscaleAllowed(allow, by.login, by.tags) {
		return false, nil
	}
	return true, gone
}

func (s *Server) proxyWhile(w http.ResponseWriter, r *http.Request, prefix string, changed <-chan struct{}, check func() (bool, error)) {
	ctx, end := context.WithCancel(r.Context())
	defer end()
	go s.watchAccess(ctx, end, changed, check)
	s.proxyBoxPortRequest(w, r.WithContext(ctx), prefix, false, true)
}

func (s *Server) httpPreviewPort(w http.ResponseWriter, r *http.Request, at boxPort, changed <-chan struct{}) {
	refused := errors.New("unauthorized preview session; open preview from Hutch Console")
	r.SetPathValue("id", at.box)
	r.SetPathValue("port", strconv.Itoa(at.port))
	for _, c := range r.CookiesNamed(previewCookie(r, at)) {
		hash := hashSecret(c.Value)
		if _, err := s.previewGrantLive(hash, at); err != nil {
			refused = err
			continue
		}
		uri := r.URL.RequestURI()
		if path, ok := strings.CutPrefix(uri, previewWakePrefix); ok && strings.HasPrefix(path, "/") {
			s.previewWake(w, r, at.box, path)
			return
		}
		if s.asleep(at.box) {
			if pageLoad(r) {
				s.previewAsleep(w, at.box, uri, nil)
			} else {
				status := http.StatusConflict
				if at.port == guestproto.DesktopPort {
					// Selkies reloads its page on a 401, which gets the one above.
					status = http.StatusUnauthorized
				}
				writeAsleep(w, status, at.box, api.BoxAsleep)
			}
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), noWakeKey{}, true))
		s.proxyWhile(w, r, "", changed, func() (bool, error) { return s.previewGrantLive(hash, at) })
		return
	}
	// After the previews, which unlike shares never wake the box.
	for _, c := range r.Cookies() {
		if !strings.HasPrefix(c.Name, shareCookie(r, at)) {
			continue
		}
		hash, now := hashSecret(c.Value), time.Now().UTC()
		sh, err := s.store.shareByGrant(hash, now)
		if err != nil || sh.Box != at.box || sh.Port != at.port {
			refused = errShareEnded
			continue
		}
		s.store.touchShare(sh, now)
		s.proxyWhile(w, r, "", changed, func() (bool, error) {
			if _, _, inbound := s.store.boxNetwork(at.box); inbound == api.InboundLocked {
				return true, errInboundLocked(at.box)
			}
			_, err := s.store.shareByGrant(hash, time.Now().UTC())
			return errors.Is(err, errNoShare), err
		})
		return
	}
	http.Error(w, refused.Error(), http.StatusUnauthorized)
}

// previewWake is the asleep page's button. It goes back to path, so reloading
// the tab doesn't wake the box again.
func (s *Server) previewWake(w http.ResponseWriter, r *http.Request, box, path string) {
	if r.Method == http.MethodPost {
		if err := s.wakeForPreview(r.Context(), box); err != nil {
			s.previewAsleep(w, box, path, err)
			return
		}
	}
	// "//host" is another site's address.
	http.Redirect(w, r, "/"+strings.TrimLeft(path, "/"), http.StatusSeeOther)
}

func (s *store) previewPorts() (ports map[boxPort]int, last int, err error) {
	ports = map[boxPort]int{}
	rows, err := s.readDB.Query(`SELECT box_id, box_port, port FROM preview_ports`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var at boxPort
		var port int
		if err := rows.Scan(&at.box, &at.port, &port); err != nil {
			return nil, 0, err
		}
		ports[at] = port
	}
	if err := s.readDB.QueryRow(`SELECT port FROM preview_turn`).Scan(&last); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, 0, err
	}
	return ports, last, rows.Err()
}

func (s *store) previewOn(port int) (at boxPort, ok bool, err error) {
	err = s.readDB.QueryRow(`SELECT box_id, box_port FROM preview_ports WHERE port = ?`, port).Scan(&at.box, &at.port)
	if errors.Is(err, sql.ErrNoRows) {
		return at, false, nil
	}
	return at, err == nil, err
}

func (s *store) setPreviewPort(at boxPort, port int) error {
	if _, err := s.exec(`INSERT OR REPLACE INTO preview_ports (box_id, box_port, port) VALUES (?, ?, ?)`, at.box, at.port, port); err != nil {
		return err
	}
	_, err := s.exec(`INSERT OR REPLACE INTO preview_turn (id, port) VALUES (1, ?)`, port)
	return err
}

func (s *store) addPreviewGrant(hash string, at boxPort, by previewBy, now time.Time) error {
	if _, err := s.exec(`DELETE FROM preview_grants WHERE expires <= ?`, now); err != nil {
		return err
	}
	tags, err := json.Marshal(by.tags)
	if err != nil {
		return err
	}
	_, err = s.exec(`INSERT INTO preview_grants (hash, box_id, port, token, login, tags, expires) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		hash, at.box, at.port, by.token, by.login, string(tags), now.Add(previewGrantTTL))
	return err
}

func (s *store) previewGrant(hash string, at boxPort, now time.Time) (by previewBy, err error) {
	var tags string
	err = s.readDB.QueryRow(`SELECT token, login, tags FROM preview_grants WHERE hash = ? AND box_id = ? AND port = ? AND expires > ?`,
		hash, at.box, at.port, now).Scan(&by.token, &by.login, &tags)
	if err == nil {
		err = json.Unmarshal([]byte(tags), &by.tags)
	}
	return by, err
}

// A TLS handshake starts with 0x16, which no HTTP request does.
type tlsOrPlain struct {
	net.Listener
	cfg   *tls.Config
	conns chan net.Conn
	done  chan struct{}
	err   error // why done was closed
}

func serveTLSToo(ln net.Listener, cfg *tls.Config) net.Listener {
	l := &tlsOrPlain{Listener: ln, cfg: cfg, conns: make(chan net.Conn), done: make(chan struct{})}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				l.err = err
				close(l.done)
				return
			}
			// Apart, as a client may connect well before it sends anything.
			go l.sniff(c)
		}
	}()
	return l
}

func (l *tlsOrPlain) sniff(c net.Conn) {
	br := bufio.NewReader(c)
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	first, err := br.Peek(1)
	if err != nil {
		_ = c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	var conn net.Conn = &peekedConn{c, br}
	if first[0] == 0x16 {
		conn = tls.Server(conn, l.cfg)
	}
	select {
	case l.conns <- conn:
	case <-l.done:
		_ = conn.Close()
	}
}

func (l *tlsOrPlain) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, l.err
	}
}

type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }
