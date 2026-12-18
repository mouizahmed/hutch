package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
)

func TestOpenCodeChatGPTLogin(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	// OpenCode's Anthropic key and a provider slot, sealed before the sign-in.
	for _, name := range []string{"opencode", "opencode:openai"} {
		raw, _ := json.Marshal(api.AuthSetParams{Name: name, Kind: "api_key", APIKey: "sk-real-" + strings.ReplaceAll(name, ":", "-") + "-0000000000"})
		if _, err := s.authSet(ctx, raw, nil); err != nil {
			t.Fatal(err)
		}
	}
	idToken := idTokenWith(t, map[string]any{
		"email":                       "oc@example.com",
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-123"},
	})
	tok := &auth.Token{AccessToken: "at-real-chatgpt-0123456789", RefreshToken: "rt-real-chatgpt-0123456789", IDToken: idToken, ExpiresAt: time.Now().Add(240 * time.Hour)}
	if _, err := s.storeHostOAuthToken(ctx, &oauthSession{adapter: "opencode", flow: "device"}, tok); err != nil {
		t.Fatal(err)
	}

	// Both keys survive the sign-in, and auth status shows the login beside them.
	entries, err := s.collectAuthStatus(defaultProfile)
	if err != nil {
		t.Fatal(err)
	}
	var oauthE, keyE, slotE *api.AuthEntry
	for i, e := range entries {
		switch {
		case e.Name == "opencode" && e.Kind == "oauth":
			oauthE = &entries[i]
		case e.Name == "opencode" && e.Kind == "api_key":
			keyE = &entries[i]
		case e.Name == "opencode:openai":
			slotE = &entries[i]
		}
	}
	if keyE == nil || slotE == nil {
		t.Fatalf("the sign-in dropped OpenCode's keys: key %v slot %v", keyE, slotE)
	}
	if oauthE == nil || oauthE.Account != "oc@example.com" || oauthE.Health != auth.HealthValid {
		t.Fatalf("OpenCode's ChatGPT login = %+v, want a valid login for oc@example.com", oauthE)
	}

	if _, active, err := s.authMethods(defaultProfile, builtinCredentialAdapters["opencode"]); err != nil || active != apiKeyMethod {
		t.Fatalf("OpenCode method after sign-in = %s, %v", active, err)
	}
	if _, err := s.useProvider(ctx, api.AuthUseParams{Name: "opencode", Provider: "openai", Credential: "sign-in"}); err != nil {
		t.Fatal(err)
	}
	// Boxes get the login in OpenCode's import format, with placeholders only.
	files, err := s.boxFiles([]string{"default:*"})
	if err != nil {
		t.Fatal(err)
	}
	var data []byte
	for _, f := range files {
		if f.Path == openCodeLoginPath {
			data = f.Data
		}
	}
	if data == nil {
		t.Fatal("boxes get no OpenCode login file")
	}
	if strings.Contains(string(data), tok.AccessToken) || strings.Contains(string(data), tok.RefreshToken) {
		t.Fatalf("a real token reached the box file: %s", data)
	}
	var creds []struct {
		ID            string `json:"id"`
		IntegrationID string `json:"integrationID"`
		Value         struct {
			Type     string            `json:"type"`
			MethodID string            `json:"methodID"`
			Access   string            `json:"access"`
			Refresh  string            `json:"refresh"`
			Expires  int64             `json:"expires"`
			Metadata map[string]string `json:"metadata"`
		} `json:"value"`
	}
	if err := json.Unmarshal(data, &creds); err != nil || len(creds) != 1 {
		t.Fatalf("login file %s: %v", data, err)
	}
	c := creds[0]
	if c.ID != openCodeLoginID || c.IntegrationID != "openai" || c.Value.Type != "oauth" || c.Value.MethodID != "chatgpt-headless" ||
		c.Value.Access == "" || c.Value.Refresh == "" || c.Value.Expires != tok.ExpiresAt.UnixMilli() || c.Value.Metadata["accountID"] != "acct-123" {
		t.Fatalf("login file = %+v", c)
	}

	// The proxy swaps it in only toward OpenAI's ChatGPT hosts, and answers a
	// box's refresh at OpenAI's token URL itself.
	table, err := s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range table.Logins {
		if l.Name != "default:opencode" {
			continue
		}
		if l.TokenURL != "https://auth.openai.com/oauth/token" || !slices.Equal(l.Hosts, []string{"chatgpt.com", "openai.com"}) {
			t.Fatalf("OpenCode's ChatGPT login in the proxy: hosts %v token URL %q", l.Hosts, l.TokenURL)
		}
		return
	}
	t.Fatal("the proxy has no OpenCode ChatGPT login")
}
