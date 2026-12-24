package server

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

type copyEnv struct {
	s             *Server
	url           string
	admin, writer api.TokenCreateResult
}

func newCopyEnv(t *testing.T) *copyEnv {
	t.Helper()
	e := &copyEnv{s: newTestServer(t)}
	serveWorkerWithStreams(t, e.s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 64, MemMiB: 65536}, rpc.Mux{
		api.BoxRm: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
		api.BoxBoot: rpc.Typed(func(_ context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
			return api.Box{ID: p.ID, State: api.BoxRunning, Image: p.Image, Created: time.Now().UTC()}, nil
		}),
		api.BoxSnapshot: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			return e.s.store.box(p.ID)
		}),
	}, nil)
	// These tests make more boxes than the default lets run at once.
	if _, _, err := e.s.store.putConfig("machine", 0, "version = 1\nlimits.awake_boxes = 100\n"); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(e.s.HTTPHandler())
	t.Cleanup(ts.Close)
	e.url = ts.URL
	var err error
	if e.admin, err = e.s.createToken(api.TokenCreateParams{Name: "admin"}); err != nil {
		t.Fatal(err)
	}
	if e.writer, err = e.s.createToken(api.TokenCreateParams{Name: "writer", Scopes: []string{"boxes:read", "boxes:write", "exec", "run", "logins"}}); err != nil {
		t.Fatal(err)
	}
	return e
}

