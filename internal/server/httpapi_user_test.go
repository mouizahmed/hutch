package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

// TestHTTPUserLayerReadOnly checks the read-only /v1/user and /v1/user/file
// endpoints: sealed MCP and gateway values never leave hutchd, binary files
// are rejected by /v1/user/file, non-admin callers get 403, and the removed
// browser-editor write routes are not served.
func TestHTTPUserLayerReadOnly(t *testing.T) {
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
	get := func() userView {
		t.Helper()
		code, b := do(admin, "GET", "/v1/user", nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/user = %d %s", code, b)
		}
		var view userView
		if err := json.Unmarshal([]byte(b), &view); err != nil {
			t.Fatal(err)
		}
		return view
	}
	claude := func(view userView) userAdapterView {
		for _, a := range view.Adapters {
			if a.Name == "claude" {
				return a
			}
		}
		t.Fatal("no claude adapter")
		return userAdapterView{}
	}

	if code, _ := do(reader, "GET", "/v1/user", nil); code != http.StatusForbidden {
		t.Fatalf("non-admin GET = %d, want 403", code)
	}
	empty := get()
	if empty.Version != 0 || claude(empty).MCP == nil || claude(empty).MCP.File != "~/.claude.json" {
		t.Fatalf("empty layer view = %+v", empty)
	}
	if got := claude(empty).MCP.Fields.Type; got != "type" {
		t.Fatalf("MCP type field = %q, want type", got)
	}

	// Seed the user layer as hutch user sync does via putUserLayer.
	const mcpSecret = "Bearer lin_api_realsecret1234567890"
	const gwSecret = "sk-gw-realsecret-1234567890abcdef"
	_, err := s.putUserLayer(t.Context(), api.UserPutConfigParams{
		BaseVersion: 0,
		Layer: api.UserLayer{
			GitName:   "Ada",
			GitEmail:  "ada@example.com",
			UserSetup: "echo hi\n",
			Files: map[string][]guestproto.File{
				"claude": {
					{Path: "~/.claude/CLAUDE.md", Mode: 0o644, Data: []byte("Be brief.\n")},
					{Path: "~/.claude/skills/review/bin.dat", Mode: 0o644, Data: []byte{0xff, 0xfe, 0x00}},
					{Path: "~/.claude.json", Mode: 0o644, Merge: true, Data: []byte(`{"mcpServers":{"linear":{"type":"http","url":"https://mcp.linear.app/mcp"}}}`)},
					{Path: "~/.claude/settings.json", Mode: 0o644, Data: []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://gw.example.com"}}`)},
				},
			},
		},
		Secrets: map[string][]guestproto.File{
			"claude": {
				{Path: "~/.claude.json", Mode: 0o600, Merge: true, Data: []byte(`{"mcpServers":{"linear":{"headers":{"Authorization":"` + mcpSecret + `"}}}}`)},
			},
		},
		GatewaySecrets: map[string][]guestproto.File{
			"claude": {
				{Path: "~/.claude/settings.json", Mode: 0o600, Data: []byte(`{"env":{"ANTHROPIC_AUTH_TOKEN":"` + gwSecret + `"}}`)},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	view := get()
	if view.Version != 1 || view.GitName != "Ada" || view.GitEmail != "ada@example.com" || view.UserSetup != "echo hi\n" {
		t.Fatalf("populated view = %+v", view)
	}
	c := claude(view)
	if len(c.Files) != 4 {
		t.Fatalf("files = %+v", c.Files)
	}
	if len(c.MCP.Servers) != 1 || c.MCP.Servers[0].Name != "linear" || strings.Join(c.MCP.Servers[0].Sealed, ",") != "headers" {
		t.Fatalf("MCP servers = %+v", c.MCP.Servers)
	}

	// Read plain, MCP, and gateway files; reject binary, missing, and unknown adapter.
	getFile := func(adapter, p string) (int, map[string]any) {
		t.Helper()
		code, b := do(admin, "GET", "/v1/user/file?adapter="+url.QueryEscape(adapter)+"&path="+url.QueryEscape(p), nil)
		var m map[string]any
		_ = json.Unmarshal([]byte(b), &m)
		return code, m
	}
	if code, f := getFile("claude", "~/.claude/CLAUDE.md"); code != http.StatusOK || f["content"] != "Be brief.\n" || f["kind"] != "file" {
		t.Fatalf("CLAUDE.md = %d %v", code, f)
	}
	if code, f := getFile("claude", "~/.claude/settings.json"); code != http.StatusOK || f["kind"] != "gateway" {
		t.Fatalf("settings.json = %d %v", code, f)
	} else if sealed, _ := f["sealed"].([]any); len(sealed) != 1 || sealed[0] != "env.ANTHROPIC_AUTH_TOKEN" {
		t.Fatalf("settings.json sealed = %v", f["sealed"])
	}
	if code, _ := getFile("claude", "~/.claude/skills/review/bin.dat"); code != http.StatusUnsupportedMediaType {
		t.Fatalf("binary file = %d, want 415", code)
	}
	if code, _ := getFile("claude", "~/.claude/missing.md"); code != http.StatusNotFound {
		t.Fatalf("missing file = %d, want 404", code)
	}
	if code, _ := getFile("nope", "~/.claude/CLAUDE.md"); code != http.StatusBadRequest {
		t.Fatalf("unknown adapter = %d, want 400", code)
	}

	// Removed write routes are not served.
	for _, tc := range []struct {
		method, path string
	}{
		{"PUT", "/v1/user/file"},
		{"DELETE", "/v1/user/file"},
		{"PUT", "/v1/user/mcp"},
		{"DELETE", "/v1/user/mcp"},
		{"PUT", "/v1/user/identity"},
	} {
		if code, _ := do(admin, tc.method, tc.path, map[string]any{}); code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", tc.method, tc.path, code)
		}
	}

	for _, secret := range []string{"realsecret", "lin_api"} {
		if strings.Contains(seen.String(), secret) {
			t.Fatalf("a response leaked %q", secret)
		}
	}
}
