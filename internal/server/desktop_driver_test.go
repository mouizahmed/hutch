package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/webui"
)

// fakeDriver answers as CUA's does: it counts views from 1, and acts on the last only.
type fakeDriver struct {
	mu      sync.Mutex
	running int
	did     []string // what it was asked by tool, and the actions it did
	reply   func(id json.RawMessage) string
}

func (f *fakeDriver) run(ctx context.Context, stdin io.Reader, stdout, _ io.Writer) (int, error) {
	f.mu.Lock()
	f.running++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.running--
		f.mu.Unlock()
	}()
	view := 0
	for lines := bufio.NewScanner(stdin); lines.Scan(); {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Name      string
				Arguments struct {
					View    int
					Actions []map[string]any
				}
			}
		}
		if err := json.Unmarshal(lines.Bytes(), &req); err != nil {
			return 1, err
		}
		if req.Method != "tools/call" {
			if req.ID != nil {
				fmt.Fprintf(stdout, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", req.ID)
			}
			continue
		}
		a := req.Params.Arguments
		f.mu.Lock()
		f.did = append(f.did, req.Params.Name)
		stale := len(a.Actions) > 0 && a.View != view
		if len(a.Actions) > 0 && !stale {
			f.did = append(f.did, "acted")
		}
		reply := f.reply
		f.mu.Unlock()
		view++
		if reply != nil {
			line := reply(req.ID)
			if line == "" { // it hangs
				<-ctx.Done()
				return 1, ctx.Err()
			}
			for len(line) > 0 {
				n, err := io.WriteString(stdout, line[:min(len(line), 1<<20)])
				if err != nil {
					return 1, err
				}
				line = line[n:]
			}
			continue
		}
		fmt.Fprintf(stdout, `{"jsonrpc":"2.0","method":"notifications/progress","params":{}}`+"\n"+
			`{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"view %d"},{"type":"image","data":%q,"mimeType":"image/png"}],"isError":%v}}`+"\n",
			req.ID, view, base64.StdEncoding.EncodeToString(webui.Icon()), stale)
	}
	return 0, nil
}

func (f *fakeDriver) answer(reply func(id json.RawMessage) string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reply = reply
}

func (f *fakeDriver) count(what string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.did {
		if d == what {
			n++
		}
	}
	return n
}

