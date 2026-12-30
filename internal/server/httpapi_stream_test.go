package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
	"github.com/mouizahmed/hutch/internal/ws"
)

func TestHTTPAttachWebSocketAndPortPreviewProxy(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Start a real local HTTP+WS server pretending to be a dev server inside box-1:3000.
	var (
		seenPath    string
		seenAuth    string
		seenQuery   string
		seenPrefix  string
		guestServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
				c, err := ws.Upgrade(w, r)
				if err != nil {
					return
				}
				defer c.Close()
				op, data, err := c.ReadMessage()
				if err != nil {
					return
				}
				_ = c.WriteFrame(op, append([]byte("hmr:"), data...))
				return
			}
			seenPath = r.URL.Path
			seenAuth = r.Header.Get("Authorization")
			seenQuery = r.URL.RawQuery
			seenPrefix = r.Header.Get("X-Forwarded-Prefix")
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "hello from dev server")
		}))
	)
	defer guestServer.Close()

	var (
		mu          sync.Mutex
		gotBoot     api.BootParams
		gotFork     api.ForkParams
		gotAttach   api.AttachParams
		gotResizes  [][2]int
		gotStdin    []string
		gotDialPort int
	)

	mux := rpc.Mux{
		// A box without an environment is a fork of the default template.
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			gotFork = p
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: "base", VCPUs: 2, MemMiB: 4096, Created: time.Now().UTC()}, nil
		},
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			gotBoot = p
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
	}
	streams := rpc.Streams{
		api.BoxAttach: func(_ context.Context, raw json.RawMessage, conn net.Conn) error {
			var p api.AttachParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			gotAttach = p
			mu.Unlock()

			// Send initial ok handshake frame.
			if err := wire.Write(conn, guestproto.Response{Type: guestproto.RespOK}); err != nil {
				return err
			}
			// Echo stdin and record resize until "quit" arrives.
			for {
				var in guestproto.Input
				if err := wire.Read(conn, &in); err != nil {
					return nil
				}
				switch in.Type {
				case guestproto.InputResize:
					mu.Lock()
					gotResizes = append(gotResizes, [2]int{in.Rows, in.Cols})
					mu.Unlock()
				case guestproto.InputStdin:
					txt := string(in.Data)
					mu.Lock()
					gotStdin = append(gotStdin, txt)
					mu.Unlock()
					_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: []byte("echo:" + txt)})
					if strings.Contains(txt, "quit") {
						_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespExit, ExitCode: 0})
						return nil
					}
				case guestproto.InputEOF, guestproto.InputVisibility, guestproto.InputAck, guestproto.InputDone:
				}
			}
		},
		api.BoxDial: func(_ context.Context, raw json.RawMessage, conn net.Conn) error {
			var p api.DialParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			gotDialPort = p.Port
			mu.Unlock()
			up, err := net.Dial("tcp", guestServer.Listener.Addr().String())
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
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Online: true, CPUs: 4, MemMiB: 8192}, mux, streams)

	// Mint an admin token and a restricted boxes:read-only token.
	adminRes, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	adminSecret := adminRes.Secret

	readRes, err := s.createToken(api.TokenCreateParams{Name: "ro", Scopes: []string{"boxes:read"}, Boxes: []string{"box-1"}})
	if err != nil {
		t.Fatal(err)
	}
	readSecret := readRes.Secret
	writeRes, err := s.createToken(api.TokenCreateParams{Name: "rw", Scopes: []string{"boxes:write"}, Boxes: []string{"box-1"}})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	create := func(req createBoxHTTPRequest) *http.Response {
		return doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", adminSecret, req)
	}

	// 1. Create box with egress allowlist + domains (and verify bad domain gets 400).
	wantStatus(t, create(createBoxHTTPRequest{
		ID:      "bad-box",
		Egress:  "allowlist",
		Domains: []string{"*"},
	}), http.StatusBadRequest, "a wildcard * in domains")

	wantStatus(t, create(createBoxHTTPRequest{
		ID:      "box-1",
		Egress:  "allowlist",
		Domains: []string{"proxy.golang.org", "*.npmjs.org"},
	}), http.StatusCreated, "a create with an allowlist")
	mu.Lock()
	if gotFork.Egress != "allowlist" || len(gotFork.Domains) != 2 || gotFork.Domains[0] != "proxy.golang.org" || !strings.HasPrefix(gotFork.Source, "hutch-default-") {
		t.Fatalf("worker did not receive egress policy: %+v", gotFork)
	}
	if gotBoot.ID != gotFork.Source || gotBoot.Image != "base" || gotBoot.Egress != "" {
		t.Fatalf("the default template's boot = %+v", gotBoot)
	}
	mu.Unlock()

	// 2. WebSocket PTY attach rejected for read-only token lacking exec scope.
	attach := func(token, query string) (*ws.Conn, error) {
		return ws.Dial(t.Context(), "ws"+strings.TrimPrefix(ts.URL, "http")+"/v1/boxes/box-1/attach?"+query, http.Header{"Authorization": {"Bearer " + token}})
	}
	if _, err := attach(readSecret, "thread=1"); err == nil {
		t.Fatal("expected 403 when attaching with boxes:read token")
	}

	// 3. WebSocket PTY attach (Bearer header) -> ready, resize, binary stdin/stdout, exit.
	wsc, err := attach(adminSecret, "thread=2&rows=30&cols=100")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer wsc.Close()

	op, readyBytes, err := wsc.ReadMessage()
	if err != nil || op != ws.OpText || !strings.Contains(string(readyBytes), `"type":"ready"`) {
		t.Fatalf("expected ready text frame, got (%d, %q, %v)", op, readyBytes, err)
	}
	if err := wsc.WriteText([]byte(`{"type":"resize","rows":42,"cols":132}`)); err != nil {
		t.Fatalf("resize write: %v", err)
	}
	if err := wsc.WriteBinary([]byte("ls -la\n")); err != nil {
		t.Fatalf("stdin write: %v", err)
	}
	op, out1, err := wsc.ReadMessage()
	if err != nil || op != ws.OpBinary || string(out1) != "echo:ls -la\n" {
		t.Fatalf("stdout1 = (%d, %q, %v)", op, out1, err)
	}
	if err := wsc.WriteBinary([]byte("quit\n")); err != nil {
		t.Fatalf("quit write: %v", err)
	}
	op, out2, err := wsc.ReadMessage()
	if err != nil || op != ws.OpBinary || string(out2) != "echo:quit\n" {
		t.Fatalf("stdout2 = (%d, %q, %v)", op, out2, err)
	}
	op, exitFrame, err := wsc.ReadMessage()
	if err != nil || op != ws.OpText || !strings.Contains(string(exitFrame), `"exit_code":0`) {
		t.Fatalf("exit frame = (%d, %q, %v)", op, exitFrame, err)
	}

	mu.Lock()
	if gotAttach.N != 2 || gotAttach.Rows != 30 || gotAttach.Cols != 100 {
		t.Fatalf("unexpected attach params: %+v", gotAttach)
	}
	if len(gotResizes) != 1 || gotResizes[0] != [2]int{42, 132} {
		t.Fatalf("unexpected resizes: %+v", gotResizes)
	}
	mu.Unlock()

	// 4. HTTP Port Preview Proxy with ?token= query auth (browser iframe style) — must strip token & Authorization!
	proxyURL := ts.URL + "/v1/boxes/box-1/ports/3000/api/items" + "?foo=bar&token=" + writeRes.Secret
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, proxyURL, nil)
	req.Header.Set("Authorization", "Bearer "+adminSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("port proxy GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "hello from dev server" {
		t.Fatalf("port proxy response = %d %q", resp.StatusCode, body)
	}
	if seenPath != "/api/items" {
		t.Errorf("proxied path = %q, want /api/items", seenPath)
	}
	if seenAuth != "" {
		t.Errorf("Hutch Authorization header leaked to box app: %q", seenAuth)
	}
	if strings.Contains(seenQuery, "token=") || seenQuery != "foo=bar" {
		t.Errorf("proxied query = %q, want foo=bar (token must be stripped)", seenQuery)
	}
	if seenPrefix != "/v1/boxes/box-1/ports/3000" {
		t.Errorf("X-Forwarded-Prefix = %q", seenPrefix)
	}
	mu.Lock()
	if gotDialPort != 3000 {
		t.Errorf("dialBoxPort port = %d, want 3000", gotDialPort)
	}
	mu.Unlock()

	// 5. WebSocket upgrade THROUGH the HTTP Port Preview Proxy (e.g. Vite/Next HMR).
	hmrWSURL := "ws" + strings.TrimPrefix(ts.URL+"/v1/boxes/box-1/ports/3000/_hmr", "http") + "?token=" + writeRes.Secret
	hmrConn, err := ws.Dial(t.Context(), hmrWSURL, nil)
	if err != nil {
		t.Fatalf("port proxy WebSocket dial: %v", err)
	}
	defer hmrConn.Close()
	if err := hmrConn.WriteText([]byte("reload")); err != nil {
		t.Fatalf("hmr write: %v", err)
	}
	op, hmrGot, err := hmrConn.ReadMessage()
	if err != nil || op != ws.OpText || string(hmrGot) != "hmr:reload" {
		t.Fatalf("hmr response = (%d, %q, %v)", op, hmrGot, err)
	}
}

