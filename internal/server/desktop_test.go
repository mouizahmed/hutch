package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// Whatever keeps a box from a desktop leaves it without one, to be asked again.
func TestAddDesktop(t *testing.T) {
	s := newTestServer(t)
	const mirrors, blocked = "'http://archive.ubuntu.com/a/InRelease' a 0 \n'http://archive.ubuntu.com/a/Packages.gz' b 0 \n'https://deb.example.com/InRelease' c 0 \n", "blocks archive.ubuntu.com, "
	var mu sync.Mutex
	installs := map[string]int{}
	fail, installing := map[string]bool{"fails": true}, make(chan string)
	stays := map[string]bool{"slept": true, "deleted": true}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 64, MemMiB: 65536}, rpc.Mux{
		api.BoxRm: rpc.Typed(func(context.Context, api.IDParams, *rpc.Out) (any, error) { return nil, nil }),
		api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
			return api.Box{ID: p.ID, State: api.BoxRunning, VCPUs: 2, MemMiB: 2048, Created: time.Now()}, nil
		}),
		api.BoxExec: rpc.Typed(func(ctx context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
			switch {
			case p.Argv[0] == "apt-get":
				return rpc.ExitCode(0), out.Stdout([]byte(mirrors))
			case p.ID == "noapt" && p.Argv[len(p.Argv)-1] == "command -v apt-get":
				return rpc.ExitCode(1), nil
			case !slices.Contains(p.Argv, string(agents.Desktop)):
				return rpc.ExitCode(0), nil
			}
			mu.Lock()
			installs[p.ID]++
			failing, staying := fail[p.ID], stays[p.ID]
			fail[p.ID], stays[p.ID] = false, false
			mu.Unlock()
			if staying {
				installing <- p.ID
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if failing {
				return rpc.ExitCode(1), out.Stderr([]byte("Reading package lists...\nE: no space left\n"))
			}
			return rpc.ExitCode(0), nil
		}),
	}, nil)
	if _, err := s.store.addTestEnvironment("github.com/acme/app", "app"); err != nil {
		t.Fatal(err)
	}
	const isolated = "github.com/acme/app"
	if _, err := s.store.exec(`UPDATE environments SET isolated = 1 WHERE id = ?`, isolated); err != nil {
		t.Fatal(err)
	}
	all := []string{"github.com", "release-assets.githubusercontent.com", "deb.example.com"}
	if _, _, err := s.store.putConfig("machine", 0, "version = 1\nlimits.awake_boxes = 20\n"); err != nil {
		t.Fatal(err)
	}
	box := func(id string, mem int, kind api.BoxKind, environment string, egress keys.EgressMode, domains []string, allow ...string) {
		t.Helper()
		b := api.Box{ID: id, Worker: "w1", State: api.BoxRunning, Kind: kind, Environment: environment, VCPUs: 2, MemMiB: mem, Created: time.Now()}
		if err := errors.Join(s.store.putBox(b), s.store.putMeta(id, boxMeta{environment: environment, kind: kind, isolated: environment != ""}),
			s.store.recordBoxNetwork(id, egress, domains, allow, api.InboundProxy)); err != nil {
			t.Fatal(err)
		}
	}
	box("open", 2048, api.BoxWork, "", keys.EgressOpen, nil)
	box("small", 1024, api.BoxWork, "", keys.EgressOpen, nil)
	box("noapt", 2048, api.BoxWork, "", keys.EgressOpen, nil)
	box("fails", 2048, api.BoxWork, "", keys.EgressOpen, nil)
	box("app-template", 2048, api.BoxTemplate, isolated, keys.EgressOpen, nil)
	box("isolated", 2048, api.BoxWork, isolated, keys.EgressDeny, nil)
	box("listed", 2048, api.BoxWork, "", keys.EgressAllowlist, append(all, "archive.ubuntu.com"))
	box("allowed", 2048, api.BoxWork, "", keys.EgressAllowlist, all, "archive.ubuntu.com:80")
	box("slept", 2048, api.BoxWork, "", keys.EgressOpen, nil)
	box("deleted", 2048, api.BoxWork, "", keys.EgressOpen, nil)

	ts := httptest.NewServer(s.HTTPHandler())
	t.Cleanup(ts.Close)
	token := func(p api.TokenCreateParams) string {
		t.Helper()
		p.Name = fmt.Sprint(p.Scopes, p.Boxes)
		res, err := s.createToken(p)
		if err != nil {
			t.Fatal(err)
		}
		return res.Secret
	}
	admin := token(api.TokenCreateParams{Scopes: []string{"admin"}})
	add := func(id, token string) (int, string) {
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes/"+id+"/desktop/install", token, nil)
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	check := func(what, id, token, want string, has bool, ran int) {
		t.Helper()
		code, body := add(id, token)
		b, err := s.store.box(id)
		mu.Lock()
		defer mu.Unlock()
		if (code == http.StatusOK) != (want == "") || !strings.Contains(body, want) || err != nil || b.Desktop != has || installs[id] != ran {
			t.Errorf("%s: %d %s; desktop %v, installed %d times, %v", what, code, body, b.Desktop, installs[id], err)
		}
	}

	check("a token that can't run commands", "open", token(api.TokenCreateParams{Scopes: []string{"boxes:read", "boxes:write"}}), "forbidden", false, 0)
	check("a token for another box", "open", token(api.TokenCreateParams{Scopes: []string{"exec"}, Boxes: []string{"small"}}), "forbidden", false, 0)
	check("a token that runs commands", "open", token(api.TokenCreateParams{Scopes: []string{"exec"}, Boxes: []string{"open"}}), "", true, 1)
	check("a box that has one", "open", admin, "", true, 1)
	wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/boxes", admin, map[string]any{"id": "copy", "from": "open"}), http.StatusCreated, "copy it")
	check("its copy, which has it", "copy", admin, "", true, 0)
	check("too little memory", "small", admin, "needs 2 GB of memory", false, 0)
	check("no apt-get", "noapt", admin, "needs an image with apt-get", false, 0)
	check("an install that fails", "fails", admin, "E: no space left", false, 1)
	check("the same again", "fails", admin, "", true, 2)
	check("a template box", "app-template", admin, "set desktop = true", false, 0)
	check("an isolated box", "isolated", admin, blocked+"deb.example.com, github.com, release-assets", false, 0)
	check("an HTTP mirror listed, which the proxy doesn't carry", "listed", admin, blocked[:len(blocked)-2]+", where", false, 0)
	check("a limit that lets it through", "allowed", admin, "", true, 1)
	if egress, _, _ := s.store.boxNetwork("isolated"); egress != keys.EgressDeny {
		t.Errorf("the isolated box's network is %s now", egress)
	}
	if err := s.store.setBoxNetwork("isolated", keys.EgressOpen, nil, api.InboundProxy); err != nil {
		t.Fatal(err)
	}
	check("an isolated box let out", "isolated", admin, "", true, 1)

	for id, stop := range map[string]func() error{
		"slept":   func() error { _, err := s.sleepBoxByID(t.Context(), "slept"); return err },
		"deleted": func() error { _, err := s.boxRm(t.Context(), api.RmParams{ID: "deleted", Force: true}); return err },
	} {
		done := background(func() error {
			if code, body := add(id, admin); code == http.StatusOK || !strings.Contains(body, "got no desktop") {
				return fmt.Errorf("answered %d %s", code, body)
			}
			return nil
		})
		select {
		case <-installing:
		case err := <-done:
			t.Errorf("%s wasn't being installed: %v", id, err)
			continue
		}
		if err := errors.Join(ends(t, background(stop)), ends(t, done)); err != nil {
			t.Errorf("%s while it's installed: %v", id, err)
		}
	}
	check("one that was put to sleep meanwhile", "slept", admin, "", true, 2)
	holdsNothing(t, s)
}