// source puts an asleep box in place with a policy, in environment if named.
func (e *copyEnv) source(t *testing.T, id, environment string, egress keys.EgressMode, domains ...string) {
	t.Helper()
	githubBox(t, e.s, id, environment, api.BoxAsleep)
	m := boxMeta{environment: environment, kind: api.BoxWork}
	// Made while its environment was as it is now.
	m.isolated = e.s.isolatedEnvironment(environment)
	if err := e.s.store.putMeta(id, m); err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.setBoxCredentials(id, []string{}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.recordBoxNetwork(id, egress, domains, []string{"10.0.0.5:5432"}, api.InboundLocked); err != nil {
		t.Fatal(err)
	}
}

// environment adds an environment whose hutch.toml is text.
func (e *copyEnv) environment(t *testing.T, slug, text string, isolated bool) string {
	t.Helper()
	env, err := e.s.store.addEnvironment(api.Environment{ID: "env_" + slug, Slug: slug, Isolated: isolated})
	if err != nil {
		t.Fatal(err)
	}
	if text != "" {
		if _, err := e.s.store.editRecipe(env.ID, "test", func(files map[string][]byte) error {
			files["hutch.toml"] = []byte(text)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	return env.ID
}

// policy is what id is recorded with, like "deny [] locked [10.0.0.5:5432]".
func (e *copyEnv) policy(id string) string {
	egress, domains, inbound := e.s.store.boxNetwork(id)
	return fmt.Sprintf("%s %v %s %v", egress, domains, inbound, e.s.store.boxAllow(id))
}

func (e *copyEnv) post(t *testing.T, secret, path string, body any) (int, string) {
	t.Helper()
	res := doHTTPJSON(t, http.MethodPost, e.url+path, secret, body)
	defer res.Body.Close()
	var out struct {
		ID    string `json:"id"`
		Box   string `json:"box"`
		Error string `json:"error"`
	}
	_ = json.NewDecoder(res.Body).Decode(&out)
	if res.StatusCode >= 300 {
		return res.StatusCode, out.Error
	}
	if out.ID == "" {
		out.ID = out.Box
	}
	return res.StatusCode, out.ID
}

// Every way of copying a box keeps the source's egress, domains, network.allow
// and inbound setting.
func TestEveryCopyKeepsNetworkPolicy(t *testing.T) {
	e := newCopyEnv(t)
	envID := e.environment(t, "app", "network.allow = [\"10.0.0.5:5432\"]\n", false)
	e.settings(t, "[grants.\"env_app\"]\nnetwork.allow = [\"10.0.0.5:5432\"]\n")
	e.source(t, "outside", "", keys.EgressAllowlist, "go.dev")
	e.source(t, "inside", envID, keys.EgressDeny)
	admin := &tokenMCPBackend{s: e.s, tok: &e.admin.Token}
	id := 0
	for _, src := range []string{"outside", "inside"} {
		http := func(path string, body map[string]any) func() (string, error) {
			return func() (string, error) {
				code, got := e.post(t, e.writer.Secret, path, body)
				if code >= 300 {
					return "", fmt.Errorf("%d %s", code, got)
				}
				return got, nil
			}
		}
		name := func() string { id++; return fmt.Sprintf("copy-%d", id) }
		created, forked, restored := name(), name(), name()
		ways := map[string]func() (string, error){
			"POST /v1/boxes from":              http("/v1/boxes", map[string]any{"id": created, "from": src, "credentials": []string{}}),
			"POST /v1/boxes/{id}/fork":         http("/v1/boxes/"+src+"/fork", map[string]any{"name": forked, "credentials": []string{}}),
			"POST /v1/snapshots/{sid}/fork":    http("/v1/snapshots/"+src+"@0/fork", map[string]any{"credentials": []string{}}),
			"POST /v1/snapshots/{sid}/restore": http("/v1/snapshots/"+src+"@0/restore", map[string]any{"name": restored}),
			"POST /v1/run from":                http("/v1/run", map[string]any{"from": src, "command": "true", "keep": true, "credentials": []string{}}),
			// hutch new --from and hutch run --from.
			"box.fork": func() (string, error) {
				n := name()
				_, err := e.s.boxFork(t.Context(), mustJSON(api.ForkParams{Source: src, ID: n}), nil)
				return n, err
			},
			// hutch fork.
			"box.fork_now": func() (string, error) {
				n := name()
				_, err := e.s.boxForkNow(t.Context(), mustJSON(api.ForkParams{Source: src, ID: n}), nil)
				return n, err
			},
			"hutch_create_box from": func() (string, error) {
				n := name()
				_, err := admin.CreateBox(t.Context(), mcpserver.CreateBoxRequest{ID: n, From: src})
				return n, err
			},
			"hutch_fork_box": func() (string, error) {
				b, err := admin.ForkBox(t.Context(), mcpserver.ForkBoxRequest{Box: src, Name: name()})
				return b.ID, err
			},
		}
		for _, way := range slices.Sorted(maps.Keys(ways)) {
			got, err := ways[way]()
			if err != nil {
				t.Errorf("%s of %s: %v", way, src, err)
				continue
			}
			if want := e.policy(src); e.policy(got) != want {
				t.Errorf("%s of %s: %s, want %s", way, src, e.policy(got), want)
			}
		}
	}
}

// A copy asked for another policy gets it, looser only for admin, and is never
// by default looser than its environment is now.
func TestCopyNetworkRules(t *testing.T) {
	e := newCopyEnv(t)
	open := e.environment(t, "open", "", false)
	denies := e.environment(t, "denies", "network.egress = \"deny\"\n", false)
	isolated := e.environment(t, "isolated", "", true)
	e.source(t, "denied", open, keys.EgressDeny)
	e.source(t, "listed", "", keys.EgressAllowlist, "npmjs.org", "go.dev")
	e.source(t, "opened", "", keys.EgressOpen)
	e.source(t, "stale", denies, keys.EgressOpen)
	e.source(t, "unlocked", isolated, keys.EgressOpen)
	writer, admin := e.writer.Secret, e.admin.Secret
	for i, tc := range []struct {
		secret, source string
		body           map[string]any
		code           int
		egress         keys.EgressMode
		domains        []string
	}{
		{writer, "denied", map[string]any{"egress": "open"}, 403, "", nil},
		{writer, "denied", map[string]any{"egress": "allowlist", "domains": []string{"go.dev"}}, 403, "", nil},
		{admin, "denied", map[string]any{"egress": "open"}, 201, keys.EgressOpen, nil},
		{writer, "denied", map[string]any{"domains": []string{"go.dev"}}, 400, "", nil},
		{writer, "listed", map[string]any{"domains": []string{"registry.npmjs.org"}}, 201, keys.EgressAllowlist, []string{"registry.npmjs.org"}},
		{writer, "listed", map[string]any{"domains": []string{"evilgo.dev"}}, 403, "", nil},
		{admin, "listed", map[string]any{"domains": []string{"evilgo.dev"}}, 201, keys.EgressAllowlist, []string{"evilgo.dev"}},
		{writer, "listed", map[string]any{"egress": "allowlist"}, 201, keys.EgressAllowlist, []string{"npmjs.org", "go.dev"}},
		{writer, "listed", map[string]any{"egress": "deny"}, 201, keys.EgressDeny, nil},
		{writer, "opened", map[string]any{"egress": "deny"}, 201, keys.EgressDeny, nil},
		{writer, "stale", nil, 201, keys.EgressDeny, nil},
		{writer, "stale", map[string]any{"egress": "open"}, 403, "", nil},
		{admin, "stale", map[string]any{"egress": "open"}, 201, keys.EgressOpen, nil},
		{admin, "unlocked", nil, 201, keys.EgressDeny, nil},
		{admin, "unlocked", map[string]any{"egress": "open"}, 201, keys.EgressOpen, nil},
		{writer, "unlocked", map[string]any{"egress": "open"}, 403, "", nil},
	} {
		body := map[string]any{"name": fmt.Sprintf("r%d", i), "credentials": []string{}}
		maps.Copy(body, tc.body)
		code, got := e.post(t, tc.secret, "/v1/boxes/"+tc.source+"/fork", body)
		if code != tc.code {
			t.Errorf("%d: %s %v = %d %s, want %d", i, tc.source, tc.body, code, got, tc.code)
			continue
		}
		if code != 201 {
			if _, err := e.s.store.box(body["name"].(string)); err == nil {
				t.Errorf("%d: a refused copy of %s was made", i, tc.source)
			}
			continue
		}
		egress, domains, _ := e.s.store.boxNetwork(got)
		if egress != tc.egress || !slices.Equal(domains, tc.domains) {
			t.Errorf("%d: %s %v: %s %v, want %s %v", i, tc.source, tc.body, egress, domains, tc.egress, tc.domains)
		}
	}
}

// A copy that can't be recorded fails and leaves no box; a box with no record
// and a template version aren't copied.
func TestCopyRefused(t *testing.T) {
	e := newCopyEnv(t)
	env := e.environment(t, "app", "", false)
	e.source(t, "src", "", keys.EgressDeny)
	githubBox(t, e.s, "app-v1", env, api.BoxAsleep)
	if err := e.s.store.setBoxCredentials("app-v1", []string{}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.putMeta("app-v1", boxMeta{environment: env, kind: api.BoxVersion}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.putBox(api.Box{ID: "bare", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.setBoxCredentials("bare", []string{}); err != nil {
		t.Fatal(err)
	}
	fork := func(src, want string) {
		t.Helper()
		id := "copy-of-" + src
		_, err := e.s.boxFork(t.Context(), mustJSON(api.ForkParams{Source: src, ID: id}), nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("fork of %s: %v, want %q", src, err, want)
		}
		if _, err := e.s.store.box(id); err == nil {
			t.Errorf("a failed fork of %s left %s", src, id)
		}
	}
	fork("app-v1", "is a template")
	fork("bare", "no recorded network policy")
	if _, err := e.s.store.db.Exec(`CREATE TRIGGER no_network BEFORE INSERT ON box_network BEGIN SELECT RAISE(ABORT, 'database full'); END`); err != nil {
		t.Fatal(err)
	}
	fork("src", "database full")
}

// Every place the server has a worker make a box. Each records the box's policy
// by going through callForBox, and a copy of a box gets its policy from
// forkBox. A new way of making a box fails here until it's listed, with a case
// above if it copies one.
func TestEveryWayOfMakingABoxIsKnown(t *testing.T) {
	want := []string{
		"api.go:bootBox BoxBoot", // from an image
		"api.go:forkBox BoxFork", // copy of a box outside an environment
		"defaulttemplate.go:buildDefaultTemplate BoxBoot",
		"defaulttemplate.go:forkDefault BoxFork", // from the default template
		"templates.go:bootTemplateBuild BoxBoot",
		"templates.go:forkEnvironment BoxFork",    // from a template version
		"templates.go:forkEnvironmentBox BoxFork", // copy of an environment box; forkBox's
		"templates.go:templateBox BoxFork",
		"templates.go:tryRefreshVersion BoxFork",
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				var called string
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					called = sel.Sel.Name
				}
				if called != "callForBox" && called != "Call" {
					return true
				}
				for _, a := range call.Args {
					if sel, ok := a.(*ast.SelectorExpr); ok && (sel.Sel.Name == "BoxBoot" || sel.Sel.Name == "BoxFork") {
						site := name + ":" + fn.Name.Name + " " + sel.Sel.Name
						if called == "Call" {
							site += " without callForBox"
						}
						if !slices.Contains(got, site) {
							got = append(got, site)
						}
					}
				}
				return true
			})
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("ways of making a box:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
