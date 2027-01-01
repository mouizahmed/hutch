package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
	"github.com/mouizahmed/hutch/internal/ws"
)

type wsClientControl struct {
	Type       string `json:"type"`
	Rows       int    `json:"rows,omitempty"`
	Cols       int    `json:"cols,omitempty"`
	Data       string `json:"data,omitempty"`
	Visibility string `json:"visibility,omitempty"`
	Visible    *bool  `json:"visible,omitempty"`
}

func parseClampedInt(raw string, def, minVal, maxVal int) int {
	if strings.TrimSpace(raw) == "" {
		return def
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return def
	}
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

// httpAttachBox upgrades GET /v1/boxes/{id}/attach to an RFC 6455 WebSocket
// bridged to a native v4 thread PTY (or a fresh bash PTY when ?shell=true).
//
// Upgrades before it connects to the guest, so that failing is a frame the
// browser can read, not an opaque handshake failure.
func (s *Server) httpAttachBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	if !s.checkNoWake(w, r, r.PathValue("id")) {
		return
	}
	id := r.PathValue("id")
	q := r.URL.Query()
	rows := parseClampedInt(q.Get("rows"), 24, 1, 500)
	cols := parseClampedInt(q.Get("cols"), 80, 1, 500)
	threadN := parseClampedInt(q.Get("thread"), 0, 0, 100000)
	shellMode := strings.EqualFold(q.Get("shell"), "true") || q.Get("shell") == "1"

	wsc, err := ws.Upgrade(w, r)
	if err != nil {
		return
	}
	defer wsc.Close()

	sendWSError := func(err error) {
		msg, _ := json.Marshal(map[string]any{"type": "error", "error": err.Error()})
		_ = wsc.WriteText(msg)
	}

	dialCtx, dialCancel := context.WithTimeout(r.Context(), 10*time.Second)
	worker, err := s.awake(dialCtx, id)
	dialCancel()
	if err != nil {
		sendWSError(err)
		return
	}

	var wc net.Conn
	if shellMode {
		wc, err = rpc.OpenStream(r.Context(), worker.sess, api.BoxPTY, api.PTYParams{
			ID:   id,
			Argv: []string{"sh", "-c", "cd /workspace 2>/dev/null; exec bash -l"},
			User: "dev",
			Term: "xterm-256color",
			Rows: rows,
			Cols: cols,
		})
	} else {
		wc, err = rpc.OpenStream(r.Context(), worker.sess, api.BoxAttach, api.AttachParams{
			ID:   id,
			N:    threadN,
			Rows: rows,
			Cols: cols,
		})
	}
	if err != nil {
		sendWSError(err)
		return
	}
	defer wc.Close()

	// Bound the initial guestproto handshake frame so a wedged guest cannot
	// hang the browser in "connecting" forever.
	_ = wc.SetReadDeadline(time.Now().Add(8 * time.Second))
	var first guestproto.Response
	readErr := wire.Read(wc, &first)
	_ = wc.SetReadDeadline(time.Time{})
	if readErr != nil {
		sendWSError(fmt.Errorf("open terminal: %w", readErr))
		return
	}
	if first.Type == guestproto.RespError {
		sendWSError(errors.New(first.Error))
		return
	}

	readyMsg, _ := json.Marshal(map[string]any{
		"type":   "ready",
		"box":    id,
		"thread": threadN,
		"shell":  shellMode,
		"rows":   rows,
		"cols":   cols,
	})
	if err := wsc.WriteText(readyMsg); err != nil {
		return
	}
	bridgeTerminalWS(r.Context(), wsc, wc, rows, cols)
}