func desktopServer(t *testing.T, waits waitLimits) (*Server, *fakeDriver, func(method, path, token string, body any) (int, http.Header, string)) {
	t.Helper()
	old := defaultWaits
	defaultWaits.desktop, defaultWaits.desktopIdle, defaultWaits.slept = waits.desktop, waits.desktopIdle, waits.slept
	s := newTestServer(t)
	defaultWaits = old
	f := &fakeDriver{}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 64, MemMiB: 65536}, rpc.Mux{}, rpc.Streams{
		api.BoxExecIn: func(ctx context.Context, _ json.RawMessage, conn net.Conn) error {
			return guestproto.ServeExec(ctx, conn, f.run)
		}})
	for _, id := range []string{"d", "plain"} {
		if err := errors.Join(s.store.putBox(api.Box{ID: id, Worker: "w1", State: api.BoxRunning, VCPUs: 2, MemMiB: 2048, Created: time.Now()}),
			s.store.putMeta(id, boxMeta{kind: api.BoxWork}),
			s.store.recordBoxNetwork(id, keys.EgressOpen, nil, nil, api.InboundProxy)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.setDesktop("d"); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	return s, f, func(method, path, token string, body any) (int, http.Header, string) {
		t.Helper()
		resp := doHTTPJSON(t, method, ts.URL+path, token, body)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header, string(b)
	}
}

func desktopToken(t *testing.T, s *Server, p api.TokenCreateParams) string {
	t.Helper()
	p.Name = randomHex(4)
	res, err := s.createToken(p)
	if err != nil {
		t.Fatal(err)
	}
	return res.Secret
}

func TestUseDesktop(t *testing.T) {
	s, f, ask := desktopServer(t, waitLimits{desktop: time.Minute, desktopIdle: time.Minute})
	admin := desktopToken(t, s, api.TokenCreateParams{Scopes: []string{"admin"}})
	use := func(session string, view int) (int, desktopHTTPResponse, string) {
		t.Helper()
		args := map[string]any{}
		if view > 0 {
			args = map[string]any{"view": view, "actions": []any{map[string]any{"insert": "x"}}}
		}
		code, _, body := ask(http.MethodPost, "/v1/boxes/d/desktop?wake=1", admin, map[string]any{"tool": "computer", "arguments": args, "session": session})
		var r desktopHTTPResponse
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Fatal(err)
		}
		return code, r, body
	}
	refused := func(why, session string, view int) {
		t.Helper()
		before := f.count("acted")
		if code, r, body := use(session, view); code != http.StatusConflict && !r.IsError || f.count("acted") != before {
			t.Errorf("%s: %d %s, acted %d times more", why, code, body, f.count("acted")-before)
		}
	}
	look := func() string {
		t.Helper()
		code, r, body := use("", 0)
		if code != http.StatusOK || len(r.Content) != 2 || r.Content[0].Text != "view 1" || r.Content[1].MimeType != "image/png" {
			t.Fatalf("a first look: %d %s", code, body)
		}
		return r.Session
	}

	first := look()
	if code, r, body := use(first, 1); code != http.StatusOK || r.IsError || f.count("acted") != 1 {
		t.Fatalf("acting on the last view: %d %s", code, body)
	}
	refused("a view already used", first, 1)
	refused("no session", "", 3)
	died := func() {
		d, _ := s.desktops.Load("d")
		d.(*desktopDriver).in.Close()
		<-d.(*desktopDriver).ctx.Done()
	}
	died()
	for what, lose := range map[string]func(){
		"the box slept and woke": func() {
			for _, step := range []string{"sleep", "wake"} {
				if code, _, body := ask(http.MethodPost, "/v1/boxes/d/"+step, admin, nil); code != http.StatusOK {
					t.Fatalf("%s: %d %s", step, code, body)
				}
			}
		},
		"the driver died": died,
	} {
		old := look()
		lose()
		refused(what, old, 1)
		if now := look(); now == old {
			t.Errorf("%s: the session is still %s", what, now)
		}
		// The new driver's view has the same number as the old one's.
		refused(what+", and another looked", old, 1)
		died()
	}

	look()
	before := f.count("acted")
	for _, args := range []string{`{"view":1,"actions":[{"insert":"x"}],"Actions":[]}`, `{"Actions":[],"view":1,"actions":[{"insert":"x"}]}`} {
		if code, _, body := ask(http.MethodPost, "/v1/boxes/d/desktop", admin, map[string]any{"tool": "computer", "arguments": json.RawMessage(args)}); code != http.StatusConflict || f.count("acted") != before {
			t.Errorf("%s without a session: %d %s", args, code, body)
		}
	}
	for what, body := range map[string]map[string]any{
		"a tool the driver doesn't list": {"tool": "launch_app"},
		"arguments that are no object":   {"tool": "apps", "arguments": "x"},
		"a field there isn't":            {"tool": "apps", "action": "x"},
		"arguments too long":             {"tool": "apps", "arguments": map[string]any{"query": strings.Repeat("x", maxDesktopArgs)}},
	} {
		if code, _, got := ask(http.MethodPost, "/v1/boxes/d/desktop", admin, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", what, code, got)
		}
	}
	for _, route := range []string{"POST /v1/boxes/plain/desktop", "GET /v1/boxes/plain/desktop/screenshot"} {
		method, path, _ := strings.Cut(route, " ")
		if code, _, got := ask(method, path, admin, map[string]any{"tool": "apps"}); code != http.StatusConflict || !strings.Contains(got, `"no_desktop"`) {
			t.Errorf("%s: %d %s", route, code, got)
		}
	}
}

