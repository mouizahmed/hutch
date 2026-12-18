package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestAuthUseRewritesRunningBoxes(t *testing.T) {
	m := newMoveBoxes(t)
	ctx := t.Context()
	m.box(t, "b1", "work:claude")
	m.box(t, "other", "personal:claude")
	if err := m.s.store.setThreads("b1", []api.Thread{
		{Box: "b1", N: 1, Agent: "claude", State: api.ThreadWorking},
		{Box: "b1", N: 2, Agent: "codex", State: api.ThreadWorking},
		{Box: "b1", N: 3, Agent: "claude", State: api.ThreadExited},
	}); err != nil {
		t.Fatal(err)
	}
	check := func(box string, key bool) {
		t.Helper()
		hasKey := strings.Contains(m.env[box], "\nANTHROPIC_API_KEY=")
		hasLogin := strings.Contains(m.read(box, ".claude/.credentials.json"), "claudeAiOauth")
		hasAccount := strings.Contains(m.read(box, ".claude.json"), "oauthAccount")
		if hasKey != key || hasLogin == key || hasAccount == key {
			t.Fatalf("%s: key=%v login=%v account=%v; want key=%v", box, hasKey, hasLogin, hasAccount, key)
		}
	}
	check("b1", false)
	// Preserve other settings in the same file when removing the sign-in.
	m.write(t, "b1", ".claude.json", `{"theme":"dark","oauthAccount":{"emailAddress":"me@acme.example"}}`)
	raw, _ := json.Marshal(api.AuthSetParams{Name: "claude", Profile: "work", APIKey: "made-up-claude-key"})
	if _, err := m.s.authSet(ctx, raw, nil); err != nil {
		t.Fatal(err)
	}
	check("b1", false)
	selectProvider := func(kind string) api.AuthUseResult {
		t.Helper()
		result, err := m.s.useProvider(ctx, api.AuthUseParams{Name: "claude", Profile: "work", Provider: "anthropic", Credential: kind})
		if err != nil {
			t.Fatal(err)
		}
		m.s.selectionPushes.Wait()
		return result.(api.AuthUseResult)
	}
	selectProvider("key")
	check("b1", true)
	// Choosing the same provider and credential again saves and pushes nothing.
	before, err := m.s.store.layerPart(activeAuthPart("work", "claude"))
	if err != nil {
		t.Fatal(err)
	}
	if got := selectProvider("key"); len(got.Restart) != 0 {
		t.Fatalf("unchanged choice asked to restart %+v", got.Restart)
	}
	if after, err := m.s.store.layerPart(activeAuthPart("work", "claude")); err != nil || after.version != before.version {
		t.Fatalf("unchanged choice rewrote the selection: version %d -> %d, %v", before.version, after.version, err)
	}
	if got := m.read("b1", ".claude.json"); !strings.Contains(got, `"dark"`) {
		t.Fatalf("Claude's settings were lost: %s", got)
	}
	check("other", false)
	m.box(t, "fresh", "work:claude")
	check("fresh", true)

	request := func(method, path, body string, scopes ...string) *httptest.ResponseRecorder {
		t.Helper()
		token, err := m.s.createToken(api.TokenCreateParams{Name: "t", Scopes: scopes})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "127.0.0.1"
		req.Header.Set("Authorization", "Bearer "+token.Secret)
		resp := httptest.NewRecorder()
		m.s.HTTPHandler().ServeHTTP(resp, req)
		return resp
	}
	status := func(active string) {
		t.Helper()
		resp := request(http.MethodGet, "/v1/providers?profile=work", "", "admin")
		var out api.ProvidersResult
		if err := json.Unmarshal(resp.Body.Bytes(), &out); resp.Code != http.StatusOK || err != nil {
			t.Fatalf("status = %d %s", resp.Code, resp.Body)
		}
		if !slices.ContainsFunc(out.Agents, func(a api.AgentCredential) bool {
			return a.Name == "claude" && a.Credential == active && a.Protocol == ""
		}) {
			t.Fatalf("want active %s for Claude, got %+v", active, out.Agents)
		}
	}
	status("key")
	const use = `{"provider":"anthropic","credential":"sign-in","profile":"work"}`
	if resp := request(http.MethodPut, "/v1/agents/claude/provider", use, "exec"); resp.Code != http.StatusForbidden {
		t.Fatalf("without admin: %d %s", resp.Code, resp.Body)
	}
	resp := request(http.MethodPut, "/v1/agents/claude/provider", use, "admin")
	m.s.selectionPushes.Wait()
	var switched api.AuthUseResult
	if err := json.Unmarshal(resp.Body.Bytes(), &switched); resp.Code != http.StatusOK || err != nil {
		t.Fatalf("switch = %d %s", resp.Code, resp.Body)
	}
	if got := switched.Restart; len(got) != 1 || got[0].Box != "b1" || got[0].N != 1 {
		t.Fatalf("restart = %+v", got)
	}
	check("b1", false)
	check("fresh", false)
	status("sign-in")

	raw, _ = json.Marshal(api.AuthUseParams{Name: "claude", Profile: "work", Method: "api-key"})
	if _, err := m.s.authUse(ctx, raw, nil); err != nil {
		t.Fatal(err)
	}
	check("b1", true)
	resp = request(http.MethodDelete, "/v1/providers/anthropic/key?profile=work", "", "admin")
	if resp.Code != http.StatusOK {
		t.Fatalf("remove key: %d %s", resp.Code, resp.Body)
	}
	check("b1", false)
	entries, err := m.s.collectAuthStatus("work")
	if err != nil {
		t.Fatal(err)
	}
	entries = slices.DeleteFunc(entries, func(e api.AuthEntry) bool { return e.Name != "claude" })
	if len(entries) != 1 || !entries[0].Active || entries[0].Kind != "oauth" {
		t.Fatalf("remaining credentials = %+v", entries)
	}
}

