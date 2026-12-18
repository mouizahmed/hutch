package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

// TestHTTPUserLayerEditor edits the user layer the way the web console does,
// and checks that MCP and gateway secrets are split out like hutch user sync
// splits them, kept across edits that don't mention them, and never returned.
func TestHTTPUserLayerEditor(t *testing.T) {
	s := newTestServer(t)
	token := func(scopes ...string) string {
		raw, _ := json.Marshal(api.TokenCreateParams{Name: strings.Join(scopes, "-"), Scopes: scopes})
		res, err := s.tokenCreate(t.Context(), raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.(api.TokenCreateResult).Secret
	}
	admin, reader := token("admin"), token("boxes:read")
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	var seen strings.Builder
	do := func(secret, method, path string, body any) (int, string) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = strings.NewReader(string(b))
		}
		req, _ := http.NewRequestWithContext(t.Context(), method, ts.URL+path, rd)
		req.Header.Set("Authorization", "Bearer "+secret)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		seen.Write(b)
		return r.StatusCode, string(b)
	}
	var view userView
	get := func() {
		t.Helper()
		code, b := do(admin, "GET", "/v1/user", nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/user = %d %s", code, b)
		}
		view = userView{}
		json.Unmarshal([]byte(b), &view)
	}
	ok := func(method, path string, body any) {
		t.Helper()
		if code, b := do(admin, method, path, body); code != http.StatusOK {
			t.Fatalf("%s %s = %d %s", method, path, code, b)
		}
		get()
	}
	claude := func() userAdapterView {
		const name = "claude"
		for _, a := range view.Adapters {
			if a.Name == name {
				return a
			}
		}
		t.Fatal("no claude adapter")
		return userAdapterView{}
	}
	get()
	if got := claude().MCP.Fields.Type; got != "type" {
		t.Fatalf("MCP type field = %q, want type", got)
	}
	server := func(name string) *mcpServerView {
		for _, sv := range claude().MCP.Servers {
			if sv.Name == name {
				return &sv
			}
		}
		return nil
	}
	file := func(p string) map[string]any {
		t.Helper()
		code, b := do(admin, "GET", "/v1/user/file?adapter=claude&path="+url.QueryEscape(p), nil)
		if code != http.StatusOK {
			t.Fatalf("GET file %s = %d %s", p, code, b)
		}
		var m map[string]any
		json.Unmarshal([]byte(b), &m)
		return m
	}

	if code, _ := do(reader, "GET", "/v1/user", nil); code != http.StatusForbidden {
		t.Fatalf("non-admin GET = %d", code)
	}
	get()
	if view.Version != 0 || claude().MCP == nil || claude().MCP.File != "~/.claude.json" {
		t.Fatalf("empty layer view = %+v", view)
	}

	// Plain files: edit, create under a synced directory, refuse anything else.
	ok("PUT", "/v1/user/file", map[string]any{"base_version": 0, "adapter": "claude", "path": "~/.claude/CLAUDE.md", "content": "Be brief.\n"})
	if code, _ := do(admin, "PUT", "/v1/user/file", map[string]any{"base_version": 0, "adapter": "claude", "path": "~/.claude/CLAUDE.md", "content": "stale"}); code != http.StatusConflict {
		t.Fatalf("stale write = %d, want 409", code)
	}
	for _, p := range []string{"~/.ssh/id_rsa", "~/.claude/skills/../../.ssh/x", "~/.claude/skills/", "/etc/passwd", "~/.claude/settingsX.json"} {
		if code, b := do(admin, "PUT", "/v1/user/file", map[string]any{"base_version": view.Version, "adapter": "claude", "path": p, "content": "x"}); code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d %s, want 400", p, code, b)
		}
	}
	if code, b := do(admin, "PUT", "/v1/user/file", map[string]any{"base_version": view.Version, "adapter": "claude", "path": "~/.claude/settings.json", "content": "{not json"}); code != http.StatusBadRequest {
		t.Errorf("bad JSON = %d %s, want 400", code, b)
	}
	ok("PUT", "/v1/user/file", map[string]any{"base_version": view.Version, "adapter": "claude", "path": "~/.claude/skills/review/SKILL.md", "content": "# Review\n"})
	if len(claude().Files) != 2 || file("~/.claude/CLAUDE.md")["content"] != "Be brief.\n" {
		t.Fatalf("files = %+v", claude().Files)
	}

	// MCP: secrets go to hutchd, the layer and every response keep only the rest.
	const mcpSecret = "Bearer lin_api_realsecret1234567890"
	ok("PUT", "/v1/user/mcp", map[string]any{"base_version": view.Version, "adapter": "claude", "name": "linear",
		"server": map[string]any{"type": "http", "url": "https://mcp.linear.app/mcp", "headers": map[string]any{"Authorization": mcpSecret}}})
	sv := server("linear")
	if sv == nil || sv.Config["url"] != "https://mcp.linear.app/mcp" || sv.Config["headers"] != nil || strings.Join(sv.Sealed, ",") != "headers" {
		t.Fatalf("linear = %+v", sv)
	}
	l, _, _ := s.userLayer()
	raw, _ := json.Marshal(l)
	if strings.Contains(string(raw), "realsecret") {
		t.Fatal("the MCP secret is in the user layer that boxes get")
	}
	mcpSec, _, _ := s.layerSecrets()
	if len(mcpSec["claude"]) != 1 || !strings.Contains(string(mcpSec["claude"][0].Data), "realsecret") {
		t.Fatalf("the MCP secret wasn't sealed: %+v", mcpSec["claude"])
	}
	// An edit without the secret keeps it; a raw edit of the file does too.
	ok("PUT", "/v1/user/mcp", map[string]any{"base_version": view.Version, "adapter": "claude", "name": "linear",
		"server": map[string]any{"type": "http", "url": "https://mcp.linear.app/v2"}})
	if sv := server("linear"); sv == nil || sv.Config["url"] != "https://mcp.linear.app/v2" || strings.Join(sv.Sealed, ",") != "headers" {
		t.Fatalf("linear after edit = %+v", sv)
	}
	content := file("~/.claude.json")["content"].(string)
	if strings.Contains(content, "realsecret") || !strings.Contains(content, "linear") {
		t.Fatalf("~/.claude.json = %s", content)
	}
	ok("PUT", "/v1/user/file", map[string]any{"base_version": view.Version, "adapter": "claude", "path": "~/.claude.json",
		"content": `{"mcpServers":{"linear":{"type":"http","url":"https://mcp.linear.app/v2"},"fs":{"command":"mcp-fs","env":{"FS_TOKEN":"fs_realsecret_0987654321"}}},"oauthAccount":{"x":1}}`})
	if sv := server("linear"); sv == nil || strings.Join(sv.Sealed, ",") != "headers" {
		t.Fatalf("linear after raw edit = %+v", sv)
	}
	if sv := server("fs"); sv == nil || sv.Config["env"] != nil || strings.Join(sv.Sealed, ",") != "env" {
		t.Fatalf("fs after raw edit = %+v", sv)
	}
	if strings.Contains(file("~/.claude.json")["content"].(string), "oauthAccount") {
		t.Fatal("keys outside the synced ones were stored")
	}
	ok("DELETE", "/v1/user/mcp?adapter=claude&name=linear&base_version="+strconv.FormatInt(view.Version, 10), nil)
	if server("linear") != nil || server("fs") == nil {
		t.Fatalf("servers after delete = %+v", claude().MCP.Servers)
	}
	mcpSec, _, _ = s.layerSecrets()
	if b := string(mcpSec["claude"][0].Data); strings.Contains(b, "lin_api") || !strings.Contains(b, "fs_realsecret") {
		t.Fatalf("sealed MCP after delete: %s", b)
	}
	if code, _ := do(admin, "PUT", "/v1/user/mcp", map[string]any{"base_version": view.Version, "adapter": "claude", "name": "bad name!", "server": map[string]any{}}); code != http.StatusBadRequest {
		t.Fatalf("bad server name = %d", code)
	}

	// Gateway: a secret-looking gateway field is sealed and kept across edits.
	ok("PUT", "/v1/user/file", map[string]any{"base_version": view.Version, "adapter": "claude", "path": "~/.claude/settings.json",
		"content": `{"env":{"ANTHROPIC_BASE_URL":"https://gw.example.com","ANTHROPIC_AUTH_TOKEN":"sk-gw-realsecret-1234567890abcdef"}}`})
	settings := file("~/.claude/settings.json")
	if strings.Contains(settings["content"].(string), "realsecret") || !strings.Contains(settings["content"].(string), "gw.example.com") {
		t.Fatalf("settings.json = %v", settings)
	}
	if sealed, _ := settings["sealed"].([]any); len(sealed) != 1 || sealed[0] != "env.ANTHROPIC_AUTH_TOKEN" {
		t.Fatalf("settings sealed = %v", settings["sealed"])
	}
	ok("PUT", "/v1/user/file", map[string]any{"base_version": view.Version, "adapter": "claude", "path": "~/.claude/settings.json",
		"content": `{"env":{"ANTHROPIC_BASE_URL":"https://gw.example.com"},"model":"opus"}`})
	if sealed, _ := file("~/.claude/settings.json")["sealed"].([]any); len(sealed) != 1 {
		t.Fatalf("gateway secret dropped by an edit that didn't mention it")
	}

	// A short gateway token is sealed too, and a non-gateway env secret never
	// reaches boxes; the box gets a placeholder the proxy swaps at the gateway.
	ok("PUT", "/v1/user/file", map[string]any{"base_version": view.Version, "adapter": "claude", "path": "~/.claude/settings.json",
		"content": `{"env":{"ANTHROPIC_BASE_URL":"https://gw.example.com","ANTHROPIC_AUTH_TOKEN":"gw-tiny","AWS_BEARER_TOKEN_BEDROCK":"bedrock-real"}}`})
	boxed, err := s.boxFiles([]string{"default:claude"})
	if err != nil {
		t.Fatal(err)
	}
	var boxSettings string
	for _, f := range boxed {
		if f.Path == "~/.claude/settings.json" {
			boxSettings += string(f.Data)
		}
	}
	if strings.Contains(boxSettings, "gw-tiny") || strings.Contains(boxSettings, "bedrock-real") || !strings.Contains(boxSettings, "gw-hutch") {
		t.Fatalf("box settings.json = %s", boxSettings)
	}
	tbl, err := s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	swapped := false
	for _, l := range tbl.Logins {
		for _, sec := range l.Secrets {
			if l.Name == "claude/gateway" && sec.Real == "gw-tiny" && l.ForTarget("gw.example.com", "443") && !l.ForTarget("api.anthropic.com", "443") {
				swapped = strings.Contains(boxSettings, sec.Placeholders[0])
			}
		}
	}
	if !swapped {
		t.Fatalf("no gateway login swaps the box's placeholder: %+v", tbl.Logins)
	}

	// Identity, and removing a file.
	if code, _ := do(admin, "PUT", "/v1/user/identity", map[string]any{"base_version": view.Version, "git_name": "A\nB"}); code != http.StatusBadRequest {
		t.Fatalf("multi-line git name = %d", code)
	}
	ok("PUT", "/v1/user/identity", map[string]any{"base_version": view.Version, "git_name": "Ada", "git_email": "ada@example.com", "user_setup": "echo hi\n"})
	if view.GitName != "Ada" || view.UserSetup != "echo hi\n" || server("fs") == nil {
		t.Fatalf("identity = %+v", view)
	}
	ok("DELETE", "/v1/user/file?adapter=claude&path="+url.QueryEscape("~/.claude/skills/review/SKILL.md")+"&base_version="+strconv.FormatInt(view.Version, 10), nil)
	if len(claude().Files) != 3 {
		t.Fatalf("files after delete = %+v", claude().Files)
	}
	for _, secret := range []string{"realsecret", "lin_api"} {
		if strings.Contains(seen.String(), secret) {
			t.Fatalf("a response leaked %q", secret)
		}
	}
}
