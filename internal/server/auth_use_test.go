package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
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
	sealKey(t, m.s, "work", "anthropic", "made-up-claude-key")
	check("b1", false)
	selectProvider := func(kind string) api.AuthUseResult {
		t.Helper()
		result, err := m.s.useProvider(ctx, "work", "claude", "anthropic", kind)
		if err != nil {
			t.Fatal(err)
		}
		m.s.selectionPushes.Wait()
		return result
	}
	selectProvider("key")
	check("b1", true)
	// Choosing the same provider and credential again saves and pushes nothing.
	before, err := m.s.store.layerPart(selectionPart("work", "claude"))
	if err != nil {
		t.Fatal(err)
	}
	if got := selectProvider("key"); len(got.Restart) != 0 {
		t.Fatalf("unchanged choice asked to restart %+v", got.Restart)
	}
	if after, err := m.s.store.layerPart(selectionPart("work", "claude")); err != nil || after.version != before.version {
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
	const agent = "claude"
	status := func(active string) {
		t.Helper()
		resp := request(http.MethodGet, "/v1/providers?profile=work", "", "admin")
		var out api.ProvidersResult
		if err := json.Unmarshal(resp.Body.Bytes(), &out); resp.Code != http.StatusOK || err != nil {
			t.Fatalf("status = %d %s", resp.Code, resp.Body)
		}
		if !slices.ContainsFunc(out.Agents, func(a api.AgentCredential) bool {
			return a.Name == agent && a.Credential == active && a.Protocol == ""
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

	selectProvider("key")
	check("b1", true)
	// The profile holds a second Anthropic key; removing each in turn leaves none.
	for range 2 {
		resp = request(http.MethodDelete, "/v1/providers/anthropic/key?profile=work", "", "admin")
		if resp.Code != http.StatusOK {
			t.Fatalf("remove key: %d %s", resp.Code, resp.Body)
		}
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
	providers := map[string]string{"claude": "anthropic", "codex": "openai"}
	for name, provider := range providers {
		sealKey(t, m.s, "work", provider, "made-up-"+name+"-key-0123456789")
		if _, err := m.s.useProvider(ctx, "work", name, provider, "key"); err != nil {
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

	for name, provider := range providers {
		if _, err := m.s.useProvider(ctx, "work", name, provider, "sign-in"); err != nil {
			t.Fatal(err)
		}
		m.s.selectionPushes.Wait()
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

// A selection stored before it named its credential still reads: its method
// was the sign-in's or the key's storage name.
func TestReadSelectionStoredWithAMethod(t *testing.T) {
	s := newTestServer(t)
	for stored, want := range map[string]agents.CredentialKind{
		`{"provider":"anthropic","method":"login/primary"}`: agents.CredentialSignIn,
		`{"provider":"anthropic","method":"auth/primary"}`:  agents.CredentialKey,
		`{"provider":"anthropic","credential":"sign-in"}`:   agents.CredentialSignIn,
	} {
		if _, _, err := s.store.putLayerPart(selectionPart(defaultProfile, "claude"), -1, []byte(stored)); err != nil {
			t.Fatal(err)
		}
		if got, err := s.readSelection(defaultProfile, "claude"); err != nil || got.Credential != want || got.Provider != "anthropic" {
			t.Errorf("%s read as %+v, %v; want %s", stored, got, err, want)
		}
	}
}
