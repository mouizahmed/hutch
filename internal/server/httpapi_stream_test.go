package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/apiclient"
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
		gotAttach   api.AttachParams
		gotResizes  [][2]int
		gotStdin    []string
		gotDialPort int
	)

	mux := rpc.Mux{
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
			rpc.Splice(conn, up)
			return nil
		},
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Online: true, CPUs: 4, MemMiB: 8192}, mux, streams)

	// Mint an admin token and a restricted boxes:read-only token.
	adminRaw, _ := json.Marshal(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	adminRes, err := s.tokenCreate(t.Context(), adminRaw, nil)
	if err != nil {
		t.Fatal(err)
	}
	adminSecret := adminRes.(api.TokenCreateResult).Secret

	readRaw, _ := json.Marshal(api.TokenCreateParams{Name: "ro", Scopes: []string{"boxes:read"}, Boxes: []string{"box-1"}})
	readRes, err := s.tokenCreate(t.Context(), readRaw, nil)
	if err != nil {
		t.Fatal(err)
	}
	readSecret := readRes.(api.TokenCreateResult).Secret

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	sdk := apiclient.New(ts.URL, adminSecret)

	// 1. Create box with egress allowlist + domains (and verify bad domain gets 400).
	if _, err := sdk.CreateBox(t.Context(), apiclient.CreateBoxRequest{
		ID:      "bad-box",
		Egress:  "allowlist",
		Domains: []string{"*"},
	}); err == nil {
		t.Fatal("expected 400 error for wildcard * in domains")
	}

	if _, err := sdk.CreateBox(t.Context(), apiclient.CreateBoxRequest{
		ID:      "box-1",
		Egress:  "allowlist",
		Domains: []string{"proxy.golang.org", "*.npmjs.org"},
	}); err != nil {
		t.Fatalf("CreateBox allowlist: %v", err)
	}
	mu.Lock()
	if gotBoot.Egress != "allowlist" || len(gotBoot.Domains) != 2 || gotBoot.Domains[0] != "proxy.golang.org" {
		t.Fatalf("worker did not receive egress policy: %+v", gotBoot)
	}
	mu.Unlock()

	// 2. WebSocket PTY attach rejected for read-only token lacking exec scope.
	roClient := apiclient.New(ts.URL, readSecret)
	if _, err := roClient.AttachWebSocket(t.Context(), "box-1", apiclient.AttachOptions{Thread: 1}); err == nil {
		t.Fatal("expected 403 when attaching with boxes:read token")
	}

	// 3. WebSocket PTY attach via SDK (Bearer header) -> ready, resize, binary stdin/stdout, exit.
	wsc, err := sdk.AttachWebSocket(t.Context(), "box-1", apiclient.AttachOptions{Thread: 2, Rows: 30, Cols: 100})
	if err != nil {
		t.Fatalf("AttachWebSocket: %v", err)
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
	proxyURL := sdk.PortProxyURL("box-1", 3000, "/api/items") + "?foo=bar&token=" + readSecret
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
	hmrWSURL := "ws" + strings.TrimPrefix(sdk.PortProxyURL("box-1", 3000, "/_hmr"), "http") + "?token=" + readSecret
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