// The agents in a box with a desktop have the server that drives it, but for one
// of yours by its name, which is kept whole.
func TestDesktopMCP(t *testing.T) {
	s := newTestServer(t)
	var mu sync.Mutex
	boxes := map[string]map[string]map[string]any{} // by box and agent, the fields of its desktop server
	skills := map[string]bool{}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxGuestVersion: rpc.Typed(func(context.Context, api.IDParams, *rpc.Out) (any, error) { return guestproto.Version, nil }),
		api.BoxExec: rpc.Typed(func(_ context.Context, p api.ExecParams, _ *rpc.Out) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			if p.Argv[len(p.Argv)-1] == string(agents.Tools) && p.User != "root" {
				skills[p.ID] = true
			}
			return rpc.ExitCode(0), nil
		}),
		api.BoxFiles: rpc.Typed(func(_ context.Context, p api.FilesParams, _ *rpc.Out) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			if boxes[p.ID] == nil {
				boxes[p.ID] = map[string]map[string]any{}
			}
			for _, f := range p.Files.Files {
				for _, a := range agents.Builtin() {
					if a.MCP == nil || a.MCP.File != f.Path {
						continue
					}
					if !f.Merge || slices.ContainsFunc(f.Delete, func(d []string) bool { return slices.Equal(d, []string{a.MCP.Key, "desktop"}) }) {
						delete(boxes[p.ID], a.Name)
					}
					if server := agents.MCPServers(f.Path, f.Data, a.MCP.Key)["desktop"]; server != nil {
						if boxes[p.ID][a.Name] == nil {
							boxes[p.ID][a.Name] = map[string]any{}
						}
						maps.Copy(boxes[p.ID][a.Name], server)
					}
				}
			}
			return nil, nil
		}),
	}, nil)
	claude := agents.Builtin()["claude"]
	putLayer(t, s.store, api.UserLayer{Files: map[string][]guestproto.File{
		"claude": {{Path: claude.MCP.File, Merge: true, Data: []byte(`{"mcpServers":{"desktop":{"command":"synced"}}}`)}}}})
	if _, err := s.store.addTestEnvironment("github.com/acme/app", "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.exec(`UPDATE environments SET isolated = 1`); err != nil {
		t.Fatal(err)
	}
	check := func(what, box, synced, others string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		for _, a := range agents.Builtin() {
			if a.MCP == nil {
				continue
			}
			want, server := others, boxes[box][a.Name]
			if a.Name == "claude" {
				want = synced
			}
			got := fmt.Sprint(cmp.Or(server["command"], server["url"], server["serverUrl"], any("")))
			if got = strings.Trim(got, "[]"); got != want || server["command"] != nil && a.MCP.URL(server) != "" {
				t.Errorf("%s: %s in %s has %v, want %q", what, a.Name, box, server, want)
			}
		}
	}
	w, err := s.worker("w1")
	if err != nil {
		t.Fatal(err)
	}
	const ours, yours = "hutch-desktop-mcp", "https://yours.example/mcp"
	for id, environment := range map[string]string{"plain": "", "desk": "", "isolated": "github.com/acme/app"} {
		creds := []string{"default:claude"}
		if environment != "" {
			creds = nil
		}
		b := api.Box{ID: id, Worker: "w1", State: api.BoxRunning, Environment: environment, VCPUs: 2, MemMiB: 2048}
		if err := errors.Join(s.store.putBox(b), s.store.putMeta(id, boxMeta{environment: environment, kind: api.BoxWork, isolated: environment != ""}),
			s.applyUserLayer(t.Context(), w, id, creds)); err != nil {
			t.Fatal(err)
		}
		if id == "plain" {
			continue
		}
		if err := s.installDesktop(t.Context(), w, id, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	check("without a desktop", "plain", "synced", "")
	check("given a desktop", "desk", "synced", ours)
	check("given a desktop", "isolated", ours, ours)
	if skills["plain"] || !skills["desk"] || !skills["isolated"] {
		t.Errorf("the boxes given the desktop's skill are %v", skills)
	}
	clear(boxes)
	if err := s.applyUserLayer(t.Context(), w, "desk", []string{"default:claude"}); err != nil {
		t.Fatal(err)
	}
	check("made with a desktop", "desk", "synced", ours)

	if _, err := s.mcpSharedPut(t.Context(), api.MCPPutParams{Name: "desktop", URL: yours}); err != nil {
		t.Fatal(err)
	}
	check("with one in its profile", "desk", yours, yours)
	if err := s.applyUserLayer(t.Context(), w, "desk", []string{"default:claude"}); err != nil {
		t.Fatal(err)
	}
	check("set up again", "desk", yours, yours)
	if err := s.mcpSharedRm(t.Context(), "default", "desktop"); err != nil {
		t.Fatal(err)
	}
	check("with that one gone", "desk", "synced", ours)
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
	if code, body := ask("box-b"); code != http.StatusConflict || !strings.Contains(body, `"no_desktop"`) || !strings.Contains(body, "add one to it") {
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
