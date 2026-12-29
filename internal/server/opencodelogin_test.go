package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
)

func TestOpenCodeChatGPTLogin(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	// OpenCode's Anthropic key and a provider slot, sealed before the sign-in.
	for _, provider := range []string{"anthropic", "openai"} {
		sealKey(t, s, "", provider, "sk-real-opencode-"+provider+"-0000000000")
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
	var oauthE *api.AuthEntry
	for i, e := range entries {
		if e.Name == "opencode" && e.Kind == "oauth" {
			oauthE = &entries[i]
		}
	}
	for _, provider := range []string{"anthropic", "openai"} {
		if key, err := s.providerKey(defaultProfile, provider); err != nil || key.Value == "" {
			t.Fatalf("the sign-in dropped OpenCode's %s key: %v", provider, err)
		}
	}
	if oauthE == nil || oauthE.Account != "oc@example.com" || oauthE.Health != auth.HealthValid {
		t.Fatalf("OpenCode's ChatGPT login = %+v, want a valid login for oc@example.com", oauthE)
	}

	if _, active, err := s.heldCredentials(defaultProfile, builtinCredentialAdapters["opencode"]); err != nil || active != agents.CredentialKey {
		t.Fatalf("OpenCode credential after sign-in = %s, %v", active, err)
	}
	if _, err := s.useProvider(ctx, defaultProfile, "opencode", "openai", "sign-in"); err != nil {
		t.Fatal(err)
	}
	s.selectionPushes.Wait()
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

// OpenCode's Anthropic sign-in is Claude Code's, through claude-agent: offered
// while Claude Code uses its sign-in, used when chosen or when there's no key,
// and then without ANTHROPIC_API_KEY, on its own server, with an alias model.
func TestOpenCodeClaudeSignIn(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	set := agents.Builtin()
	if !slices.Contains(set["opencode"].Providers["anthropic"], agents.CredentialSignIn) || signInProvider(set["opencode"]) != "openai" {
		t.Fatalf("opencode providers = %v, sign-in provider %q", set["opencode"].Providers, signInProvider(set["opencode"]))
	}
	setKeys(t, s, "anthropic")
	testBox(t, s, "default:claude", "default:opencode")
	if _, err := s.useProvider(ctx, defaultProfile, "opencode", "anthropic", "sign-in"); err == nil || !strings.Contains(err.Error(), "claude's") {
		t.Fatalf("sign-in before Claude Code has one: %v", err)
	}
	// Claude Code stays on its key: OpenCode's use alone brings the sign-in to
	// boxes and the keys proxy.
	signInClaude(t, s, defaultProfile, "a@example.com", "sk-ant-oat01-real-a", "sk-ant-ort01-real-a")
	shipped := func() (files, proxied bool) {
		t.Helper()
		creds, _ := s.store.boxCredentials("b1")
		fs, _, err := s.storedBoxFiles(creds)
		if err != nil {
			t.Fatal(err)
		}
		files = slices.ContainsFunc(fs, func(f guestproto.File) bool { return strings.HasSuffix(f.Path, ".credentials.json") })
		tbl, err := s.keysTable()
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range tbl.Logins {
			proxied = proxied || l.Name == profLogin(defaultProfile, "claude") && slices.ContainsFunc(l.Secrets, func(sec keys.Secret) bool { return sec.Real == "sk-ant-oat01-real-a" })
		}
		return files, proxied
	}
	if files, proxied := shipped(); files || proxied {
		t.Fatalf("unused sign-in shipped: files %v, proxied %v", files, proxied)
	}

	launchOf := func(model string) providerLaunch {
		t.Helper()
		launch, err := s.threadProvider(ctx, "b1", "opencode", "anthropic", model, "", set)
		if err != nil {
			t.Fatal(err)
		}
		return launch
	}
	unused := func() []string {
		t.Helper()
		creds, _ := s.store.boxCredentials("b1")
		_, unused, err := s.providerEnv(creds, set["opencode"])
		if err != nil {
			t.Fatal(err)
		}
		return unused
	}
	// Key and sign-in both held: the key, until the sign-in is chosen.
	if l := launchOf("anthropic/claude-sonnet-5-5"); l.claudeAgent || l.model != "anthropic/claude-sonnet-5-5" || slices.Contains(unused(), "ANTHROPIC_API_KEY") {
		t.Fatalf("key launch = %+v, unused %v", l, unused())
	}
	res, err := s.providerStatus(defaultProfile)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range res.Providers {
		if p.Name == "anthropic" && (len(p.SignIns) != 1 || !slices.Contains(p.SignIns[0].Agents, "opencode")) {
			t.Fatalf("anthropic sign-ins = %+v", p.SignIns)
		}
	}
	// From OpenCode's own ChatGPT sign-in: sign-in to sign-in still changes
	// boxes' files, Claude Code's.
	idToken := idTokenWith(t, map[string]any{"email": "oc@example.com", "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-123"}})
	tok := &auth.Token{AccessToken: "at-real-chatgpt-0123456789", RefreshToken: "rt-real-chatgpt-0123456789", IDToken: idToken, ExpiresAt: time.Now().Add(240 * time.Hour)}
	if _, err := s.storeHostOAuthToken(ctx, &oauthSession{adapter: "opencode", flow: "device"}, tok); err != nil {
		t.Fatal(err)
	}
	if _, err := s.useProvider(ctx, defaultProfile, "opencode", "openai", "sign-in"); err != nil {
		t.Fatal(err)
	}
	s.selectionPushes.Wait()
	choice, err := s.resolveNamedProvider(defaultProfile, set["opencode"], "anthropic", "", true)
	if err != nil {
		t.Fatal(err)
	}
	s.keysMu.Lock()
	rewrite, err := s.saveProviderSelection(defaultProfile, set["opencode"], choice, "sign-in")
	s.keysMu.Unlock()
	if err != nil || !rewrite {
		t.Fatalf("openai to anthropic sign-in: rewrite %v, %v", rewrite, err)
	}
	if _, active, _ := s.heldCredentials(defaultProfile, set["claude"]); active != agents.CredentialKey {
		t.Fatalf("claude credential = %s, want key", active)
	}
	if files, proxied := shipped(); !files || !proxied {
		t.Fatalf("borrowed sign-in: files %v, proxied %v", files, proxied)
	}
	entries, err := s.collectAuthStatus(defaultProfile)
	if err != nil || !slices.ContainsFunc(entries, func(e api.AuthEntry) bool { return e.Name == "claude" && e.Active }) {
		t.Fatalf("claude sign-in not shown in use: %+v, %v", entries, err)
	}
	for model, want := range map[string]string{"anthropic/claude-sonnet-5-5": "claude-agent/sonnet", "claude-opus-5-5": "claude-agent/opus", "haiku": "claude-agent/haiku", "": "claude-agent/sonnet"} {
		if l := launchOf(model); !l.claudeAgent || l.model != want {
			t.Errorf("%q: launch = %+v, want %s", model, l, want)
		}
	}
	if _, err := s.threadProvider(ctx, "b1", "opencode", "anthropic", "gpt-6", "", set); err == nil {
		t.Error("a model claude-agent doesn't have")
	}
	if !slices.Contains(unused(), "ANTHROPIC_API_KEY") {
		t.Errorf("unused = %v, want ANTHROPIC_API_KEY", unused())
	}
	creds, _ := s.store.boxCredentials("b1")
	for argv, want := range map[string]string{"opencode --continue": "opencode --continue --standalone", "opencode run --standalone": "opencode run --standalone"} {
		got, err := s.standaloneOpenCode(creds, set["opencode"], strings.Fields(argv))
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("%s = %v, %v", argv, got, err)
		}
	}
	if got, _ := s.standaloneOpenCode(creds, set["claude"], []string{"claude"}); len(got) != 1 {
		t.Errorf("claude argv = %v", got)
	}
	s.keysMu.Lock()
	cred, err := s.agentCredential(defaultProfile, set["opencode"])
	s.keysMu.Unlock()
	if err != nil || cred.Provider != "anthropic" || cred.Credential != "sign-in" || cred.Account != "a@example.com" {
		t.Fatalf("credential = %+v, %v", cred, err)
	}
	// A box without Claude Code's login can't use it.
	testBox(t, s, "default:opencode")
	if _, err := s.threadProvider(ctx, "b1", "opencode", "anthropic", "", "", set); err == nil || !strings.Contains(err.Error(), "isn't granted") {
		t.Fatalf("no claude grant: %v", err)
	}
}
