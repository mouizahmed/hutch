package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The desktop is installed when hutch.toml asks for it, while the build is online.
func TestDesktopSetting(t *testing.T) {
	v := newRepoVM(t, "app")
	for name, toml := range map[string]string{"with": "desktop = true\n", "without": ""} {
		v.call(http.MethodPost, "/v1/environments", map[string]any{"name": name, "repos": []map[string]any{{"repo": "github.com/acme/app"}},
			"recipe": map[string]string{"hutch.toml": toml + "network.egress = \"deny\"\n"}}, http.StatusCreated)
		v.template(name, map[string]any{})
		var ran []keys.EgressMode
		for _, c := range v.ran {
			if c.box == name+"-template" && strings.Contains(c.argv, string(agents.Desktop)) {
				ran = append(ran, c.egress)
			}
		}
		// Its boxes have it, asleep too, and so has what's made from them.
		v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": name + "-box", "environment": name}, http.StatusCreated)
		v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": name + "-fork", "from": name + "-box"}, http.StatusCreated)
		v.call(http.MethodPost, "/v1/snapshots", map[string]any{"box": name + "-box", "name": name + "-saved"}, http.StatusCreated)
		v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": name + "-again", "from": name + "-saved"}, http.StatusCreated)
		v.call(http.MethodPost, "/v1/boxes/"+name+"-box/sleep", nil, http.StatusOK)
		for _, id := range []string{"box", "fork", "again"} {
			var b api.Box
			if err := json.Unmarshal(v.call(http.MethodGet, "/v1/boxes/"+name+"-"+id, nil, http.StatusOK), &b); err != nil || b.Desktop != (name == "with") {
				t.Errorf("%s: desktop is %v (%v)", b.ID, b.Desktop, err)
			}
		}
		if name == "without" && len(ran) != 0 || name == "with" && (len(ran) != 1 || ran[0] != keys.EgressOpen) {
			t.Errorf("%s: the desktop was installed with egress %q", name, ran)
		}
	}
}

func TestDesktopNeedsApt(t *testing.T) {
	s := newTestServer(t)
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxExec: rpc.Typed(func(_ context.Context, p api.ExecParams, _ *rpc.Out) (any, error) {
			if p.Argv[len(p.Argv)-1] == "command -v apt-get" {
				return rpc.ExitCode(1), nil
			}
			return rpc.ExitCode(0), nil
		}),
	}, nil)
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "b", Worker: "w1", State: api.BoxRunning}); err != nil {
		t.Fatal(err)
	}
	err = s.installAgents(t.Context(), w, "b", []byte("desktop = true\n"), &strings.Builder{}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "needs an image with apt-get") {
		t.Errorf("got %v, want the reason", err)
	}
}

// What a build stops spares the desktop, and restarting a box's services does too.
func TestServicePIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "init.json")
	status, _ := json.Marshal([]guestproto.ServiceStatus{
		{Name: "hutch-guest", PID: 10, Since: time.Now()},
		{Name: "desktop: x", PID: 11, UID: 1000, Since: time.Now()},
		{Name: "service: redis-server", PID: 12, UID: 1000, Since: time.Now()},
		{Name: "service: false", UID: 1000, Fails: 1},
	})
	if err := os.WriteFile(path, status, 0o600); err != nil {
		t.Fatal(err)
	}
	for script, want := range map[string]string{servicePIDs: "12", devServices + onlyPIDs: "11 12"} {
		out, err := exec.Command("sh", "-c", strings.ReplaceAll(script, guestproto.InitStatusPath, path)).Output()
		if got := strings.Join(strings.Fields(string(out)), " "); err != nil || got != want {
			t.Errorf("%s: got %q (%v), want %q", script, got, err, want)
		}
	}
}

// A desktop's link is at an address browsers treat as secure, or is refused with why.
func TestDesktopLink(t *testing.T) {
	lo, hi := freePorts(t, 2)
	r := newPreviewRig(t, t.TempDir(), lo, hi)
	if err := r.s.store.setDesktop("box-a"); err != nil {
		t.Fatal(err)
	}
	_, loopback, _ := net.SplitHostPort(r.s.resolvePreviewListen())
	over := func(host, listen string, cli bool) (previewLinkHTTPResponse, string, *http.Response) {
		r.s.mu.Lock()
		r.s.previewListen = net.JoinHostPort(listen, loopback)
		r.s.mu.Unlock()
		scheme, name, _ := strings.Cut(host, "://")
		req := httptest.NewRequest(http.MethodGet, "http://"+name+"/v1/boxes/box-a/desktop/link", nil)
		req.Header.Set("Authorization", "Bearer "+r.admin)
		req.Header.Set("X-Forwarded-Proto", scheme)
		if cli {
			req = req.WithContext(context.WithValue(req.Context(), cliCaller{}, &api.APIToken{Scopes: []string{"admin"}}))
		}
		w := httptest.NewRecorder()
		r.s.HTTPHandler().ServeHTTP(w, req)
		var link previewLinkHTTPResponse
		var refusal struct{ Code string }
		if err := errors.Join(json.Unmarshal(w.Body.Bytes(), &link), json.Unmarshal(w.Body.Bytes(), &refusal)); err != nil {
			t.Fatal(err)
		}
		return link, refusal.Code, w.Result()
	}
	for _, c := range []struct {
		name, host, listen string
		cli                bool
		origin             string // "" for needs_https
	}{
		{"plain HTTP", "http://" + lead + ":7420", "127.0.0.1", false, ""},
		{"an HTTPS proxy", "https://" + lead, "127.0.0.1", false, fmt.Sprintf("https://%s:%d", lead, lo)},
		{"a tunnel", "http://localhost:7420", "127.0.0.1", false, "http://6080.box-a.localhost:" + loopback},
		{"the CLI, with previews on loopback", "http://localhost", "127.0.0.1", true, "http://6080.box-a.localhost:" + loopback},
		{"the CLI, with previews on an address", "http://localhost", lead, true, ""},
	} {
		// The box's port is open already, on an address this machine has.
		link, code, resp := over(c.host, c.listen, c.cli)
		if c.origin == "" && (resp.StatusCode != http.StatusConflict || code != "needs_https") || c.origin != "" && link.PreviewOrigin != c.origin {
			t.Errorf("%s: %d %q %+v, want %q", c.name, resp.StatusCode, code, link, c.origin)
		}
	}

	link, _, _ := over("http://localhost:7420", "127.0.0.1", false)
	if code, body := get(t, tabs(t), link.URL); code != http.StatusOK || body != "served  /" {
		t.Errorf("opened, it's %d %s", code, body)
	}
	ask := func(box string) (int, string) {
		resp := doHTTPJSON(t, http.MethodGet, r.api.URL+"/v1/boxes/"+box+"/desktop/link", r.admin, nil)
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := ask("box-b"); code != http.StatusConflict || !strings.Contains(body, `"no_desktop"`) {
		t.Errorf("a box without one: %d %s", code, body)
	}
	if got, err := mcpTool(t, r.s, &api.APIToken{Scopes: []string{"admin"}}, "hutch_box_ports", map[string]any{"box": "box-a", "desktop": true}); err != nil || !strings.Contains(got, "http://6080.box-a.localhost:"+loopback) {
		t.Errorf("MCP: %s, %v", got, err)
	}
	if err := r.s.store.setBoxNetwork("box-a", keys.EgressOpen, nil, api.InboundLocked); err != nil {
		t.Fatal(err)
	}
	if code, body := ask("box-a"); code != http.StatusForbidden || !strings.Contains(body, `"inbound_locked"`) {
		t.Errorf("a locked box: %d %s", code, body)
	}
}
