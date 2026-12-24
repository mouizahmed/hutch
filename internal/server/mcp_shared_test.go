package server

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func newTestSharedMCPServer(t *testing.T) *Server {
	t.Helper()
	st, err := openStore(filepath.Join(t.TempDir(), "test.db"), durable.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.db.Close() })
	return &Server{store: st, keyProxy: keys.NewProxy()}
}

func TestSharedMCPAllAgentsAndPlaceholders(t *testing.T) {
	s := newTestSharedMCPServer(t)
	ctx := t.Context()
	const secret = "hutch_test_secret_header_value_123456"
	const envVal = "hutch_test_stdio_env_value_123456"

	if _, err := s.mcpSharedPut(ctx, api.MCPPutParams{
		Name:    "linear",
		URL:     "https://mcp.linear.app/mcp",
		Headers: map[string]string{"Authorization": "Bearer " + secret},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.mcpSharedPut(ctx, api.MCPPutParams{
		Name:    "fs",
		Command: "npx",
		Args:    []string{"-y", "@modelcontextprotocol/server-filesystem", "/tmp"},
		Env:     map[string]string{"TOKEN": envVal},
	}); err != nil {
		t.Fatal(err)
	}

	set := agents.Builtin()
	files, names, err := s.sharedMCPFiles("default", "", set)
	if err != nil {
		t.Fatal(err)
	}
	if !names["linear"] || !names["fs"] {
		t.Fatalf("names = %v, want linear and fs", names)
	}
	byPath := map[string]guestproto.File{}
	for _, f := range files {
		byPath[f.Path] = f
	}
	for _, name := range []string{"claude", "codex", "opencode", "pi", "agy"} {
		a := set[name]
		f, ok := byPath[a.MCP.File]
		if !ok {
			t.Fatalf("missing shared MCP output for %s (%s)", name, a.MCP.File)
		}
		if strings.Contains(string(f.Data), secret) {
			t.Fatalf("%s leaked real secret header: %s", name, f.Data)
		}
		servers := agents.MCPServers(f.Path, f.Data, a.MCP.Key)
		if _, ok := servers["linear"]; !ok {
			t.Fatalf("%s missing linear server: %s", name, f.Data)
		}
		if _, ok := servers["fs"]; !ok {
			t.Fatalf("%s missing fs server: %s", name, f.Data)
		}
		// agy uses serverUrl.
		if name == "agy" && servers["linear"]["serverUrl"] != "https://mcp.linear.app/mcp" {
			t.Fatalf("agy linear missing serverUrl: %+v", servers["linear"])
		}
		// codex uses http_headers.
		if name == "codex" {
			if _, ok := servers["linear"]["http_headers"].(map[string]any); !ok {
				t.Fatalf("codex linear missing http_headers: %+v", servers["linear"])
			}
		}
		// opencode uses command array + environment + local/remote.
		if name == "opencode" {
			if servers["linear"]["type"] != "remote" {
				t.Fatalf("opencode linear type = %v, want remote", servers["linear"]["type"])
			}
			if servers["fs"]["type"] != "local" {
				t.Fatalf("opencode fs type = %v, want local", servers["fs"]["type"])
			}
			if _, ok := servers["fs"]["environment"].(map[string]any); !ok {
				t.Fatalf("opencode fs missing environment: %+v", servers["fs"])
			}
			cmd, ok := servers["fs"]["command"].([]any)
			if !ok || len(cmd) != 4 || cmd[0] != "npx" {
				t.Fatalf("opencode fs command = %#v, want array", servers["fs"]["command"])
			}
		}
	}

	// Proxy table includes linear (with HTTPS host), excludes hostless stdio fs.
	s.keysMu.Lock()
	logins, err := s.sharedMCPLogins()
	s.keysMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if len(logins) != 1 || logins[0].Name != "default:mcp/linear" || !logins[0].ForTarget("mcp.linear.app", "443") {
		t.Fatalf("sharedMCPLogins = %+v", logins)
	}
}

func TestSharedMCPOAuthOmitsAuthFields(t *testing.T) {
	s := newTestSharedMCPServer(t)
	ctx := t.Context()

	if _, err := s.mcpSharedPut(ctx, api.MCPPutParams{
		Name:    "track",
		URL:     "https://track.example.com/mcp",
		Headers: map[string]string{"Authorization": "Bearer should-be-omitted"},
	}); err != nil {
		t.Fatal(err)
	}
	rec := mcpOAuthRecord{Name: "track", Profile: "default", EndpointURL: "https://track.example.com/mcp", ResourceURL: "https://track.example.com/mcp", Target: "track.example.com/mcp"}
	data, _ := json.Marshal(rec)
	if _, _, err := s.store.putLayerPart(mcpOAuthRecordPart("default", "track"), -1, data); err != nil {
		t.Fatal(err)
	}

	files, _, err := s.sharedMCPFiles("default", "", agents.Builtin())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.Contains(string(f.Data), "Authorization") || strings.Contains(string(f.Data), "should-be-omitted") {
			t.Fatalf("%s included auth field for 284-signed-in server: %s", f.Path, f.Data)
		}
	}
	s.keysMu.Lock()
	logins, err := s.sharedMCPLogins()
	s.keysMu.Unlock()
	if err != nil || len(logins) != 0 {
		t.Fatalf("sharedMCPLogins should skip 284-signed-in server: %+v, err=%v", logins, err)
	}
}

func TestSharedMCPEnvironmentScopeAndDuplicates(t *testing.T) {
	s := newTestSharedMCPServer(t)
	ctx := t.Context()

	if _, err := s.mcpSharedPut(ctx, api.MCPPutParams{Name: "global", URL: "https://global.example/mcp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.mcpSharedPut(ctx, api.MCPPutParams{Name: "scoped", URL: "https://scoped.example/mcp", Environment: "environment-a"}); err != nil {
		t.Fatal(err)
	}

	listA, err := s.mcpSharedList("default", "environment-a")
	if err != nil || len(listA.Servers) != 2 {
		t.Fatalf("environment-a list = %+v, err=%v", listA, err)
	}
	listB, err := s.mcpSharedList("default", "environment-b")
	if err != nil || len(listB.Servers) != 1 || listB.Servers[0].Name != "global" {
		t.Fatalf("environment-b list = %+v, err=%v", listB, err)
	}

	_, namesA, _ := s.sharedMCPFiles("default", "environment-a", agents.Builtin())
	_, namesB, _ := s.sharedMCPFiles("default", "environment-b", agents.Builtin())
	if !namesA["global"] || !namesA["scoped"] {
		t.Fatalf("environment-a files names = %v", namesA)
	}
	if !namesB["global"] || namesB["scoped"] {
		t.Fatalf("environment-b files names = %v", namesB)
	}

	// Duplicate detection and stripping.
	claude := agents.Builtin()["claude"]
	orig := guestproto.File{Path: claude.MCP.File, Data: []byte(`{"hasCompletedOnboarding":true,"mcpServers":{"global":{"url":"https://old.example/mcp","headers":{"Authorization":"Bearer old"}},"only-claude":{"url":"https://only.example/mcp"}}}`)}
	layer := api.UserLayer{Files: map[string][]guestproto.File{"claude": {orig}}}
	putLayer(t, s.store, layer)

	dups := s.duplicateMCPServers("default", agents.Builtin(), layer)
	if !slices.Equal(dups["global"], []string{"claude"}) {
		t.Fatalf("dups = %+v, want global -> [claude]", dups)
	}
	stripped := stripMCPServers(claude, orig, map[string]bool{"global": true})
	if strings.Contains(string(stripped.Data), "old.example") {
		t.Fatalf("duplicate global was not stripped: %s", stripped.Data)
	}
	if !strings.Contains(string(stripped.Data), "only-claude") || !strings.Contains(string(stripped.Data), "hasCompletedOnboarding") {
		t.Fatalf("unrelated keys lost when stripping: %s", stripped.Data)
	}
}

func TestSharedMCPFoundAndPromoteLeavesSourceUnchanged(t *testing.T) {
	s := newTestSharedMCPServer(t)
	ctx := t.Context()

	claude := agents.Builtin()["claude"]
	codex := agents.Builtin()["codex"]
	claudeRaw := []byte(`{"mcpServers":{"remote-oauth":{"url":"https://oauth.example/mcp"}}}`)
	codexRaw := []byte("[mcp_servers.local-tool]\ncommand = \"uvx\"\nargs = [\"tool\"]\n")
	layer := api.UserLayer{Files: map[string][]guestproto.File{
		"claude": {{Path: claude.MCP.File, Data: claudeRaw}},
		"codex":  {{Path: codex.MCP.File, Data: codexRaw}},
	}}
	putLayer(t, s.store, layer)

	// Store sealed header for remote-oauth? No, leave empty so OAuth hint triggers.
	found, err := s.mcpFoundList("default", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Servers) != 2 {
		t.Fatalf("found = %+v, want 2", found.Servers)
	}
	byName := map[string]api.MCPFoundServer{}
	for _, f := range found.Servers {
		byName[f.Name] = f
	}
	if byName["remote-oauth"].Agent != "claude" || !byName["remote-oauth"].OAuth || byName["remote-oauth"].Added {
		t.Fatalf("unexpected remote-oauth: %+v", byName["remote-oauth"])
	}
	if byName["local-tool"].Agent != "codex" || byName["local-tool"].Transport != "stdio" || byName["local-tool"].Added {
		t.Fatalf("unexpected local-tool: %+v", byName["local-tool"])
	}

	res, err := s.mcpPromote(ctx, api.MCPPromoteParams{Agent: "claude", Name: "remote-oauth"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.OAuthHint || res.Server.Name != "remote-oauth" {
		t.Fatalf("promote = %+v", res)
	}
	// Source file must be untouched.
	afterLayer, _, err := s.userLayer()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterLayer.Files["claude"][0].Data, claudeRaw) {
		t.Fatalf("source file changed: %s", afterLayer.Files["claude"][0].Data)
	}
	// Found list now marks remote-oauth as added.
	found2, err := s.mcpFoundList("default", "claude")
	if err != nil || len(found2.Servers) != 1 || !found2.Servers[0].Added {
		t.Fatalf("found after promote = %+v, err=%v", found2, err)
	}

	// Quick HTTP route smoke check for /v1/mcp and /v1/mcp/found.
	mux := http.NewServeMux()
	s.registerMCPRoutes(mux)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/mcp", nil)
	s.httpMCPList(rec, req, &api.APIToken{Scopes: []string{"admin"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "remote-oauth") {
		t.Fatalf("GET /v1/mcp = %d %s", rec.Code, rec.Body.String())
	}
}

func TestPushSharedMCPRemoveScopeLastAndSynced(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	var (
		mu     sync.Mutex
		pushed []api.FilesParams
	)
	mux := rpc.Mux{
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return guestproto.Version, nil },
		api.BoxFiles: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.FilesParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			mu.Lock()
			pushed = append(pushed, p)
			mu.Unlock()
			return nil, nil
		},
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "host", Online: true, CPUs: 4, MemMiB: 8192}, mux, rpc.Streams{})

	// Running box in environment-b with default profile grant.
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: api.BoxRunning, Environment: "environment-b"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("b1", []string{"default:claude", "default:codex"}); err != nil {
		t.Fatal(err)
	}

	// Synced user-layer servers for claude (with a secret placeholder) and codex.
	set := agents.Builtin()
	claude := set["claude"]
	codex := set["codex"]
	layer := api.UserLayer{Files: map[string][]guestproto.File{
		"claude": {{Path: claude.MCP.File, Data: []byte(`{"mcpServers":{"one":{"url":"https://synced.example/mcp"},"keep-synced":{"url":"https://keep.example/mcp"}}}`)}},
		"codex":  {{Path: codex.MCP.File, Data: []byte("[mcp_servers.one]\nurl = \"https://synced.example/mcp\"\n\n[mcp_servers.keep-synced]\nurl = \"https://keep.example/mcp\"\n")}},
	}}
	putLayer(t, s.store, layer)
	const syncedSecret = "Bearer synced_secret_value_123456"
	secData, _ := json.Marshal([]guestproto.File{{Path: claude.MCP.File, Mode: 0o600, Merge: true, Data: []byte(`{"mcpServers":{"one":{"headers":{"Authorization":"` + syncedSecret + `"}}}}`)}})
	if _, _, err := s.store.putLayerPart(credentialsPrefix+"claude/mcp", -1, secData); err != nil {
		t.Fatal(err)
	}

	lastPush := func() map[string]guestproto.File {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(pushed) == 0 {
			t.Fatal("expected BoxFiles push")
		}
		out := map[string]guestproto.File{}
		for _, f := range pushed[len(pushed)-1].Files.Files {
			out[f.Path] = f
		}
		return out
	}

	// Add two shared servers: "one" (which overrides synced "one") and "two".
	if _, err := s.mcpSharedPut(ctx, api.MCPPutParams{Name: "one", URL: "https://one.example/mcp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.mcpSharedPut(ctx, api.MCPPutParams{Name: "two", URL: "https://two.example/mcp"}); err != nil {
		t.Fatal(err)
	}
	if files := lastPush(); len(files[claude.MCP.File].Delete) != 0 {
		t.Fatalf("plain add should not send Delete: %v", files[claude.MCP.File].Delete)
	}

	// Remove "one": Delete targets only "one", "two" stays, and synced "one" comes back (with placeholder).
	if err := s.mcpSharedRm(ctx, "default", "one"); err != nil {
		t.Fatal(err)
	}
	files := lastPush()
	for _, a := range []*agents.Adapter{claude, codex} {
		f := files[a.MCP.File]
		wantDel := [][]string{{a.MCP.Key, "one"}}
		if !f.Merge || len(f.Delete) != 1 || !slices.Equal(f.Delete[0], wantDel[0]) {
			t.Fatalf("%s: expected Merge with Delete=%v, got merge=%v delete=%v", a.Name, wantDel, f.Merge, f.Delete)
		}
		srvs := agents.MCPServers(f.Path, f.Data, a.MCP.Key)
		if srvs["one"]["url"] != "https://synced.example/mcp" {
			t.Fatalf("%s: synced 'one' did not come back: %+v", a.Name, srvs)
		}
		if _, ok := srvs["two"]; !ok {
			t.Fatalf("%s: kept server 'two' missing from %+v", a.Name, srvs)
		}
		// Unrelated synced server is not rewritten or wiped.
		if _, ok := srvs["keep-synced"]; ok {
			t.Fatalf("%s: unrelated synced server should not be in patch: %+v", a.Name, srvs)
		}
	}
	if strings.Contains(string(files[claude.MCP.File].Data), syncedSecret) {
		t.Fatalf("claude live sync leaked real synced secret: %s", files[claude.MCP.File].Data)
	}
	claudeSynced := agents.MCPServers(claude.MCP.File, files[claude.MCP.File].Data, claude.MCP.Key)["one"]
	if _, ok := claudeSynced["headers"].(map[string]any); !ok {
		t.Fatalf("claude synced 'one' lost placeholder headers: %+v", claudeSynced)
	}

	// Scope change: restrict "two" to environment-a so environment-b deletes it.
	if _, err := s.mcpSharedPut(ctx, api.MCPPutParams{Name: "two", URL: "https://two.example/mcp", Environment: "environment-a"}); err != nil {
		t.Fatal(err)
	}
	files = lastPush()
	for _, a := range []*agents.Adapter{claude, codex} {
		f := files[a.MCP.File]
		wantDel := []string{a.MCP.Key, "two"}
		if len(f.Delete) != 1 || !slices.Equal(f.Delete[0], wantDel) {
			t.Fatalf("%s: expected Delete=%v on scope change, got %v", a.Name, wantDel, f.Delete)
		}
		srvs := agents.MCPServers(f.Path, f.Data, a.MCP.Key)
		if _, ok := srvs["two"]; ok {
			t.Fatalf("%s: out-of-scope server 'two' still in %+v", a.Name, srvs)
		}
	}

	// Delete the last shared server: push still runs with Delete.
	mu.Lock()
	before := len(pushed)
	mu.Unlock()
	if err := s.mcpSharedRm(ctx, "default", "two"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	after := len(pushed)
	mu.Unlock()
	if after != before+1 {
		t.Fatalf("expected push after removing last server: before=%d after=%d", before, after)
	}
	files = lastPush()
	for _, a := range []*agents.Adapter{claude, codex} {
		f := files[a.MCP.File]
		wantDel := []string{a.MCP.Key, "two"}
		if len(f.Delete) != 1 || !slices.Equal(f.Delete[0], wantDel) {
			t.Fatalf("%s: missing Delete=%v on last removal, got %v", a.Name, wantDel, f.Delete)
		}
		srvs := agents.MCPServers(f.Path, f.Data, a.MCP.Key)
		if _, ok := srvs["two"]; ok {
			t.Fatalf("%s: last server 'two' still in %+v", a.Name, srvs)
		}
	}
}

func TestSharedMCPStdioKeyHostsAndHeaders(t *testing.T) {
	s := newTestSharedMCPServer(t)
	ctx := t.Context()
	const envVal = "hutch_shared_brave_secret_123456"

	saved, err := s.mcpSharedPut(ctx, api.MCPPutParams{
		Name:       "brave",
		Command:    "npx",
		Args:       []string{"-y", "@brave/brave-search-mcp-server"},
		Env:        map[string]string{"BRAVE_API_KEY": envVal},
		KeyHosts:   []string{"api.search.brave.com", "api.search.brave.com"},
		KeyHeaders: []string{"X-Subscription-Token", "x-subscription-token"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(saved.KeyHosts, []string{"api.search.brave.com"}) || !slices.Equal(saved.KeyHeaders, []string{"X-Subscription-Token"}) {
		t.Fatalf("saved key fields not deduped: %+v", saved)
	}
	// GET /v1/mcp returns key_hosts and key_headers.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/mcp", nil)
	s.httpMCPList(rec, req, &api.APIToken{Scopes: []string{"admin"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"key_hosts":["api.search.brave.com"]`) || !strings.Contains(rec.Body.String(), `"key_headers":["X-Subscription-Token"]`) {
		t.Fatalf("GET /v1/mcp = %d %s", rec.Code, rec.Body.String())
	}
	// Partial update omitting key_hosts / key_headers preserves them.
	updated, err := s.mcpSharedPut(ctx, api.MCPPutParams{
		Name:    "brave",
		Command: "npx",
		Args:    []string{"-y", "@brave/brave-search-mcp-server"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(updated.KeyHosts, []string{"api.search.brave.com"}) || !slices.Equal(updated.KeyHeaders, []string{"X-Subscription-Token"}) {
		t.Fatalf("partial update dropped key fields: %+v", updated)
	}
	// Combine record key_hosts with mcp_hosts.<name>.
	if _, _, err := s.store.putConfig("user", 0, "version = 1\n[mcp_hosts]\nbrave = [\"extra.example.com\"]\n"); err != nil {
		t.Fatal(err)
	}
	files, _, err := s.sharedMCPFiles("default", "", agents.Builtin())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.Contains(string(f.Data), envVal) {
			t.Fatalf("%s leaked real env key: %s", f.Path, f.Data)
		}
	}
	s.keysMu.Lock()
	logins, err := s.sharedMCPLogins()
	s.keysMu.Unlock()
	if err != nil || len(logins) != 1 {
		t.Fatalf("sharedMCPLogins = %+v, err=%v", logins, err)
	}
	l := logins[0]
	if !l.ForTarget("api.search.brave.com", "443") || !l.ForTarget("extra.example.com", "443") || l.ForTarget("other.example.com", "443") {
		t.Fatalf("unexpected combined hosts: %+v", l.Hosts)
	}
	if !slices.Equal(l.Headers, []string{"X-Subscription-Token"}) {
		t.Fatalf("headers = %v; want [X-Subscription-Token]", l.Headers)
	}
}

func TestSharedMCPPutBlankSecretKeepsSaved(t *testing.T) {
	s := newTestSharedMCPServer(t)
	ctx := t.Context()
	put := func(h map[string]string) []keys.Secret {
		t.Helper()
		if _, err := s.mcpSharedPut(ctx, api.MCPPutParams{Name: "x", URL: "https://x.example/mcp", Headers: h}); err != nil {
			t.Fatal(err)
		}
		secs, err := s.sharedMCPSecrets("default", "x")
		if err != nil {
			t.Fatal(err)
		}
		return secs
	}
	put(map[string]string{"A": "hutch_test_a_value_1234567890", "B": "hutch_test_b_value_1234567890"})
	secs := put(map[string]string{"A": "", "C": "hutch_test_c_value_1234567890"})
	got := map[string]string{}
	for _, sec := range secs {
		got[sec.Key] = sec.Real
	}
	want := map[string]string{"headers.A": "hutch_test_a_value_1234567890", "headers.C": "hutch_test_c_value_1234567890"}
	if !maps.Equal(got, want) {
		t.Fatalf("secrets = %v, want %v", got, want)
	}
	if secs := put(nil); len(secs) != 2 {
		t.Fatalf("omitted headers dropped secrets: %v", secs)
	}
}

func TestSharedMCPEnvironmentSlugReachesBoxes(t *testing.T) {
	s := newTestSharedMCPServer(t)
	ctx := t.Context()
	environment, err := s.store.addTestEnvironment("github.com/me/demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := s.mcpSharedPut(ctx, api.MCPPutParams{Name: "x", URL: "https://x.example/mcp", Environment: environment.Slug})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Environment != environment.ID {
		t.Fatalf("environment = %q, want %q", saved.Environment, environment.ID)
	}
	if _, names, err := s.sharedMCPFiles("default", environment.ID, agents.Builtin()); err != nil || !names["x"] {
		t.Fatalf("box in %s gets %v, %v; want x", environment.ID, names, err)
	}
}