// bridgeTerminalWS relays a guestproto terminal stream (Input in, Response out)
// to a browser WebSocket after the stream's first frame was accepted: binary
// frames are stdin, JSON text frames are resize/stdin/visibility controls, and
// guest exit/error frames end the socket with a JSON message. It closes both
// ends when ctx is canceled.
func bridgeTerminalWS(ctx context.Context, wsc *ws.Conn, wc net.Conn, rows, cols int) {
	var (
		writeMu  sync.Mutex
		wg       sync.WaitGroup
		lastRows = rows
		lastCols = cols
	)
	sendGuest := func(in guestproto.Input) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wire.Write(wc, in)
	}

	// The guest's end first, so nothing more typed reaches it.
	defer context.AfterFunc(ctx, func() {
		_ = wc.SetDeadline(time.Now())
		_ = wc.Close()
		_ = wsc.Close()
	})()

	stopPing := make(chan struct{})
	defer close(stopPing)
	go func() {
		tk := time.NewTicker(25 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-tk.C:
				if err := wsc.WriteFrame(ws.OpPing, nil); err != nil {
					_ = wsc.Close()
					return
				}
			case <-stopPing:
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			_ = wc.SetDeadline(time.Now())
			_ = wc.Close()
		}()
		for {
			op, data, err := wsc.ReadMessage()
			if err != nil {
				return
			}
			switch op {
			case ws.OpBinary:
				if len(data) > 0 {
					if err := sendGuest(guestproto.Input{Type: guestproto.InputStdin, Data: data}); err != nil {
						return
					}
				}
			case ws.OpText:
				var ctrl wsClientControl
				if err := json.Unmarshal(data, &ctrl); err != nil {
					continue
				}
				switch ctrl.Type {
				case "resize":
					if ctrl.Rows > 0 && ctrl.Cols > 0 && (ctrl.Rows != lastRows || ctrl.Cols != lastCols) {
						lastRows, lastCols = ctrl.Rows, ctrl.Cols
						if err := sendGuest(guestproto.Input{Type: guestproto.InputResize, Rows: ctrl.Rows, Cols: ctrl.Cols}); err != nil {
							return
						}
					}
				case "stdin":
					if ctrl.Data != "" {
						if err := sendGuest(guestproto.Input{Type: guestproto.InputStdin, Data: []byte(ctrl.Data)}); err != nil {
							return
						}
					}
				case "visibility":
					vis := ctrl.Visibility
					switch vis {
					case "active":
						vis = ""
					case "background":
						vis = guestproto.HiddenAway
					case "":
						if ctrl.Visible != nil && !*ctrl.Visible {
							vis = guestproto.HiddenAway
						}
					}
					if err := sendGuest(guestproto.Input{Type: guestproto.InputVisibility, Visibility: vis}); err != nil {
						return
					}
				}
			}
		}
	}()

	for {
		var resp guestproto.Response
		if err := wire.Read(wc, &resp); err != nil {
			break
		}
		switch resp.Type {
		case guestproto.RespStdout:
			if len(resp.Data) > 0 {
				if err := wsc.WriteBinary(resp.Data); err != nil {
					_ = wsc.Close()
					wg.Wait()
					return
				}
			}
		case guestproto.RespExit:
			msg, _ := json.Marshal(map[string]any{"type": "exit", "exit_code": resp.ExitCode})
			_ = wsc.WriteText(msg)
			_ = wsc.Close()
			wg.Wait()
			return
		case guestproto.RespError:
			msg, _ := json.Marshal(map[string]any{"type": "error", "error": resp.Error})
			_ = wsc.WriteText(msg)
			_ = wsc.Close()
			wg.Wait()
			return
		}
	}
	_ = wsc.Close()
	wg.Wait()
}

// httpProxyPort reverse-proxies HTTP and WebSocket traffic to a TCP port inside
// a box via dialBoxPort (auto-waking sleeping boxes). Hutch bearer credentials
// in Authorization or ?token= are stripped before forwarding to the box.
func (s *Server) httpProxyPort(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	portStr := r.PathValue("port")
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", fmt.Sprintf("invalid port %q", portStr))
		return
	}
	for h := range apiHeaders {
		w.Header().Del(h)
	}
	s.proxyBoxPortRequest(w, r, fmt.Sprintf("/v1/boxes/%s/ports/%d", id, port), true, false)
}

// dialBoxPortHTTP connects to a box port for the HTTP proxy, reading the
// worker's answer (an OK, or why it couldn't connect) that precedes the
// port's bytes, as the CLI's forward does.
func (s *Server) dialBoxPortHTTP(ctx context.Context, id string, port int) (net.Conn, error) {
	c, err := s.dialBoxPort(ctx, id, port)
	if err != nil {
		return nil, err
	}
	var r guestproto.Response
	if err := wire.Read(c, &r); err != nil {
		c.Close()
		return nil, err
	}
	if r.Type != guestproto.RespOK {
		c.Close()
		return nil, fmt.Errorf("%s:%d: %s", id, port, r.Error)
	}
	return c, nil
}

