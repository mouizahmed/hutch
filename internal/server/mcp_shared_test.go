package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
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

func TestSharedMCPProjectScopeAndDuplicates(t *testing.T) {
	s := newTestSharedMCPServer(t)
	ctx := t.Context()

	if _, err := s.mcpSharedPut(ctx, api.MCPPutParams{Name: "global", URL: "https://global.example/mcp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.mcpSharedPut(ctx, api.MCPPutParams{Name: "scoped", URL: "https://scoped.example/mcp", Project: "proj-a"}); err != nil {
		t.Fatal(err)
	}

	listA, err := s.mcpSharedList("default", "proj-a")
	if err != nil || len(listA.Servers) != 2 {
		t.Fatalf("proj-a list = %+v, err=%v", listA, err)
	}
	listB, err := s.mcpSharedList("default", "proj-b")
	if err != nil || len(listB.Servers) != 1 || listB.Servers[0].Name != "global" {
		t.Fatalf("proj-b list = %+v, err=%v", listB, err)
	}

	_, namesA, _ := s.sharedMCPFiles("default", "proj-a", agents.Builtin())
	_, namesB, _ := s.sharedMCPFiles("default", "proj-b", agents.Builtin())
	if !namesA["global"] || !namesA["scoped"] {
		t.Fatalf("proj-a files names = %v", namesA)
	}
	if !namesB["global"] || namesB["scoped"] {
		t.Fatalf("proj-b files names = %v", namesB)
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