func TestDesktopScopes(t *testing.T) {
	s, f, ask := desktopServer(t, waitLimits{desktop: time.Minute, desktopIdle: time.Minute})
	if _, err := s.store.addTestEnvironment("github.com/acme/app", "app"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("d", []string{"default:*"}); err != nil {
		t.Fatal(err)
	}
	asked := func() int { return f.count("apps") + f.count("get_desktop_state") }
	for _, c := range []struct {
		token     api.TokenCreateParams
		use, shot int
	}{
		{api.TokenCreateParams{Scopes: []string{"exec"}}, 200, 403},
		{api.TokenCreateParams{Scopes: []string{"boxes:read"}}, 403, 200},
		{api.TokenCreateParams{Scopes: []string{"boxes:write", "run"}}, 403, 403},
		{api.TokenCreateParams{Scopes: []string{"exec", "boxes:read"}, Boxes: []string{"plain"}}, 403, 403},
		{api.TokenCreateParams{Scopes: []string{"exec", "boxes:read"}, Environment: "app"}, 403, 403},
		{api.TokenCreateParams{Scopes: []string{"exec", "boxes:read"}, Profiles: []string{}}, 403, 403},
		{api.TokenCreateParams{Scopes: []string{"exec", "boxes:read"}, Profiles: []string{"default"}}, 200, 200},
	} {
		before := asked()
		secret := desktopToken(t, s, c.token)
		use, _, _ := ask(http.MethodPost, "/v1/boxes/d/desktop", secret, map[string]any{"tool": "apps"})
		shot, _, _ := ask(http.MethodGet, "/v1/boxes/d/desktop/screenshot", secret, nil)
		if use != c.use || shot != c.shot {
			t.Errorf("%+v: %d and %d, want %d and %d", c.token, use, shot, c.use, c.shot)
		}
		if use != 200 && shot != 200 && asked() != before {
			t.Errorf("%+v: the driver was asked", c.token)
		}
	}
}

func TestDesktopScreenshot(t *testing.T) {
	s, f, ask := desktopServer(t, waitLimits{desktop: time.Minute, desktopIdle: time.Minute, slept: 5 * time.Second})
	admin := desktopToken(t, s, api.TokenCreateParams{Scopes: []string{"admin"}})
	const path = "/v1/boxes/d/desktop/screenshot"
	code, h, body := ask(http.MethodGet, path+"?max_size=640", admin, nil)
	if code != http.StatusOK || body != string(webui.Icon()) || h.Get("Content-Type") != "image/png" || h.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(h.Get("Content-Security-Policy"), "sandbox") || h.Get("Cache-Control") != "no-store" {
		t.Errorf("%d %v", code, h)
	}
	msg := mustJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "hutch_desktop", "arguments": map[string]any{"box": "d", "screenshot": true}}})
	raw, err := s.mcpMessage(t.Context(), msg, nil)
	if got := string(raw.(json.RawMessage)); err != nil || !strings.Contains(got, `{"type":"image","data":"`+base64.StdEncoding.EncodeToString(webui.Icon())+`","mimeType":"image/png"}`) {
		t.Errorf("MCP: %.300s, %v", got, err)
	}
	for _, size := range []string{"0", "-1", "x", "70000"} {
		if code, _, _ := ask(http.MethodGet, path+"?max_size="+size, admin, nil); code != http.StatusBadRequest {
			t.Errorf("max_size %s: %d", size, code)
		}
	}
	// Its machine puts it to sleep during one, and says so after.
	setState := func(state api.BoxState) {
		if _, err := s.store.exec(`UPDATE boxes SET state = ? WHERE id = 'd'`, state); err != nil {
			t.Error(err)
		}
	}
	f.answer(func(json.RawMessage) string {
		time.AfterFunc(300*time.Millisecond, func() { setState(api.BoxAsleep) })
		return "gone\n"
	})
	if code, _, body := ask(http.MethodGet, path, admin, nil); code != http.StatusConflict || !strings.Contains(body, `"box_asleep"`) {
		t.Errorf("put to sleep meanwhile: %d %s", code, body)
	}
	f.answer(nil)
	setState(api.BoxRunning)
	if code, _, body := ask(http.MethodPost, "/v1/boxes/d/sleep", admin, nil); code != http.StatusOK {
		t.Fatal(body)
	}
	before := f.count("get_desktop_state")
	code, _, body = ask(http.MethodGet, path+"?wake=1", admin, nil)
	if b, err := s.store.box("d"); code != http.StatusConflict || !strings.Contains(body, `"box_asleep"`) || err != nil || b.State != api.BoxAsleep || f.count("get_desktop_state") != before {
		t.Errorf("asleep: %d %s; the box is %s now (%v)", code, body, b.State, err)
	}
}