// proxyBoxPortRequest proxies to a box port. consoleOrigin: the response is
// served on the console's own origin, so it's sandboxed into an opaque origin,
// where it can't call /v1 with the console's session. wake: checkNoWake isn't
// asked, so the dial wakes an asleep box unless the context has noWakeKey. With
// no prefix the app is at the root, and its path goes on as it came.
func (s *Server) proxyBoxPortRequest(w http.ResponseWriter, r *http.Request, prefix string, consoleOrigin, wake bool) {
	id := r.PathValue("id")
	portStr := r.PathValue("port")
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", fmt.Sprintf("invalid port %q", portStr))
		return
	}
	_, _, inbound := s.store.boxNetwork(id)
	if inbound == api.InboundLocked {
		writeJSONErrorCode(w, http.StatusForbidden, "inbound_locked", "inbound port previews are locked for this box")
		return
	}
	if !wake && !s.checkNoWake(w, r, id) {
		return
	}
	rest := r.PathValue("rest")
	targetPath := "/"
	if rest != "" {
		targetPath = "/" + strings.TrimPrefix(rest, "/")
	} else if strings.HasPrefix(r.URL.Path, prefix) {
		if tail := strings.TrimPrefix(r.URL.Path, prefix); tail != "" {
			targetPath = tail
		}
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return s.dialBoxPortHTTP(ctx, id, port)
		},
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	defer transport.CloseIdleConnections()

	rp := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = fmt.Sprintf("localhost:%d", port)
			if prefix != "" {
				pr.Out.URL.Path = targetPath
				pr.Out.URL.RawPath = ""
			}
			pr.Out.Host = pr.Out.URL.Host

			// Only /v1 takes a token in the query. A preview's is the app's own, as
			// Vite's hot reload sends.
			if consoleOrigin && pr.Out.URL.RawQuery != "" {
				q, qerr := url.ParseQuery(pr.Out.URL.RawQuery)
				if qerr == nil && q.Has("token") {
					q.Del("token")
					pr.Out.URL.RawQuery = q.Encode()
				}
			}

			// Never forward Hutch's bearer Authorization or session cookies to the guest app.
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
			if boxAuth := pr.In.Header.Get("X-Box-Authorization"); boxAuth != "" {
				pr.Out.Header.Set("Authorization", boxAuth)
				pr.Out.Header.Del("X-Box-Authorization")
			}

			pr.SetXForwarded()
			if prefix != "" {
				pr.Out.Header.Set("X-Forwarded-Prefix", prefix)
			}

			// Only an origin that is this address's own: an app's check of it is
			// what keeps other pages out. Next's dev server takes localhost's but not
			// 127.0.0.1's.
			if strings.EqualFold(pr.Out.Header.Get("Upgrade"), "websocket") &&
				sameOrigin(pr.In, pr.In.Header.Get("Origin")) {
				pr.Out.Header.Set("Origin", "http://"+pr.Out.Host)
				// An app that reads this before Host would still see them differ.
				pr.Out.Header.Del("X-Forwarded-Host")
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			// The box never gets the browser's cookies. These three reach every
			// port of a host, so the console too.
			resp.Header.Del("Set-Cookie")
			resp.Header.Del("Clear-Site-Data")
			resp.Header.Del("Strict-Transport-Security")
			if consoleOrigin {
				resp.Header.Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-popups allow-modals allow-downloads")
			} else if resp.Header.Get("Cross-Origin-Resource-Policy") == "" {
				resp.Header.Set("Cross-Origin-Resource-Policy", "same-origin")
			}
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
			status := http.StatusBadGateway
			msg := proxyErr.Error()
			switch {
			case strings.HasPrefix(msg, "no box "):
				status = http.StatusNotFound
			case strings.Contains(msg, "ports.parked_max"):
				status = http.StatusServiceUnavailable
			}
			writeJSONError(rw, status, msg)
		},
	}
	rp.ServeHTTP(w, r)
}

// ownOrigin is for what a browser signs in by itself, the session cookie and
// Tailscale identity: whether r is from this origin's own pages or no browser.
func ownOrigin(r *http.Request) bool {
	// "none" is a typed address or a bookmark.
	site := r.Header.Get("Sec-Fetch-Site")
	if site != "" && site != "same-origin" && site != "none" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		return sameOrigin(r, origin)
	}
	// Over plain http a browser marks another site's GET, or a sandboxed box
	// page's, with at most its Referer. GET /mcp does nothing.
	if site != "" || secureRequest(r) || (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
		r.Header.Get(scriptHeader) != "" || r.URL.Path == "/mcp" {
		return true
	}
	return sameOrigin(r, r.Header.Get("Referer"))
}