// With an API key active, a box's Claude Code gets its placeholder approved
// (else it stops at "use this API key?") and Codex gets a key-mode auth.json
// (else it stops at "Sign in with ChatGPT"). Switching back to the sign-in
// leaves the box with the sign-in's files and not the key's.
func TestActiveAPIKeyFilesForClaudeAndCodex(t *testing.T) {
	m := newMoveBoxes(t)
	ctx := t.Context()
	for _, name := range []string{"claude", "codex"} {
		raw, _ := json.Marshal(api.AuthSetParams{Name: name, Profile: "work", APIKey: "made-up-" + name + "-key-0123456789"})
		if _, err := m.s.authSet(ctx, raw, nil); err != nil {
			t.Fatal(err)
		}
		provider := providerForKey(builtinCredentialAdapters[name], name)
		if _, err := m.s.useProvider(ctx, api.AuthUseParams{Name: name, Profile: "work", Provider: provider, Credential: "key"}); err != nil {
			t.Fatal(err)
		}
		m.s.selectionPushes.Wait()
	}
	m.box(t, "b1", "work:claude", "work:codex")
	envValue := func(name string) string {
		for _, l := range strings.Split(m.env["b1"], "\n") {
			if v, ok := strings.CutPrefix(l, name+"="); ok {
				return v
			}
		}
		t.Fatalf("no %s in %q", name, m.env["b1"])
		return ""
	}
	claudeKey, codexKey := envValue("ANTHROPIC_API_KEY"), envValue("OPENAI_API_KEY")
	if got := m.read("b1", ".claude.json"); !strings.Contains(got, `"`+claudeKey[len(claudeKey)-20:]+`"`) || !strings.Contains(got, "customApiKeyResponses") || strings.Contains(got, "oauthAccount") {
		t.Fatalf("key active: .claude.json = %s", got)
	}
	var auth map[string]string
	if err := json.Unmarshal([]byte(m.read("b1", ".codex/auth.json")), &auth); err != nil || auth["auth_mode"] != "apikey" || auth["OPENAI_API_KEY"] != codexKey || len(auth) != 2 {
		t.Fatalf("key active: auth.json = %v (%v)", auth, err)
	}

	for _, name := range []string{"claude", "codex"} {
		raw, _ := json.Marshal(api.AuthUseParams{Name: name, Profile: "work", Method: "sign-in"})
		if _, err := m.s.authUse(ctx, raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	m.box(t, "b2", "work:claude", "work:codex")
	if got := m.read("b2", ".claude.json"); strings.Contains(got, claudeKey[len(claudeKey)-20:]) || !strings.Contains(got, "oauthAccount") {
		t.Fatalf("sign-in active: .claude.json = %s", got)
	}
	// A running box that had the key approved loses the approval.
	if got := m.read("b1", ".claude.json"); strings.Contains(got, claudeKey[len(claudeKey)-20:]) || !strings.Contains(got, "oauthAccount") {
		t.Fatalf("sign-in active, running box: .claude.json = %s", got)
	}
	if got := m.read("b2", ".codex/auth.json"); strings.Contains(got, "OPENAI_API_KEY") || strings.Contains(got, "apikey") || !strings.Contains(got, "access_token") {
		t.Fatalf("sign-in active: auth.json = %s", got)
	}
}

func TestMigrateAuthSelections(t *testing.T) {
	m := newMoveBoxes(t)
	s := m.s
	if err := s.store.deleteLayerPart("migration/auth-selections"); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"codex", "agy"} {
		rec, err := s.authRecordFor(&api.AuthSetParams{Name: agent, APIKey: "fixture-agent-key"})
		if err != nil {
			t.Fatal(err)
		}
		rec.Profile = "work"
		if _, err := s.storeAuth(t.Context(), rec, "fixture-agent-key"); err != nil {
			t.Fatal(err)
		}
	}
	// An old selection with two available methods favored this explicit key.
	if _, _, err := s.store.putLayerPart(activeAuthPart("work", "codex"), -1,
		encodeAuthSelection(builtinCredentialAdapters["codex"], apiKeyMethod)); err != nil {
		t.Fatal(err)
	}
	if err := s.migrateAuthSelections(); err != nil {
		t.Fatal(err)
	}
	want := map[string]authMethod{"claude": signInMethod, "codex": apiKeyMethod, "agy": apiKeyMethod, "pi": apiKeyMethod, "opencode": apiKeyMethod}
	versions := map[string]int64{}
	for name, method := range want {
		p, err := s.store.layerPart(activeAuthPart("work", name))
		var selection authSelection
		if err != nil || json.Unmarshal(p.content, &selection) != nil || selection.Method != method {
			t.Errorf("%s selected %s, want %s (read error: %v)", name, selection.Method, method, err)
		}
		versions[name] = p.version
	}
	if err := s.migrateAuthSelections(); err != nil {
		t.Fatal(err)
	}
	for name, version := range versions {
		p, err := s.store.layerPart(activeAuthPart("work", name))
		if err != nil || p.version != version {
			t.Errorf("second migration rewrote %s (read error: %v)", name, err)
		}
	}
}
