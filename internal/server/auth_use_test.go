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
	check("b1", true)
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
		resp := request(http.MethodGet, "/v1/auth/status?profile=work", "", "admin")
		var out api.AuthStatusResult
		if err := json.Unmarshal(resp.Body.Bytes(), &out); resp.Code != http.StatusOK || err != nil {
			t.Fatalf("status = %d %s", resp.Code, resp.Body)
		}
		entries := slices.DeleteFunc(out.Entries, func(e api.AuthEntry) bool { return e.Name != "claude" })
		if len(entries) != 2 || entries[0].Kind != "api_key" || entries[1].Kind != "oauth" {
			t.Fatalf("Claude credentials = %+v", entries)
		}
		for _, e := range entries {
			if e.Active != (e.Kind == active) {
				t.Fatalf("want active %s, got %+v", active, entries)
			}
		}
	}
	status("api_key")
	const use = `{"name":"claude","method":"sign-in","profile":"work"}`
	if resp := request(http.MethodPut, "/v1/auth/use", use, "exec"); resp.Code != http.StatusForbidden {
		t.Fatalf("without admin: %d %s", resp.Code, resp.Body)
	}
	resp := request(http.MethodPut, "/v1/auth/use", use, "admin")
	var switched api.AuthUseResult
	if err := json.Unmarshal(resp.Body.Bytes(), &switched); resp.Code != http.StatusOK || err != nil {
		t.Fatalf("switch = %d %s", resp.Code, resp.Body)
	}
	if got := switched.Restart; len(got) != 1 || got[0].Box != "b1" || got[0].N != 1 {
		t.Fatalf("restart = %+v", got)
	}
	check("b1", false)
	check("fresh", false)
	status("oauth")

	raw, _ = json.Marshal(api.AuthUseParams{Name: "claude", Profile: "work", Method: "api-key"})
	if _, err := m.s.authUse(ctx, raw, nil); err != nil {
		t.Fatal(err)
	}
	check("b1", true)
	raw, _ = json.Marshal(api.AuthRmParams{Name: "claude", Profile: "work", Kind: "api_key"})
	if _, err := m.s.authRm(ctx, raw, nil); err != nil {
		t.Fatal(err)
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