// sameOrigin is whether raw is a URL of the origin r was sent to.
func sameOrigin(r *http.Request, raw string) bool {
	scheme := "http"
	if secureRequest(r) {
		scheme = "https"
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == scheme && strings.EqualFold(u.Host, r.Host)
}

func (s *Server) httpBucketGet(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	writeJSON(w, http.StatusOK, s.bucketGet(r.Context()))
}

// A change its caller gave up on is still finished; each request to the bucket
// has a time limit of its own.
func httpBucketChange[T any](s *Server, change func(context.Context, T) error) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
		body, err := decodeBody[T](r, false)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		ctx := context.WithoutCancel(r.Context())
		if err := change(ctx, body); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.bucketGet(ctx))
	}
}

func (s *Server) httpBucketDisconnect(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	ctx := context.WithoutCancel(r.Context())
	if err := s.disconnectBucket(ctx); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.bucketGet(ctx))
}

func (s *Server) httpPassphraseCheck(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	body, err := decodeBody[api.BucketPassphraseParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Opening the key takes 256 MiB of memory.
	if !s.checkMu.TryLock() {
		writeJSONError(w, http.StatusTooManyRequests, "a passphrase is being checked already: try again in a few seconds")
		return
	}
	defer s.checkMu.Unlock()
	ok, err := s.passphraseOpens(r.Context(), body.Passphrase)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.BucketPassphraseCheck{OK: ok})
}

type gcHTTPRequest struct {
	DryRun *bool `json:"dry_run"`
}

func (s *Server) httpGC(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	req, err := decodeBody[gcHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.DryRun == nil {
		writeJSONError(w, http.StatusBadRequest, "dry_run is required")
		return
	}
	res, err := s.collectGarbage(r.Context(), *req.DryRun, io.Discard)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpConfigGet(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := s.configGet()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpConfigExplain(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	environment := strings.TrimSpace(r.URL.Query().Get("environment"))
	machine := strings.TrimSpace(r.URL.Query().Get("machine"))
	res, err := s.configExplain(environment, machine)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpConfigPut(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.ConfigPutParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	doc, conflict, err := s.configPut(r.Context(), p)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if conflict {
		writeJSONError(w, http.StatusConflict, "configuration was modified concurrently; reload and try again")
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

type configSetHTTPRequest struct {
	Value string `json:"value"`
}

// httpConfigSet sets one key of a config document: PUT /v1/config/user/{key} and /v1/config/machine/{key}.
func (s *Server) httpConfigSet(name string) func(http.ResponseWriter, *http.Request, *api.APIToken) {
	return func(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
		p, err := decodeBody[configSetHTTPRequest](r, false)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		doc, err := s.configSet(r.Context(), name, r.URL.Query().Get("on"), r.PathValue("key"), &p.Value)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, doc)
	}
}

// httpConfigUnset removes one key from a config document: DELETE of the same paths.
func (s *Server) httpConfigUnset(name string) func(http.ResponseWriter, *http.Request, *api.APIToken) {
	return func(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
		doc, err := s.configSet(r.Context(), name, r.URL.Query().Get("on"), r.PathValue("key"), nil)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, doc)
	}
}

func (s *Server) httpKeysIdentity(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := keys.IdentityPublic(s.identitySeed())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type boxConsoleHTTPResponse struct {
	ID      string `json:"id"`
	Console string `json:"console"`
}

type asleepBoxStatus struct {
	ID      string                  `json:"id"`
	State   api.BoxState            `json:"state"`
	Ports   []guestproto.ListenPort `json:"ports"`
	Threads []api.Thread            `json:"threads"`
}

func (s *Server) httpBoxConsole(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	wk, err := s.workerFor(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	var stdout, stderr bytes.Buffer
	if _, err := rpc.Exec(r.Context(), wk.sess, api.BoxConsole, api.ConsoleParams{ID: id, Follow: false}, &stdout, &stderr); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, boxConsoleHTTPResponse{ID: id, Console: stdout.String()})
}

func (s *Server) httpBoxStatus(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	b, err := s.store.box(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	// Never wake a sleeping box when reading status from the dashboard, and
	// there's no asking one that is on its way to sleep or back.
	if kind, _ := s.kindOf(id); b.State != api.BoxRunning || kind != holdOpen {
		writeJSON(w, http.StatusOK, asleepBoxStatus{ID: id, State: b.State, Ports: []guestproto.ListenPort{}, Threads: b.Threads})
		return
	}
	raw, _ := json.Marshal(api.IDParams{ID: id})
	res, err := s.boxStatus(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