func TestHTTPControlPlaneExtendedEndpoints(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu         sync.Mutex
		wakeCalled bool
	)
	mux := rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxSleep: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: "asleep"}, nil
		},
		api.BoxWake: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			mu.Lock()
			wakeCalled = true
			mu.Unlock()
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: "running"}, nil
		},
		api.BoxConsole: func(_ context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			if out != nil {
				_ = out.Stdout([]byte("kernel booted ok\n"))
			}
			return rpc.ExitCode(0), nil
		},
		api.BoxStatus: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			return guestproto.Status{Ports: []guestproto.ListenPort{{Port: 5173, Loopback: true}}}, nil
		},
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Online: true, CPUs: 4, MemMiB: 8192}, mux, nil)

	adminRes, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	adminSecret := adminRes.Secret

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	create := func(req createBoxHTTPRequest) *http.Response {
		return doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", adminSecret, req)
	}

	// 1. Unknown /v1/ route returns 404.
	resp404, err := http.Get(ts.URL + "/v1/does-not-exist")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /v1/does-not-exist = %d, want 404", resp404.StatusCode)
	}

	// 2. GET/PUT /v1/config validates TOML and persists valid changes.
	doJSON := func(method, path string, payload string) (*http.Response, string) {
		t.Helper()
		var rbody io.Reader
		if payload != "" {
			rbody = strings.NewReader(payload)
		}
		req, _ := http.NewRequestWithContext(t.Context(), method, ts.URL+path, rbody)
		req.Header.Set("Authorization", "Bearer "+adminSecret)
		if payload != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		return r, string(b)
	}

	r, cfgBody := doJSON(http.MethodGet, "/v1/config", "")
	if r.StatusCode != http.StatusOK || !strings.Contains(cfgBody, `"machine"`) {
		t.Fatalf("GET /v1/config = %d %s", r.StatusCode, cfgBody)
	}
	var gotCfg api.Configs
	if err := json.Unmarshal([]byte(cfgBody), &gotCfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}

	rBad, _ := doJSON(http.MethodPut, "/v1/config", `{"name":"user","content":"[broken = = ="}`)
	if rBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT /v1/config invalid TOML = %d, want 400", rBad.StatusCode)
	}

	putPayload, _ := json.Marshal(api.ConfigPutParams{
		Name:        "machine",
		BaseVersion: gotCfg.Machine.Version,
		Content:     "placement.order = \"spread\"\n",
	})
	rGood, goodBody := doJSON(http.MethodPut, "/v1/config", string(putPayload))
	if rGood.StatusCode != http.StatusOK || !strings.Contains(goodBody, `"version":1`) {
		t.Fatalf("PUT /v1/config valid TOML = %d %s", rGood.StatusCode, goodBody)
	}

	rConflict, _ := doJSON(http.MethodPut, "/v1/config", string(putPayload))
	if rConflict.StatusCode != http.StatusConflict {
		t.Fatalf("PUT /v1/config stale base_version = %d, want 409", rConflict.StatusCode)
	}

	// 3. GET /v1/providers returns providers array.
	rAuth, authBody := doJSON(http.MethodGet, "/v1/providers", "")
	if rAuth.StatusCode != http.StatusOK || !strings.Contains(authBody, `"providers"`) {
		t.Fatalf("GET /v1/providers = %d %s", rAuth.StatusCode, authBody)
	}

	// 4. Create box, check console & running status, then sleep and verify status does NOT wake it.
	wantStatus(t, create(createBoxHTTPRequest{ID: "web-box"}), http.StatusCreated, "create")

	rCon, conBody := doJSON(http.MethodGet, "/v1/boxes/web-box/console", "")
	if rCon.StatusCode != http.StatusOK || !strings.Contains(conBody, "kernel booted ok") {
		t.Fatalf("GET console = %d %s", rCon.StatusCode, conBody)
	}

	rStRun, stRunBody := doJSON(http.MethodGet, "/v1/boxes/web-box/status", "")
	if rStRun.StatusCode != http.StatusOK || !strings.Contains(stRunBody, "5173") {
		t.Fatalf("GET status (running) = %d %s", rStRun.StatusCode, stRunBody)
	}

	wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes/web-box/sleep", adminSecret, nil), http.StatusOK, "sleep")

	rStAsleep, stAsleepBody := doJSON(http.MethodGet, "/v1/boxes/web-box/status", "")
	if rStAsleep.StatusCode != http.StatusOK || !strings.Contains(stAsleepBody, `"asleep"`) {
		t.Fatalf("GET status (asleep) = %d %s", rStAsleep.StatusCode, stAsleepBody)
	}
	mu.Lock()
	if wakeCalled {
		t.Fatal("GET /v1/boxes/{id}/status woke an asleep box!")
	}
	mu.Unlock()

	// 5. Cross-origin WebSocket attach attempt is rejected with 403.
	reqBadOrigin, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/v1/boxes/web-box/attach", nil)
	reqBadOrigin.AddCookie(&http.Cookie{Name: sessionCookieName, Value: adminSecret})
	reqBadOrigin.Header.Set("Origin", "https://evil.example")
	rOrigin, err := http.DefaultClient.Do(reqBadOrigin)
	if err != nil {
		t.Fatal(err)
	}
	_ = rOrigin.Body.Close()
	if rOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin attach = %d, want 403", rOrigin.StatusCode)
	}
}