func TestDesktopNeverAnswers(t *testing.T) {
	s, f, ask := desktopServer(t, waitLimits{desktop: 2 * time.Second, desktopIdle: time.Minute})
	admin := desktopToken(t, s, api.TokenCreateParams{Scopes: []string{"admin"}})
	for what, answer := range map[string]string{"nothing": "", "another call's answer": `{"id":77,"result":{}}` + "\n"} {
		f.answer(func(json.RawMessage) string { return answer })
		start := time.Now()
		code, _, body := ask(http.MethodPost, "/v1/boxes/d/desktop", admin, map[string]any{"tool": "computer"})
		if code != http.StatusServiceUnavailable || !strings.Contains(body, "didn't answer in time") || time.Since(start) > 10*time.Second {
			t.Errorf("%s: %d %.300s after %s", what, code, body, time.Since(start))
		}
	}
}

// Whatever a box answers, a call ends, within its memory, with an error that says so.
func TestDesktopAnswers(t *testing.T) {
	s, f, ask := desktopServer(t, waitLimits{desktop: time.Minute, desktopIdle: time.Minute})
	admin := desktopToken(t, s, api.TokenCreateParams{Scopes: []string{"admin"}})
	image := func(typ, data string) func(json.RawMessage) string {
		return func(id json.RawMessage) string {
			return fmt.Sprintf(`{"id":%s,"result":{"content":[{"type":"image","mimeType":%q,"data":%q}]}}`+"\n", id, typ, base64.StdEncoding.EncodeToString([]byte(data)))
		}
	}
	for what, c := range map[string]struct {
		reply func(json.RawMessage) string
		want  string
	}{
		"no JSON": {func(json.RawMessage) string { return "<html>\n" }, "isn't MCP"},
		"an error": {func(id json.RawMessage) string {
			return fmt.Sprintf(`{"id":%s,"error":{"message":"no \u001b[2Jway"}}`, id) + "\n"
		}, "no [2Jway"},
		"a line without end":    {func(json.RawMessage) string { return strings.Repeat("x", maxDesktopAnswer+8192) }, "over 32 MiB"},
		"HTML for a PNG":        {image("image/png", "<html><script>alert(1)</script>"), "isn't a PNG or JPEG"},
		"a page as its picture": {image("text/html; charset=utf-8", "<html>"), "isn't a PNG or JPEG"},
		"an SVG":                {image("image/svg+xml", "<svg/>"), "isn't a PNG or JPEG"},
	} {
		f.answer(c.reply)
		for _, route := range []string{"POST /v1/boxes/d/desktop", "GET /v1/boxes/d/desktop/screenshot"} {
			method, path, _ := strings.Cut(route, " ")
			code, h, body := ask(method, path, admin, map[string]any{"tool": "computer"})
			if code != http.StatusServiceUnavailable || !strings.Contains(body, c.want) || h.Get("Content-Type") != "application/json" {
				t.Errorf("%s, %s: %d %.300s", route, what, code, body)
			}
		}
	}
	f.answer(nil)
	if code, _, body := ask(http.MethodPost, "/v1/boxes/d/desktop", admin, map[string]any{"tool": "computer"}); code != http.StatusOK {
		t.Errorf("afterwards: %d %s", code, body)
	}
}

func TestDesktopDriverStops(t *testing.T) {
	s, f, ask := desktopServer(t, waitLimits{desktop: time.Minute, desktopIdle: 200 * time.Millisecond})
	admin := desktopToken(t, s, api.TokenCreateParams{Scopes: []string{"admin"}})
	if code, _, body := ask(http.MethodPost, "/v1/boxes/d/desktop", admin, map[string]any{"tool": "apps"}); code != http.StatusOK {
		t.Fatal(body)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		running := f.running
		f.mu.Unlock()
		if _, kept := s.desktops.Load("d"); running == 0 && !kept {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("nobody uses it, and it still runs")
		}
	}
}
