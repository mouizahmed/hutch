package server

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// deniedEnvironment is an environment with a published template whose boxes
// the lead has to fetch for.
func (v *repoVM) deniedEnvironment(name string) {
	v.t.Helper()
	v.call(http.MethodPost, "/v1/environments", map[string]any{"name": name,
		"repos": []map[string]any{{"repo": "github.com/acme/app", "path": "."}}, "recipe": map[string]string{"hutch.toml": "network.egress = \"deny\"\n"}}, http.StatusCreated)
	v.snapshot(name, map[string]any{})
}

// refused fails unless making a box of environment is answered as the user's to
// fix, and returns what was said.
func (v *repoVM) refused(environment, box string) string {
	v.t.Helper()
	resp := doHTTPJSON(v.t, http.MethodPost, v.url+"/v1/boxes", v.token, map[string]any{"id": box, "environment": environment})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	body := string(raw)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"code":"repository_unreachable"`) {
		v.t.Errorf("%s: %d %s", box, resp.StatusCode, body)
	}
	if _, err := v.s.store.box(box); err == nil {
		v.t.Errorf("%s is still there", box)
	}
	return body
}

// server is a TLS server that counts the connections made to it, and whose
// certificate the lead trusts.
func server(t *testing.T, h http.Handler) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var conns atomic.Int32
	s := httptest.NewUnstartedServer(h)
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	s.StartTLS()
	t.Cleanup(s.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	old := leadCA
	leadCA = ca
	t.Cleanup(func() { leadCA = old })
	return s, &conns
}

// public makes example.com:443, a name the test certificate has, be s: a server
// at a public address. Everything else is dialed as ever.
func public(t *testing.T, s *httptest.Server) {
	t.Helper()
	dial := leadDial
	leadDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "example.com:443" {
			return (&net.Dialer{}).DialContext(ctx, network, s.Listener.Addr().String())
		}
		return dial(ctx, network, addr)
	}
	t.Cleanup(func() { leadDial = dial })
}

// The lead reaches no address a box couldn't: not its own machine or a private
// network, by address, by name or by being redirected there.
func TestLeadFetchesFromPublicAddressesOnly(t *testing.T) {
	v := newRepoVM(t, "app")
	v.deniedEnvironment("lim")
	private, reached := server(t, http.NotFoundHandler())
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	t.Cleanup(plain.Close)
	_, port, _ := net.SplitHostPort(private.Listener.Addr().String())
	var to atomic.Value
	to.Store("")
	var redirected atomic.Int32
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		http.Redirect(w, r, to.Load().(string)+"/info/refs?"+r.URL.RawQuery, http.StatusFound)
	}))
	t.Cleanup(front.Close)
	public(t, front)
	leadProtocols = "https"
	for name, c := range map[string]struct{ url, to string }{
		"address":            {private.URL, ""},
		"name":               {"https://localhost:" + port, ""},
		"redirect":           {"https://example.com", private.URL},
		"redirect-to-a-name": {"https://example.com", "https://localhost:" + port},
		"redirect-to-http":   {"https://example.com", plain.URL},
		"http":               {plain.URL, ""},
	} {
		to.Store(c.to + "/acme/app.git")
		remoteURL = func(string) string { return c.url + "/acme/app.git" }
		before := redirected.Load()
		v.refused("lim", name)
		if c.to != "" && redirected.Load() == before {
			t.Errorf("%s: the public server wasn't asked", name)
		}
		if n := reached.Swap(0); n != 0 {
			t.Errorf("%s: the lead connected to a private address %d times", name, n)
		}
	}
}

// A repository on a private network the box is allowed to reach is fetched by
// the box itself.
func TestAllowedPrivateRepositoryIsFetchedByTheBox(t *testing.T) {
	v := newRepoVM(t)
	githubBox(t, v.s, "work", "", api.BoxRunning)
	if err := v.s.store.recordBoxNetwork("work", "deny", nil, []string{"git.corp.lan:443"}, api.InboundProxy); err != nil {
		t.Fatal(err)
	}
	if !v.s.boxReaches("work", "git.corp.lan/a/b") || v.s.boxReaches("work", "git.other.lan/a/b") {
		t.Error("network.allow doesn't say what the box fetches itself")
	}
}

// One box that is slow to take what it's handed holds up no other.
func TestSlowBoxDoesNotHoldUpAnother(t *testing.T) {
	v := newRepoVM(t, "app")
	v.deniedEnvironment("lim")
	v.push("app", "NEW", "x\n")
	stalled, release := make(chan struct{}), make(chan struct{})
	v.handed = func(p api.ExecParams) {
		if p.ID == "slow" && slices.Contains(p.Argv, "index-pack") {
			close(stalled)
			<-release
		}
	}
	create := func(id string) <-chan int {
		done := make(chan int, 1)
		go func() {
			resp := doHTTPJSON(t, http.MethodPost, v.url+"/v1/boxes", v.token, map[string]any{"id": id, "environment": "lim"})
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			done <- resp.StatusCode
		}()
		return done
	}
	slow := create("slow")
	<-stalled
	select {
	case code := <-create("quick"):
		if code != http.StatusCreated {
			t.Errorf("quick: %d", code)
		}
	case <-time.After(20 * time.Second):
		t.Error("a second box waits for the first one's")
	}
	close(release)
	if code := <-slow; code != http.StatusCreated {
		t.Errorf("slow: %d", code)
	}
}

// Git on a mirror gets none of hutchd's environment, and as root none of its
// user.
func TestMirrorGitRunsApart(t *testing.T) {
	t.Setenv("HUTCH_SECRET", "x")
	s := newTestServer(t)
	cmd, _ := s.mirrorGit(t.Context(), t.TempDir(), "version")
	for _, e := range cmd.Env {
		if strings.HasPrefix(e, "HUTCH_SECRET=") {
			t.Error("git gets hutchd's environment")
		}
	}
	if c := cmd.SysProcAttr.Credential; (os.Geteuid() == 0) != (c != nil && c.Uid == gitUser && c.Gid == gitUser && c.Groups == nil) {
		t.Errorf("git runs as %+v", c)
	}
}

// A fetch that stalls ends, one that the disk has no room for is refused, and
// what a box says is read only so far.
func TestFetchForBoxIsBounded(t *testing.T) {
	v := newRepoVM(t, "app")
	v.deniedEnvironment("lim")
	v.push("app", "NEW", "x\n")
	real := remoteURL
	fails := func(what, box string, want int, says string) {
		t.Helper()
		start := time.Now()
		body := string(v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": box, "environment": "lim"}, want))
		if !strings.Contains(body, says) {
			t.Errorf("%s: %s", what, body)
		}
		if took := time.Since(start); took > 30*time.Second {
			t.Errorf("%s: took %s", what, took)
		}
	}

	t.Run("stall", func(t *testing.T) {
		release := make(chan struct{})
		silent, _ := server(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		defer close(release)
		public(t, silent)
		stall, protocols := leadStall, leadProtocols
		leadStall, leadProtocols = 2, "https"
		remoteURL = func(string) string { return "https://example.com/acme/app.git" }
		defer func() { leadStall, leadProtocols, remoteURL = stall, protocols, real }()
		fails("a silent server", "stall", http.StatusInternalServerError, "too slow")
	})
	t.Run("disk", func(t *testing.T) {
		disk := leadDisk
		leadDisk = func(string) api.Disk { return api.Disk{Total: 100, Free: 1} }
		defer func() { leadDisk = disk }()
		fails("a full disk", "full", http.StatusServiceUnavailable, "machine.disk_reserve")
	})
	t.Run("box", func(t *testing.T) {
		v.flood = func(p api.ExecParams) bool { return p.ID == "loud" && slices.Contains(p.Argv, "for-each-ref") }
		defer func() { v.flood = nil }()
		fails("a box that says too much", "loud", http.StatusInternalServerError, "wrote more than")
	})
}

// A repository that leaves its environment takes its mirror with it.
func TestMirrorLeavesWithItsRepository(t *testing.T) {
	v := newRepoVM(t, "app", "lib")
	v.call(http.MethodPost, "/v1/environments", map[string]any{"name": "lim",
		"repos":  []map[string]any{{"repo": "github.com/acme/app", "path": "."}, {"repo": "github.com/acme/lib", "path": "lib"}},
		"recipe": map[string]string{"hutch.toml": "network.egress = \"deny\"\n"}}, http.StatusCreated)
	v.snapshot("lim", map[string]any{})
	v.call(http.MethodPost, "/v1/boxes", map[string]any{"id": "work", "environment": "lim"}, http.StatusCreated)
	id := v.detail("lim").Environment.ID
	app, lib := v.s.mirrorPath(id, "github.com/acme/app"), v.s.mirrorPath(id, "github.com/acme/lib")
	for _, m := range []string{app, lib} {
		if _, err := os.Stat(m); err != nil {
			t.Fatal(err)
		}
	}
	v.call(http.MethodDelete, "/v1/environments/lim/repos?path=lib", nil, http.StatusOK)
	if _, err := os.Stat(lib); !os.IsNotExist(err) {
		t.Errorf("lib's mirror is left: %v", err)
	}
	if _, err := os.Stat(app); err != nil {
		t.Errorf("app's mirror: %v", err)
	}
}

// Git words a refusal differently from one version to the next, and only a
// refusal is the user's to fix.
func TestRefusedFetchIsRecognized(t *testing.T) {
	for said, want := range map[string]bool{
		`fatal: could not read Username for 'https://github.com': terminal prompts disabled`:      true,
		`fatal: unable to access 'https://h/r/': Protocol "http" disabled (in redirect)`:          true,
		`fatal: unable to access 'https://h/r/': Protocol "http" is disabled (in redirect)`:       true,
		`fatal: transport 'http' not allowed`:                                                     true,
		`fatal: unable to access 'https://h/r/': CONNECT tunnel failed, response 403`:             true,
		`fatal: unable to access 'https://h/r/': Received HTTP code 403 from proxy after CONNECT`: true,
		`fatal: unable to access 'https://h/r/': Could not resolve host: h`:                       false,
		`fatal: unable to access 'https://h/r/': The requested URL returned error: 503`:           false,
	} {
		if got := rpc.KindOf(refused(errors.New("exit 128"), said)) == rpc.Unreachable; got != want {
			t.Errorf("%s: refused %v", said, got)
		}
	}
}