func TestHTTPWebConsoleSessionPreviewNetworkFork(t *testing.T) {
	// Start a preview target HTTP server pretending to run inside box-1:5173.
	guestApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Errorf("preview leaked Cookie header to guest app: %q", r.Header.Get("Cookie"))
		}
		// A box app trying to overwrite the console's session cookie.
		http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "evil", Path: "/"})
		// And to sign it out, or keep its host on HTTPS.
		w.Header().Set("Clear-Site-Data", `"cookies"`)
		w.Header().Set("Strict-Transport-Security", "max-age=600")
		_, _ = io.WriteString(w, "isolated-preview-ok")
	}))
	defer guestApp.Close()

	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu             sync.Mutex
		networkUpdates []api.NetworkParams
		snapCalls      int
		forkCalls      []api.ForkParams
	)
	mux := rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Generation: 1, Created: time.Now().UTC()}, nil
		},
		api.BoxSleep: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: "asleep", Generation: 1}, nil
		},
		api.BoxSave: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			snapCalls++
			gen := 1 + snapCalls
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Generation: gen, VCPUs: 2, MemMiB: 2048, Created: time.Now().UTC()}, nil
		},
		api.BoxNetwork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.NetworkParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			networkUpdates = append(networkUpdates, p)
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Egress: p.Egress, Domains: p.Domains}, nil
		},
		api.BoxFork: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ForkParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			forkCalls = append(forkCalls, p)
			mu.Unlock()
			return api.Box{ID: p.ID, State: "running", Image: "base", VCPUs: 2, MemMiB: 2048, Generation: 1, Created: time.Now().UTC()}, nil
		},
		api.BoxFiles: func(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
			return nil, nil
		},
	}
	streams := rpc.Streams{
		api.BoxDial: func(_ context.Context, raw json.RawMessage, conn net.Conn) error {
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
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Online: true, CPUs: 4, MemMiB: 8192}, mux, streams)

	// Start main console API server AND isolated preview listener on a separate port/origin.
	apiServer := httptest.NewServer(s.HTTPHandler())
	defer apiServer.Close()
	previewServer := httptest.NewServer(s.PreviewHandler())
	defer previewServer.Close()

	s.mu.Lock()
	s.httpListen = apiServer.Listener.Addr().String()
	s.httpActive = true
	s.previewListen = previewServer.Listener.Addr().String()
	s.mu.Unlock()

	// 1. Embedded SPA serves built React index.html with strict CSP headers.
	rIndex, err := http.Get(apiServer.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	idxBody, _ := io.ReadAll(rIndex.Body)
	_ = rIndex.Body.Close()
	if rIndex.StatusCode != http.StatusOK || !strings.Contains(string(idxBody), `<div id="root">`) {
		t.Fatalf("GET / = %d, body len %d", rIndex.StatusCode, len(idxBody))
	}
	if !strings.Contains(rIndex.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("missing strict CSP header: %q", rIndex.Header.Get("Content-Security-Policy"))
	}

	// 2. One-time `hutch web` login code -> POST /v1/session -> HttpOnly hutch_session cookie.
	wlRes, err := s.webLogin(t.Context(), nil, nil)
	if err != nil {
		t.Fatalf("webLogin: %v", err)
	}
	code := wlRes.(api.WebLoginResult).Code

	loginReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, apiServer.URL+"/v1/session", strings.NewReader(`{"code":"`+code+`"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp, err := http.DefaultClient.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/session = %d, want 200", loginResp.StatusCode)
	}
	var sessionCookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == sessionCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly {
		t.Fatalf("expected HttpOnly %s cookie, got %+v", sessionCookieName, loginResp.Cookies())
	}

	// Helper using ONLY the browser session cookie (no Authorization header).
	cookieJSON := func(method, path, payload string) (*http.Response, string) {
		t.Helper()
		var body io.Reader
		if payload != "" {
			body = strings.NewReader(payload)
		}
		req, _ := http.NewRequestWithContext(t.Context(), method, apiServer.URL+path, body)
		req.AddCookie(sessionCookie)
		req.Header.Set(scriptHeader, "1")
		if payload != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(b)
	}

	// 3. Create box using cookie session, then test live 3-way Network PATCH (open -> deny -> allowlist).
	rCreate, _ := cookieJSON(http.MethodPost, "/v1/boxes", `{"id":"fox-1"}`)
	if rCreate.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/boxes = %d", rCreate.StatusCode)
	}

	if got, _ := s.store.boxCredentials("fox-1"); !slices.Equal(got, []string{"default:*"}) {
		t.Fatalf("console default grants = %#v, want all", got)
	}
	rToken, tokenBody := cookieJSON(http.MethodPost, "/v1/tokens", `{"name":"console-grantor","scopes":["boxes:write","logins"]}`)
	var token api.TokenCreateResult
	if err := json.Unmarshal([]byte(tokenBody), &token); err != nil || rToken.StatusCode != http.StatusCreated || !token.Token.HasScope("logins") {
		t.Fatalf("console token create: status=%d body=%s err=%v", rToken.StatusCode, tokenBody, err)
	}

	rBadDeny, _ := cookieJSON(http.MethodPatch, "/v1/boxes/fox-1/network", `{"egress":"deny","domains":["github.com"]}`)
	if rBadDeny.StatusCode != http.StatusBadRequest {
		t.Fatalf("deny with domains = %d, want 400", rBadDeny.StatusCode)
	}

	rDeny, denyBody := cookieJSON(http.MethodPatch, "/v1/boxes/fox-1/network", `{"egress":"deny","inbound":"locked"}`)
	if rDeny.StatusCode != http.StatusOK || !strings.Contains(denyBody, `"applied":"live"`) {
		t.Fatalf("PATCH network deny = %d %s", rDeny.StatusCode, denyBody)
	}

	// Inbound locked must return 403 inbound_locked on preview link!
	rLocked, lockedBody := cookieJSON(http.MethodGet, "/v1/boxes/fox-1/ports/5173/link", "")
	if rLocked.StatusCode != http.StatusForbidden || !strings.Contains(lockedBody, `"inbound_locked"`) {
		t.Fatalf("locked preview link = %d %s, want 403 inbound_locked", rLocked.StatusCode, lockedBody)
	}

	// Re-open inbound proxy & set allowlist.
	rAL, _ := cookieJSON(http.MethodPatch, "/v1/boxes/fox-1/network", `{"egress":"allowlist","domains":["github.com","*.npmjs.org"],"inbound":"proxy"}`)
	if rAL.StatusCode != http.StatusOK {
		t.Fatalf("PATCH network allowlist = %d", rAL.StatusCode)
	}

	// 4. Isolated preview link -> exchange on preview origin -> preview succeeds & preview cookie CANNOT call /v1/boxes!
	rLink, linkBody := cookieJSON(http.MethodGet, "/v1/boxes/fox-1/ports/5173/link", "")
	if rLink.StatusCode != http.StatusOK {
		t.Fatalf("GET preview link = %d %s", rLink.StatusCode, linkBody)
	}
	var linkRes struct {
		URL            string `json:"url"`
		SeparateOrigin bool   `json:"separate_origin"`
	}
	_ = json.Unmarshal([]byte(linkBody), &linkRes)
	_, previewPort, _ := net.SplitHostPort(previewServer.Listener.Addr().String())
	previewHost := "fox-1.localhost:" + previewPort
	if !linkRes.SeparateOrigin || !strings.HasPrefix(linkRes.URL, "http://"+previewHost+"/_hutch_preview?code=pv_") {
		t.Fatalf("expected separate preview origin URL, got %+v", linkRes)
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	exchReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, strings.Replace(linkRes.URL, previewHost, previewServer.Listener.Addr().String(), 1), nil)
	exchReq.Host = previewHost
	rExch, err := noRedirect.Do(exchReq)
	if err != nil {
		t.Fatalf("preview exchange: %v", err)
	}
	_ = rExch.Body.Close()
	if rExch.StatusCode != http.StatusFound {
		t.Fatalf("preview exchange status = %d, want 302", rExch.StatusCode)
	}
	var pvCookie *http.Cookie
	for _, c := range rExch.Cookies() {
		if c.Name == previewCookiePrefix+"fox-1_5173" {
			pvCookie = c
		}
	}
	if pvCookie == nil {
		t.Fatalf("no preview cookie from the exchange: %v", rExch.Cookies())
	}

	// Preview cookie works on preview origin...
	pvReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, previewServer.URL+"/fox-1/5173/", nil)
	pvReq.Host = previewHost
	pvReq.AddCookie(pvCookie)
	rPv, err := http.DefaultClient.Do(pvReq)
	if err != nil {
		t.Fatal(err)
	}
	pvBody, _ := io.ReadAll(rPv.Body)
	_ = rPv.Body.Close()
	if rPv.StatusCode != http.StatusOK || string(pvBody) != "isolated-preview-ok" {
		t.Fatalf("isolated preview = %d %q", rPv.StatusCode, pvBody)
	}
	for _, h := range []string{"Set-Cookie", "Clear-Site-Data", "Strict-Transport-Security"} {
		if v := rPv.Header.Get(h); v != "" {
			t.Fatalf("a box app sent %s through the preview: %q", h, v)
		}
	}
	// The grant opens only the port it was issued for: not another port, not
	// another box (audit 2026-12-09 S2).
	for path, want := range map[string]int{"/fox-1/8080/": http.StatusUnauthorized, "/other-box/5173/": http.StatusForbidden} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, previewServer.URL+path, nil)
		req.Host = previewHost
		req.AddCookie(pvCookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("preview grant for fox-1/5173 opened %s: %d", path, resp.StatusCode)
		}
	}
	// On the console origin, a preview is sandboxed into an opaque origin (S3).
	rSame, sameBody := cookieJSON(http.MethodGet, "/v1/boxes/fox-1/ports/5173/", "")
	if rSame.StatusCode != http.StatusOK || sameBody != "isolated-preview-ok" ||
		!strings.HasPrefix(rSame.Header.Get("Content-Security-Policy"), "sandbox ") || strings.Contains(rSame.Header.Get("Content-Security-Policy"), "allow-same-origin") {
		t.Fatalf("console-origin preview = %d %q CSP %q", rSame.StatusCode, sameBody, rSame.Header.Get("Content-Security-Policy"))
	}
	// ...and is rejected by the main /v1 API!
	pvAttack, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, apiServer.URL+"/v1/boxes", nil)
	pvAttack.AddCookie(pvCookie)
	rAttack, _ := http.DefaultClient.Do(pvAttack)
	_ = rAttack.Body.Close()
	if rAttack.StatusCode != http.StatusUnauthorized {
		t.Fatalf("preview cookie must be rejected by /v1/boxes, got %d", rAttack.StatusCode)
	}

	// 5. Fork a running box, which saves it first.
	rFork, forkBody := cookieJSON(http.MethodPost, "/v1/boxes/fox-1/fork", `{"name":"fox-2"}`)
	if rFork.StatusCode != http.StatusCreated || !strings.Contains(forkBody, `"fox-2"`) {
		t.Fatalf("POST fork = %d %s", rFork.StatusCode, forkBody)
	}

	// 6. Sleep fox-1 -> cookie request to /git/diff without ?wake=1 gets 409 box_asleep!
	rSleep, _ := cookieJSON(http.MethodPost, "/v1/boxes/fox-1/sleep", "")
	if rSleep.StatusCode != http.StatusOK {
		t.Fatalf("POST sleep = %d", rSleep.StatusCode)
	}
	rDiffAsleep, diffAsleepBody := cookieJSON(http.MethodGet, "/v1/boxes/fox-1/git/diff", "")
	if rDiffAsleep.StatusCode != http.StatusConflict || !strings.Contains(diffAsleepBody, `"box_asleep"`) {
		t.Fatalf("GET /git/diff on asleep box via cookie = %d %s, want 409 box_asleep", rDiffAsleep.StatusCode, diffAsleepBody)
	}

	// 7. Agents, config validate, drain/undrain, and sign-out DELETE /v1/session.
	rAgents, agentsBody := cookieJSON(http.MethodGet, "/v1/agents", "")
	if rAgents.StatusCode != http.StatusOK || !strings.Contains(agentsBody, `"claude"`) {
		t.Fatalf("GET /v1/agents = %d %s", rAgents.StatusCode, agentsBody)
	}
	rVal, valBody := cookieJSON(http.MethodPost, "/v1/config/validate", `{"name":"machine","content":"placement.order = \"spread\"\n"}`)
	if rVal.StatusCode != http.StatusOK || !strings.Contains(valBody, `"ok":true`) {
		t.Fatalf("POST /v1/config/validate = %d %s", rVal.StatusCode, valBody)
	}
	rDrain, _ := cookieJSON(http.MethodPost, "/v1/workers/w1/drain", "")
	if rDrain.StatusCode != http.StatusOK {
		t.Fatalf("POST drain = %d", rDrain.StatusCode)
	}
	// Enroll without bucket returns clean 400 explaining bucket requirement.
	rEnroll, enrollBody := cookieJSON(http.MethodPost, "/v1/workers/enroll", `{"name":"worker-02"}`)
	if rEnroll.StatusCode != http.StatusBadRequest || !strings.Contains(enrollBody, "bucket") {
		t.Fatalf("POST enroll without bucket = %d %s", rEnroll.StatusCode, enrollBody)
	}
	rLogout, _ := cookieJSON(http.MethodDelete, "/v1/session", "")
	if rLogout.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /v1/session = %d", rLogout.StatusCode)
	}
	// Revoked session cookie must now fail with 401!
	rAfterLogout, _ := cookieJSON(http.MethodGet, "/v1/boxes", "")
	if rAfterLogout.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked session cookie should return 401, got %d", rAfterLogout.StatusCode)
	}
}
