package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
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

// TestHTTPLoginBox drives the console's scratch login box: start it with
// progress over SSE, run the adapter's login in its terminal, and replay a
// pasted localhost callback into it. These routes touch login boxes only.
func TestHTTPLoginBox(t *testing.T) {
	s := newTestServer(t)
	layer, _ := json.Marshal(api.UserLayer{Adapters: map[string]string{"fake.toml": `name  = "fake"
start = "fake"
login = "fake-login --no-browser"
credentials = [{ file = "~/.fake/cred.json", secrets = ["token"] }]
hosts = ["fake.example"]
`}})
	if _, _, err := s.store.putLayerPart("config", -1, layer); err != nil {
		t.Fatal(err)
	}

	var (
		mu     sync.Mutex
		pty    api.PTYParams
		dialed api.DialParams
		cbPath string
	)
	mux := rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
	}
	streams := rpc.Streams{
		api.BoxPTY: func(_ context.Context, raw json.RawMessage, conn net.Conn) error {
			mu.Lock()
			_ = json.Unmarshal(raw, &pty)
			mu.Unlock()
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespOK})
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: []byte("Paste code here: ")})
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespExit, ExitCode: 0})
			return nil
		},
		api.BoxDial: func(_ context.Context, raw json.RawMessage, conn net.Conn) error {
			mu.Lock()
			_ = json.Unmarshal(raw, &dialed)
			mu.Unlock()
			_ = wire.Write(conn, guestproto.Response{Type: guestproto.RespOK})
			req, err := http.ReadRequest(bufio.NewReader(conn))
			if err != nil {
				return err
			}
			mu.Lock()
			cbPath = req.Host + req.URL.RequestURI()
			mu.Unlock()
			_, err = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			return err
		},
	}
	serveWorkerWithStreams(t, s, "w-1", api.Worker{Name: "m1", Class: "intel", CPUs: 8, MemMiB: 16384}, mux, streams)

	token := func(scopes ...string) string {
		raw, _ := json.Marshal(api.TokenCreateParams{Name: strings.Join(scopes, "-"), Scopes: scopes})
		res, err := s.tokenCreate(t.Context(), raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.(api.TokenCreateResult).Secret
	}
	admin, writer := token("admin"), token("boxes:write", "exec")
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	do := func(secret, method, path, body string, hdr ...string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+secret)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}

	if code, b := do(admin, "GET", "/v1/auth/oauth", ""); code != http.StatusOK || !strings.Contains(b, `{"name":"fake","agent":true,"login":true}`) || strings.Contains(b, `"name":"opencode","agent":true,"login"`) {
		t.Fatalf("adapters = %d %s", code, b)
	}
	if code, _ := do(writer, "POST", "/v1/auth/login-box", `{"adapter":"fake"}`); code != http.StatusForbidden {
		t.Fatalf("non-admin start = %d, want 403", code)
	}
	for _, body := range []string{``, `{"adapter":"nosuch"}`, `{"adapter":"opencode"}`} {
		if code, b := do(admin, "POST", "/v1/auth/login-box", body); code != http.StatusBadRequest {
			t.Errorf("start %q = %d %s, want 400", body, code, b)
		}
	}

	// Start: progress and the box arrive as SSE.
	code, stream := do(admin, "POST", "/v1/auth/login-box", `{"adapter":"fake"}`, "Accept", "text/event-stream")
	if code != http.StatusOK || !strings.Contains(stream, `"type":"done"`) || !strings.Contains(stream, "boot login-") {
		t.Fatalf("start = %d %s", code, stream)
	}
	box := regexp.MustCompile(`"id":"(login-[0-9a-f]+)"`).FindStringSubmatch(stream)
	if box == nil {
		t.Fatalf("no login box in %s", stream)
	}
	id := box[1]

	// The terminal runs the adapter's login command as dev.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/boxes/" + id + "/attach?login=fake&rows=30&cols=100"
	wsc, err := ws.Dial(t.Context(), wsURL, http.Header{"Authorization": {"Bearer " + admin}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for range 3 {
		_, msg, err := wsc.ReadMessage()
		if err != nil {
			break
		}
		got = append(got, string(msg))
	}
	wsc.Close()
	all := strings.Join(got, "|")
	if !strings.Contains(all, `"type":"ready"`) || !strings.Contains(all, "Paste code here") || !strings.Contains(all, `"type":"exit"`) {
		t.Fatalf("login terminal = %s", all)
	}
	mu.Lock()
	if pty.ID != id || pty.User != "dev" || strings.Join(pty.Argv, " ") != "bash -lc fake-login --no-browser" || pty.Rows != 30 || pty.Cols != 100 {
		t.Fatalf("pty = %+v", pty)
	}
	mu.Unlock()
	wsc, err = ws.Dial(t.Context(), strings.Replace(wsURL, "login=fake", "login=opencode", 1), http.Header{"Authorization": {"Bearer " + admin}})
	if err != nil {
		t.Fatal(err)
	}
	if _, msg, err := wsc.ReadMessage(); err != nil || !strings.Contains(string(msg), `no login for \"opencode\"`) {
		t.Fatalf("login=opencode = %q %v", msg, err)
	}
	wsc.Close()

	// Capture and callback act on login boxes only, and a callback must be loopback.
	for _, path := range []string{"/v1/auth/login-box/web-box/capture", "/v1/auth/login-box/web-box/callback"} {
		if code, b := do(admin, "POST", path, `{"adapter":"fake","url":"http://localhost:1455/cb"}`); code != http.StatusBadRequest || !strings.Contains(b, "not a login box") {
			t.Errorf("%s = %d %s", path, code, b)
		}
	}
	if code, _ := do(writer, "POST", "/v1/auth/login-box/"+id+"/callback", `{"url":"http://localhost:1455/cb"}`); code != http.StatusForbidden {
		t.Fatalf("non-admin callback = %d", code)
	}
	for _, u := range []string{"https://evil.example/cb", "http://evil.example:1455/cb", "http://localhost/cb"} {
		if code, b := do(admin, "POST", "/v1/auth/login-box/"+id+"/callback", fmt.Sprintf(`{"url":%q}`, u)); code != http.StatusBadRequest {
			t.Errorf("callback %s = %d %s, want 400", u, code, b)
		}
	}
	code, b := do(admin, "POST", "/v1/auth/login-box/"+id+"/callback", `{"url":"http://localhost:1455/auth/callback?code=abc&state=xyz"}`)
	if code != http.StatusOK || !strings.Contains(b, "200 OK") {
		t.Fatalf("callback = %d %s", code, b)
	}
	mu.Lock()
	defer mu.Unlock()
	if dialed.ID != id || dialed.Port != 1455 || cbPath != "localhost:1455/auth/callback?code=abc&state=xyz" {
		t.Fatalf("replayed %+v to %q", dialed, cbPath)
	}
}
