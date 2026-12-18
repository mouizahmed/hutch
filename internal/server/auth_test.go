package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// tokenRequest reads a token request's fields, sent as a form or as JSON.
func tokenRequest(r *http.Request) map[string]string {
	out := map[string]string{}
	if strings.Contains(r.Header.Get("Content-Type"), "json") {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		for k, v := range m {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
		return out
	}
	r.ParseForm()
	for k := range r.Form {
		out[k] = r.Form.Get(k)
	}
	return out
}

func newTestServer(t *testing.T) *Server {
	t.Helper()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.keyProxy.Shutdown()
		s.store.db.Close()
	})
	return s
}

func TestAuthSetAPIKeyProfilesAndEnv(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	// Set default claude API key.
	raw, _ := json.Marshal(api.AuthSetParams{
		Name:   "claude",
		APIKey: "sk-ant-api03-real-default-secret-12345",
	})
	if _, err := s.authSet(ctx, raw, nil); err != nil {
		t.Fatalf("authSet claude: %v", err)
	}
	// A key for claude in the work profile, which must exist first.
	rawWork, _ := json.Marshal(api.AuthSetParams{Name: "claude", Profile: "work", APIKey: "sk-ant-api03-real-work-secret-67890"})
	if _, err := s.authSet(ctx, rawWork, nil); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("authSet into a missing profile = %v, want not found", err)
	}
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.authSet(ctx, rawWork, nil); err != nil {
		t.Fatalf("authSet claude in work: %v", err)
	}
	// The old <adapter>:<profile> naming is refused.
	rawOld, _ := json.Marshal(api.AuthSetParams{Name: "claude:work", APIKey: "sk-ant-api03-real-work-secret-67890"})
	if _, err := s.authSet(ctx, rawOld, nil); err == nil {
		t.Fatal("authSet claude:work: want an error, claude has no key slots")
	}
	// A box in the default profile gets its claude placeholder, not
	// work's, and NEVER real values.
	envWild, err := s.authEnvForBox([]string{"default:*"})
	if err != nil {
		t.Fatalf("authEnvForBox(default:*): %v", err)
	}
	joinedWild := strings.Join(envWild, "\n")
	if !strings.Contains(joinedWild, "ANTHROPIC_API_KEY=sk-ant-api03-hutch") {
		t.Fatalf("missing claude placeholder in wildcard env: %s", joinedWild)
	}
	if strings.Contains(joinedWild, "real-default") || strings.Contains(joinedWild, "real-work") {
		t.Fatalf("REAL SECRET LEAKED into /etc/hutch/env: %s", joinedWild)
	}
	if strings.Count(joinedWild, "ANTHROPIC_API_KEY=") != 1 {
		t.Fatalf("default env must not include work's claude: %s", joinedWild)
	}

	// A box in work gets only work's claude, with its own placeholder.
	envWork, err := s.authEnvForBox([]string{"work:*"})
	if err != nil {
		t.Fatalf("authEnvForBox(work:*): %v", err)
	}
	if len(envWork) != 1 || !strings.HasPrefix(envWork[0], "ANTHROPIC_API_KEY=sk-ant-api03-hutch") {
		t.Fatalf("unexpected work env: %v", envWork)
	}
	if strings.Contains(joinedWild, envWork[0]) {
		t.Fatalf("work profile must have distinct placeholder from default")
	}
	// Its key is no login file: the box gets only Claude Code's approval of the placeholder.
	if files, err := s.boxFiles([]string{"work:*"}); err != nil || len(files) != 1 || files[0].Path != "~/.claude.json" || !strings.Contains(string(files[0].Data), "customApiKeyResponses") {
		t.Fatalf("work box files = %v, %v; want only the key's approval", files, err)
	}

	// Rotating default claude key preserves existing placeholder so running boxes keep working.
	defaultPH := ""
	for _, line := range envWild {
		if strings.HasPrefix(line, "ANTHROPIC_API_KEY=") {
			defaultPH = line
		}
	}
	rawRot, _ := json.Marshal(api.AuthSetParams{
		Name:   "claude",
		APIKey: "sk-ant-api03-real-rotated-secret-99999",
	})
	if _, err := s.authSet(ctx, rawRot, nil); err != nil {
		t.Fatalf("rotate claude: %v", err)
	}
	envAfter, _ := s.authEnvForBox([]string{"default:claude"})
	if len(envAfter) != 1 || envAfter[0] != defaultPH {
		t.Fatalf("placeholder changed on rotation: got %v want %q", envAfter, defaultPH)
	}

	// Removing work's claude removes it from keysTable and authEnvForBox immediately.
	rmRaw, _ := json.Marshal(api.AuthRmParams{Name: "claude", Profile: "work"})
	if _, err := s.authRm(ctx, rmRaw, nil); err != nil {
		t.Fatalf("authRm: %v", err)
	}
	if envRemoved, _ := s.authEnvForBox([]string{"work:*"}); len(envRemoved) != 0 {
		t.Fatalf("expected empty env after rm, got %v", envRemoved)
	}
	if envDefault, _ := s.authEnvForBox([]string{"default:claude"}); len(envDefault) != 1 {
		t.Fatalf("rm in work touched default's claude: %v", envDefault)
	}

	// Reject short or control-character keys that could corrupt binary streams.
	for _, bad := range []string{"\x1b\x1b", "short", "sk-ant-\x1b12345678", "sk-ant-has space"} {
		b, _ := json.Marshal(api.AuthSetParams{Name: "claude", APIKey: bad})
		if _, err := s.authSet(ctx, b, nil); err == nil {
			t.Errorf("expected authSet to reject %q", bad)
		}
	}
}

func TestAuthAPIKeyHostScope(t *testing.T) {
	for _, a := range agents.Builtin().Sorted() {
		if a.Name == githubAdapter {
			continue // an account, not a profile's key
		}
		t.Run(a.Name, func(t *testing.T) {
			s := newTestServer(t)
			want := a.APIKey.Hosts
			raw, _ := json.Marshal(api.AuthSetParams{Name: a.Name, APIKey: "sk-fake-test-key-12345678"})
			result, err := s.authSet(context.Background(), raw, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := result.(api.AuthEntry).Hosts; !slices.Equal(got, want) {
				t.Fatalf("sealed hosts = %v, want %v", got, want)
			}
			table, err := s.keysTable()
			if err != nil {
				t.Fatal(err)
			}
			idx := slices.IndexFunc(table.Logins, func(l keys.Login) bool { return l.Name == "default:auth/"+a.Name })
			if idx < 0 || !slices.Equal(table.Logins[idx].Hosts, want) {
				t.Fatalf("keys table does not scope %s to %v", a.Name, want)
			}
			// Explicit hosts survive; re-sealing with defaults narrows old broad records
			// without changing the placeholder already installed in running boxes.
			before, err := s.authSecrets(defaultProfile, a.Name)
			if err != nil {
				t.Fatal(err)
			}
			broad := a.EffectiveHosts()
			raw, _ = json.Marshal(api.AuthSetParams{Name: a.Name, APIKey: "sk-fake-test-key-12345678", Hosts: broad})
			result, err = s.authSet(context.Background(), raw, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(result.(api.AuthEntry).Hosts, broad) {
				t.Fatal("explicit hosts changed")
			}
			raw, _ = json.Marshal(api.AuthSetParams{Name: a.Name, APIKey: "sk-fake-rotated-key-12345678"})
			if _, err := s.authSet(context.Background(), raw, nil); err != nil {
				t.Fatal(err)
			}
			rec, err := s.authRecord(defaultProfile, a.Name)
			if err != nil {
				t.Fatal(err)
			}
			after, err := s.authSecrets(defaultProfile, a.Name)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(rec.Hosts, want) || !slices.Equal(before[0].Placeholders, after[0].Placeholders) {
				t.Fatal("re-seal did not narrow hosts while preserving placeholders")
			}
		})
	}
}

func TestAuthProviderProtocolValidationAndThreadEnv(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	// Reject plain http:// provider URL.
	badRaw, _ := json.Marshal(api.AuthSetParams{
		Name:     "insecure",
		Kind:     "provider",
		Protocol: "openai",
		BaseURL:  "http://openrouter.ai/api/v1",
		APIKey:   "sk-or-v1-secret-1234567890",
	})
	if _, err := s.authSet(ctx, badRaw, nil); err == nil {
		t.Fatal("expected error for plain http:// provider")
	}

	// Add openai and anthropic providers.
	for _, p := range []api.AuthSetParams{
		{Name: "openrouter", Kind: "provider", Protocol: "openai", BaseURL: "https://openrouter.ai/api/v1", APIKey: "sk-or-v1-realsecret1234567890"},
		{Name: "vercel", Kind: "provider", Protocol: "anthropic", BaseURL: "https://ai-gateway.vercel.sh/v1", APIKey: "vck_realsecret1234567890"},
	} {
		b, _ := json.Marshal(p)
		if _, err := s.authSet(ctx, b, nil); err != nil {
			t.Fatalf("authSet %s: %v", p.Name, err)
		}
	}

	if err := s.store.ensureWorker("w1", "w1"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("b1", []string{"default:claude"}); err != nil {
		t.Fatal(err)
	}
	set := agents.Builtin()

	// Incompatible protocol must be refused.
	if _, err := s.threadProvider(ctx, "b1", "claude", "openrouter", "", set); err == nil || !strings.Contains(err.Error(), "incompatible") {
		t.Fatalf("expected protocol mismatch for claude+openrouter, got %v", err)
	}
	if _, err := s.threadProvider(ctx, "b1", "codex", "vercel", "", set); err == nil || !strings.Contains(err.Error(), "incompatible") {
		t.Fatalf("expected protocol mismatch for codex+vercel, got %v", err)
	}

	// Compatible combinations succeed with placeholder only and auto-grant provider to box.
	launch, err := s.threadProvider(ctx, "b1", "claude", "vercel", "", set)
	if err != nil || len(launch.args) != 0 {
		t.Fatalf("claude+vercel: %v", err)
	}
	joined := strings.Join(launch.env, "\n")
	if !strings.Contains(joined, "ANTHROPIC_BASE_URL=https://ai-gateway.vercel.sh/v1") ||
		!strings.Contains(joined, "ANTHROPIC_AUTH_TOKEN=vck_hutch") || strings.Contains(joined, "ANTHROPIC_API_KEY") ||
		strings.Contains(joined, "realsecret") {
		t.Fatalf("unexpected provider env: %s", joined)
	}
	creds, _ := s.store.boxCredentials("b1")
	if !keys.Granted(creds, "provider/vercel") {
		t.Fatalf("box was not granted provider/vercel: %v", creds)
	}

	// Codex takes the provider from its config: arguments name it, with its base
	// URL; the key stays a placeholder in OPENAI_API_KEY.
	launch, err = s.threadProvider(ctx, "b1", "codex", "openrouter", "", set)
	if err != nil {
		t.Fatalf("codex+openrouter: %v", err)
	}
	if a := strings.Join(launch.args, " "); !strings.Contains(a, `-c model_provider="hutch"`) || !strings.Contains(a, `model_providers.hutch.base_url="https://openrouter.ai/api/v1"`) ||
		!strings.Contains(a, `model_providers.hutch.name="openrouter"`) || !strings.Contains(strings.Join(launch.env, " "), "OPENAI_API_KEY=") || strings.Contains(a+strings.Join(launch.env, " "), "realsecret") {
		t.Fatalf("codex+openrouter args %q env %q", launch.args, launch.env)
	}

	// OpenCode speaks both anthropic and openai.
	if _, err := s.threadProvider(ctx, "b1", "opencode", "openrouter", "", set); err != nil {
		t.Fatalf("opencode+openrouter: %v", err)
	}
	if _, err := s.threadProvider(ctx, "b1", "opencode", "vercel", "", set); err != nil {
		t.Fatalf("opencode+vercel: %v", err)
	}
	// An adapter can leave its protocol list empty and accept either provider.
	custom := *set["opencode"]
	custom.Protocols = nil
	set["custom"] = &custom
	if _, err := s.threadProvider(ctx, "b1", "custom", "openrouter", "", set); err != nil {
		t.Fatalf("unrestricted custom adapter: %v", err)
	}
}

func TestRemoteGatewaySecretsSealedAndPlaceholdered(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	layer := api.UserLayer{
		Files: map[string][]guestproto.File{
			"claude": {{
				Path: "~/.claude/settings.json",
				Data: []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://gw.example.com/v1"}}`),
			}},
		},
	}
	gwSecret := []guestproto.File{{
		Path:  "~/.claude/settings.json",
		Merge: true,
		Data:  []byte(`{"env":{"ANTHROPIC_AUTH_TOKEN":"gw_realtokenabcdef123456","ANTHROPIC_CUSTOM_HEADERS":"X-Org-Key: org_secretvalue1234567890"}}`),
	}}
	raw, _ := json.Marshal(api.UserPutConfigParams{
		Layer:          layer,
		GatewaySecrets: map[string][]guestproto.File{"claude": gwSecret},
	})
	if _, err := s.userPutConfig(ctx, raw, nil); err != nil {
		t.Fatalf("userPutConfig: %v", err)
	}

	// Box files must contain placeholders, NEVER real gateway tokens.
	files, err := s.boxFiles([]string{"default:claude"})
	if err != nil || len(files) != 1 {
		t.Fatalf("boxFiles: %v, %v", files, err)
	}
	body := string(files[0].Data)
	if strings.Contains(body, "realtokenabcdef") || strings.Contains(body, "secretvalue1234") {
		t.Fatalf("REAL GATEWAY SECRET LEAKED into box file: %s", body)
	}
	if !strings.Contains(body, "gw_hutch") || !strings.Contains(body, "org_hutch") {
		t.Fatalf("missing gateway placeholders in box file: %s", body)
	}

	// keysTable must include claude/gateway scoped strictly to gw.example.com with X-Org-Key header.
	tbl, err := s.keysTable()
	if err != nil {
		t.Fatalf("keysTable: %v", err)
	}
	var gwLogin *keys.Login
	for i := range tbl.Logins {
		if tbl.Logins[i].Name == "claude/gateway" {
			gwLogin = &tbl.Logins[i]
		}
	}
	if gwLogin == nil {
		t.Fatalf("claude/gateway missing from keysTable: %+v", tbl.Logins)
	}
	if !gwLogin.ForTarget("gw.example.com", "443") || gwLogin.ForTarget("api.anthropic.com", "443") {
		t.Fatalf("unexpected gateway host scope: %v", gwLogin.Hosts)
	}
	if !strings.Contains(strings.Join(gwLogin.Headers, ","), "X-Org-Key") {
		t.Fatalf("missing custom header X-Org-Key in gateway login: %v", gwLogin.Headers)
	}

	// Doctor checks report sealed gateway keys cleanly.
	checks := s.doctorUser("claude")
	foundGW := false
	for _, c := range checks {
		if c.Name == "gateway keys" && c.Status == "ok" {
			foundGW = true
		}
	}
	if !foundGW {
		t.Fatalf("doctorUser did not report gateway keys ok: %+v", checks)
	}
}

func TestHostOAuthDeviceAndPKCEFlowEndToEnd(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/device":
			json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-1",
				"user_code":        "WXYZ-9876",
				"verification_uri": "https://github.com/login/device",
				"expires_in":       60,
				"interval":         1,
			})
		case "/token":
			f := tokenRequest(r)
			if f["grant_type"] == "authorization_code" {
				json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "pkce_real_access_1234567890",
					"refresh_token": "pkce_real_refresh_1234567890",
					"expires_in":    7200,
				})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"access_token": "gho_realdevicetoken1234567890",
				"token_type":   "bearer",
			})
		}
	}))
	defer srv.Close()

	s := newTestServer(t)
	s.authHTTPClient = srv.Client()
	ctx := context.Background()

	// 1. Device flow for gh (zero scratch VM).
	startRaw, _ := json.Marshal(api.AuthOAuthStartParams{
		Adapter:   "gh",
		Flow:      "device",
		ClientID:  "cid",
		DeviceURL: srv.URL + "/device",
		TokenURL:  srv.URL + "/token",
	})
	resAny, err := s.authOAuthStart(ctx, startRaw, nil)
	if err != nil {
		t.Fatalf("authOAuthStart device: %v", err)
	}
	startRes := resAny.(api.AuthOAuthStartResult)
	if startRes.UserCode != "WXYZ-9876" {
		t.Fatalf("unexpected user code: %+v", startRes)
	}
	compRaw, _ := json.Marshal(api.AuthOAuthCompleteParams{SessionID: startRes.SessionID})
	newFakeGitHub(t).users["gho_realdevicetoken1234567890"] = `{"id":11,"login":"alice"}`
	if _, err := s.authOAuthComplete(ctx, compRaw, nil); err != nil {
		t.Fatalf("authOAuthComplete device: %v", err)
	}
	if a, err := s.githubAccounts(); err != nil || a.find("alice") == nil || a.find("alice").Secret.Real != "gho_realdevicetoken1234567890" {
		t.Fatalf("GitHub accounts after the sign-in = %+v %v", a, err)
	}

	// 2. PKCE flow for claude in the work profile, with state validation.
	if _, err := s.createProfile(ctx, api.ProfileParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	pkceStartRaw, _ := json.Marshal(api.AuthOAuthStartParams{
		Adapter:     "claude",
		Profile:     "work",
		Flow:        "pkce",
		ClientID:    "cid",
		AuthURL:     srv.URL + "/authorize",
		TokenURL:    srv.URL + "/token",
		RedirectURI: "http://127.0.0.1:9999/cb",
	})
	pkceAny, err := s.authOAuthStart(ctx, pkceStartRaw, nil)
	if err != nil {
		t.Fatalf("authOAuthStart pkce: %v", err)
	}
	pkceRes := pkceAny.(api.AuthOAuthStartResult)
	s.mu.Lock()
	state := s.oauthSessions[pkceRes.SessionID].pkceSess.State
	s.mu.Unlock()
	pkceCompRaw, _ := json.Marshal(api.AuthOAuthCompleteParams{
		SessionID:   pkceRes.SessionID,
		CallbackURL: "http://127.0.0.1:9999/cb?code=abc123&state=" + state,
	})
	entryAny, err := s.authOAuthComplete(ctx, pkceCompRaw, nil)
	if err != nil {
		t.Fatalf("authOAuthComplete pkce: %v", err)
	}
	entry := entryAny.(api.AuthEntry)
	if entry.Name != "claude" || entry.Profile != "work" || entry.Health != auth.HealthValid || entry.ExpiresAt.Before(time.Now().Add(time.Hour)) {
		t.Fatalf("unexpected pkce auth entry: %+v", entry)
	}

	// Verify authStatus never leaks any real secret values.
	workRaw, _ := json.Marshal(api.AuthStatusParams{Profile: "work"})
	stAny, err := s.authStatus(ctx, workRaw, nil)
	if err != nil {
		t.Fatalf("authStatus: %v", err)
	}
	stJSON, _ := json.Marshal(stAny)
	if st := stAny.(api.AuthStatusResult); st.Profile != "work" || !slices.ContainsFunc(st.Entries, func(e api.AuthEntry) bool {
		return e.Name == "claude" && e.Health == auth.HealthValid
	}) || slices.ContainsFunc(st.Entries, func(e api.AuthEntry) bool { return e.Name == "gh" }) {
		t.Fatalf("work's status = %s, want its claude login and no gh", stJSON)
	}
	for _, secret := range []string{"realdevicetoken", "pkce_real_access", "pkce_real_refresh"} {
		if strings.Contains(string(stJSON), secret) {
			t.Fatalf("authStatus leaked secret %q: %s", secret, stJSON)
		}
	}
}

func TestAgentsToInstallIsEveryAgent(t *testing.T) {
	s := newTestServer(t)
	set := agents.Builtin()
	names := func(as []*agents.Adapter) string {
		var out []string
		for _, a := range as {
			out = append(out, a.Name)
		}
		return strings.Join(out, ",")
	}
	// Every box gets every agent, logged in or not.
	install, skipped := s.agentsToInstall(set)
	if names(install) != "agy,claude,codex,opencode,pi" || len(skipped) != 0 {
		t.Fatalf("install %s, skipped %s", names(install), names(skipped))
	}
	// The agents setting narrows it.
	raw, _ := json.Marshal(api.ConfigPutParams{Name: "user", Content: "agents = [\"codex\"]\n"})
	if _, err := s.configPut(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	install, skipped = s.agentsToInstall(set)
	if names(install) != "codex" || names(skipped) != "agy,claude,opencode,pi" {
		t.Fatalf("with agents = [codex]: install %s, skipped %s", names(install), names(skipped))
	}
}

// The console seals keys and providers over HTTP: admin only, cross-origin
// cookie requests refused, and the key never comes back. A provider's key is
// swapped in only toward its own base URL's host.
func TestHTTPAuthSetAndRemove(t *testing.T) {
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
	do := func(secret, method, path, body string, hdr ...string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, ts.URL+path, strings.NewReader(body))
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var b strings.Builder
		_, _ = io.Copy(&b, r.Body)
		return r.StatusCode, b.String()
	}
	const orKey = "sk-or-v1-realsecret1234567890"
	provider := `{"name":"openrouter","kind":"provider","protocol":"openai","base_url":"https://openrouter.ai/api/v1","api_key":"` + orKey + `"}`

	if code, _ := do(reader, "POST", "/v1/auth", provider); code != http.StatusForbidden {
		t.Fatalf("non-admin POST = %d, want 403", code)
	}
	if code, body := do("", "POST", "/v1/auth", provider, "Cookie", sessionCookieName+"=x", "Origin", "https://evil.example"); code != http.StatusForbidden || !strings.Contains(body, "origin_forbidden") {
		t.Fatalf("cross-origin cookie POST = %d %s, want 403 origin_forbidden", code, body)
	}
	for name, body := range map[string]string{
		"empty":     ``,
		"http":      `{"name":"x","kind":"provider","protocol":"openai","base_url":"http://openrouter.ai","api_key":"sk-1234567890"}`,
		"protocol":  `{"name":"x","kind":"provider","protocol":"grpc","base_url":"https://openrouter.ai","api_key":"sk-1234567890"}`,
		"short key": `{"name":"claude","api_key":"short"}`,
		"adapter":   `{"name":"nosuchagent","api_key":"sk-1234567890"}`,
		"kind":      `{"name":"claude","kind":"oauth","api_key":"sk-1234567890"}`,
	} {
		if code, b := do(admin, "POST", "/v1/auth", body); code != http.StatusBadRequest {
			t.Errorf("%s: POST = %d %s, want 400", name, code, b)
		}
	}

	code, body := do(admin, "POST", "/v1/auth", provider)
	if code != http.StatusOK || strings.Contains(body, "realsecret") || !strings.Contains(body, `"provider/openrouter"`) {
		t.Fatalf("POST provider = %d %s", code, body)
	}
	if code, body := do(admin, "POST", "/v1/auth", `{"name":"claude","api_key":"sk-ant-realsecret1234567890"}`); code != http.StatusOK || !strings.Contains(body, `"api_key"`) {
		t.Fatalf("POST claude key = %d %s", code, body)
	}
	_, status := do(admin, "GET", "/v1/auth/status", "")
	if strings.Contains(status, "realsecret") || !strings.Contains(status, `"provider/openrouter"`) || !strings.Contains(status, `"openrouter.ai"`) {
		t.Fatalf("status: %s", status)
	}

	logins, err := s.authLogins()
	if err != nil {
		t.Fatal(err)
	}
	var or *keys.Login
	for i := range logins {
		if logins[i].Name == "default:provider/openrouter" {
			or = &logins[i]
		}
	}
	if or == nil || len(or.Hosts) != 1 || or.Hosts[0] != "openrouter.ai" {
		t.Fatalf("provider login: %+v", or)
	}
	if !or.ForTarget("openrouter.ai", "443") {
		t.Error("the provider's key isn't swapped toward its own host")
	}
	for _, host := range []string{"api.openai.com", "api.anthropic.com", "evil-openrouter.ai", "openrouter.ai.evil.io"} {
		if or.ForTarget(host, "443") {
			t.Errorf("the provider's key would be swapped toward %s", host)
		}
	}

	if code, _ := do(admin, "DELETE", "/v1/auth?kind=provider", ""); code != http.StatusBadRequest {
		t.Errorf("DELETE without name = %d, want 400", code)
	}
	if code, _ := do(admin, "DELETE", "/v1/auth?name=openrouter&kind=bogus", ""); code != http.StatusBadRequest {
		t.Errorf("DELETE bad kind = %d, want 400", code)
	}
	if code, _ := do(reader, "DELETE", "/v1/auth?name=openrouter&kind=provider", ""); code != http.StatusForbidden {
		t.Errorf("non-admin DELETE = %d, want 403", code)
	}
	if code, body := do(admin, "DELETE", "/v1/auth?name=openrouter&kind=provider", ""); code != http.StatusOK {
		t.Fatalf("DELETE provider = %d %s", code, body)
	}
	if _, status := do(admin, "GET", "/v1/auth/status", ""); strings.Contains(status, "provider/openrouter") {
		t.Fatalf("provider still listed: %s", status)
	}
	logins, _ = s.authLogins()
	for _, l := range logins {
		if l.Name == "provider/openrouter" {
			t.Fatal("provider login still in the proxy table")
		}
	}
}

func TestHTTPProviderPresets(t *testing.T) {
	s := newTestServer(t)
	raw, _ := json.Marshal(api.TokenCreateParams{Name: "preset-test", Scopes: []string{"admin"}})
	result, err := s.tokenCreate(t.Context(), raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	token := result.(api.TokenCreateResult).Secret
	handler := s.HTTPHandler()
	request := func(method, path, body string, want int) string {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, "http://localhost"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, want, rec.Body)
		}
		return rec.Body.String()
	}

	catalog := request(http.MethodGet, "/v1/auth/provider-presets", "", http.StatusOK)
	rpcCatalog, err := s.apiMux()[api.ProviderPresets](t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(rpcCatalog)
	if err != nil || strings.TrimSpace(catalog) != string(encoded) {
		t.Fatalf("REST and RPC catalogs differ: %s vs %s (%v)", catalog, encoded, err)
	}

	set := agents.Builtin()
	cases := []struct {
		name, agent, overrides, protocol, baseURL, header string
	}{
		{"openrouter", "claude", `,"protocol":"anthropic","base_url":"https://openrouter.ai/api"`, "anthropic", "https://openrouter.ai/api", "X-Api-Key"},
		{"deepseek", "codex", `,"protocol":"openai","base_url":"https://api.deepseek.com/v1"`, "openai", "https://api.deepseek.com/v1", ""},
		{"openrouter-anthropic", "claude", "", "anthropic", "https://openrouter.ai/api", "X-Api-Key"},
		{"openrouter-openai", "codex", "", "openai", "https://openrouter.ai/api/v1", ""},
		{"deepseek-anthropic", "claude", "", "anthropic", "https://api.deepseek.com/anthropic", "X-Api-Key"},
		{"deepseek-openai", "codex", "", "openai", "https://api.deepseek.com/v1", ""},
		{"vercel", "codex", `,"protocol":"openai","base_url":"https://example.com/v1","header":"X-Gateway-Key"`, "openai", "https://example.com/v1", "X-Gateway-Key"},
	}
	const dummyKey = "dummy-provider-secret-123456"
	for _, test := range cases {
		body := `{"kind":"provider","name":"` + test.name + `","api_key":"` + dummyKey + `"` + test.overrides + `}`
		response := request(http.MethodPost, "/v1/auth", body, http.StatusOK)
		if strings.Contains(response, dummyKey) {
			t.Fatal("sealed key leaked in response")
		}
	}
	// A later seal must leave both protocol variants and legacy providers usable.
	for _, test := range cases {
		rec, placeholder, err := s.checkProvider("default", test.agent, test.name, "", set)
		if err != nil {
			t.Errorf("%s: %v", test.name, err)
			continue
		}
		if rec.Protocol != test.protocol || rec.BaseURL != test.baseURL || rec.Header != test.header ||
			!keys.IsPlaceholder(placeholder) || placeholder == dummyKey {
			t.Errorf("%s has unexpected provider settings: %+v", test.name, rec)
		}
	}
	request(http.MethodPost, "/v1/auth", `{"kind":"provider","name":"unknown","api_key":"dummy-provider-secret-123456"}`, http.StatusBadRequest)
	request(http.MethodPost, "/v1/auth", `{"kind":"provider","name":"deepseek-openai","base_url":"http://example.com","api_key":"dummy-provider-secret-123456"}`, http.StatusBadRequest)
}

// TestHTTPOAuthWizard drives both host-side OAuth flows through the web
// console's routes: a Device Flow that hutchd polls on its own, and a PKCE
// login that survives a bad paste. No token ever appears in a response.
func TestHTTPOAuthWizard(t *testing.T) {
	var approved atomic.Bool
	prov := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/device":
			json.NewEncoder(w).Encode(map[string]any{
				"device_code": "dev-1", "user_code": "WXYZ-9876",
				"verification_uri": "https://github.com/login/device",
				"expires_in":       60, "interval": 1,
			})
		case "/token":
			f := tokenRequest(r)
			if f["grant_type"] == "authorization_code" {
				if f["code"] != "abc123" {
					w.WriteHeader(http.StatusBadRequest)
					json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
					return
				}
				json.NewEncoder(w).Encode(map[string]any{
					"access_token": "pkce_real_access_1234567890", "refresh_token": "pkce_real_refresh_1234567890", "expires_in": 7200,
				})
				return
			}
			if !approved.Load() {
				json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": "gho_realdevicetoken1234567890", "token_type": "bearer"})
		}
	}))
	defer prov.Close()

	s := newTestServer(t)
	s.authHTTPClient = prov.Client()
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
	do := func(secret, method, path, body string, hdr ...string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, ts.URL+path, strings.NewReader(body))
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var b strings.Builder
		_, _ = io.Copy(&b, r.Body)
		seen.WriteString(b.String())
		return r.StatusCode, b.String()
	}
	var start api.AuthOAuthStartResult
	begin := func(body string) {
		t.Helper()
		code, b := do(admin, "POST", "/v1/auth/oauth", body)
		if code != http.StatusOK {
			t.Fatalf("POST /v1/auth/oauth = %d %s", code, b)
		}
		start = api.AuthOAuthStartResult{}
		json.Unmarshal([]byte(b), &start)
	}
	device := `{"adapter":"gh","flow":"device","client_id":"cid","device_url":"` + prov.URL + `/device","token_url":"` + prov.URL + `/token"}`

	// gh is a login, not an agent, but the wizard offers it with its flow.
	if code, b := do(admin, "GET", "/v1/auth/oauth", ""); code != http.StatusOK || !strings.Contains(b, `{"name":"gh","agent":false,"flow":"device"}`) {
		t.Fatalf("GET /v1/auth/oauth = %d %s", code, b)
	}
	if code, _ := do(reader, "POST", "/v1/auth/oauth", device); code != http.StatusForbidden {
		t.Fatalf("non-admin start = %d, want 403", code)
	}
	if code, b := do("", "POST", "/v1/auth/oauth", device, "Cookie", sessionCookieName+"=x", "Origin", "https://evil.example"); code != http.StatusForbidden || !strings.Contains(b, "origin_forbidden") {
		t.Fatalf("cross-origin cookie start = %d %s", code, b)
	}
	for name, body := range map[string]string{
		"empty":     ``,
		"adapter":   `{"adapter":"nosuch"}`,
		"no oauth":  `{"adapter":"pi"}`,
		"profile":   `{"adapter":"claude","profile":"../x"}`,
		"gh in one": `{"adapter":"gh","profile":"default"}`,
		"flow":      `{"adapter":"gh","flow":"implicit"}`,
		"pkce url":  `{"adapter":"claude","flow":"pkce","client_id":"c","auth_url":"http://evil.example/a","token_url":"https://x/t"}`,
	} {
		if code, b := do(admin, "POST", "/v1/auth/oauth", body); code != http.StatusBadRequest {
			t.Errorf("%s: start = %d %s, want 400", name, code, b)
		}
	}

	// Device Flow: pending until approved, then sealed by hutchd's poller.
	begin(device)
	if start.Flow != "device" || start.UserCode != "WXYZ-9876" {
		t.Fatalf("device start = %+v", start)
	}
	if code, b := do(admin, "POST", "/v1/auth/oauth/"+start.SessionID+"/complete", `{"callback_url":"x"}`); code != http.StatusBadRequest {
		t.Fatalf("complete on a device login = %d %s, want 400", code, b)
	}
	raw, _ := json.Marshal(api.AuthOAuthCompleteParams{SessionID: start.SessionID})
	if _, err := s.authOAuthComplete(t.Context(), raw, nil); err == nil {
		t.Fatal("the RPC completed a login the web poller owns")
	}
	if code, b := do(admin, "GET", "/v1/auth/oauth/"+start.SessionID, ""); code != http.StatusOK || !strings.Contains(b, `"pending"`) {
		t.Fatalf("status before approval = %d %s", code, b)
	}
	newFakeGitHub(t).users["gho_realdevicetoken1234567890"] = `{"id":11,"login":"alice"}`
	approved.Store(true)
	var st oauthStatus
	for deadline := time.Now().Add(10 * time.Second); ; {
		code, b := do(admin, "GET", "/v1/auth/oauth/"+start.SessionID, "")
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, b)
		}
		st = oauthStatus{}
		json.Unmarshal([]byte(b), &st)
		if st.State != "pending" || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if st.State != "done" || st.Entry == nil || st.Entry.Name != "gh" || st.Entry.Account != "alice" || st.Entry.Profile != "" {
		t.Fatalf("device outcome = %+v", st)
	}
	if code, _ := do(admin, "GET", "/v1/auth/oauth/"+start.SessionID, ""); code != http.StatusNotFound {
		t.Fatalf("outcome reported twice: %d", code)
	}

	// Cancel stops a pending Device Flow.
	approved.Store(false)
	begin(device)
	if code, b := do(admin, "DELETE", "/v1/auth/oauth/"+start.SessionID, ""); code != http.StatusOK || !strings.Contains(b, "true") {
		t.Fatalf("cancel = %d %s", code, b)
	}
	if code, _ := do(admin, "GET", "/v1/auth/oauth/"+start.SessionID, ""); code != http.StatusNotFound {
		t.Fatalf("status after cancel = %d, want 404", code)
	}

	// PKCE into the work profile: a wrong state is refused and the login stays
	// open for a retry.
	if code, b := do(admin, "POST", "/v1/credential-profiles", `{"name":"work"}`); code != http.StatusCreated {
		t.Fatalf("create work = %d %s", code, b)
	}
	begin(`{"adapter":"claude","profile":"work","flow":"pkce","client_id":"cid","auth_url":"` + prov.URL + `/authorize","token_url":"` + prov.URL + `/token","redirect_uri":"http://127.0.0.1:9999/cb"}`)
	if start.Flow != "pkce" || !strings.HasPrefix(start.AuthorizeURL, prov.URL+"/authorize?") {
		t.Fatalf("pkce start = %+v", start)
	}
	s.mu.Lock()
	state := s.oauthSessions[start.SessionID].pkceSess.State
	s.mu.Unlock()
	if code, b := do(admin, "POST", "/v1/auth/oauth/"+start.SessionID+"/complete", `{"callback_url":"http://127.0.0.1:9999/cb?code=abc123&state=forged"}`); code != http.StatusBadRequest {
		t.Fatalf("forged state = %d %s, want 400", code, b)
	}
	code, b := do(admin, "POST", "/v1/auth/oauth/"+start.SessionID+"/complete", `{"callback_url":"http://127.0.0.1:9999/cb?code=abc123&state=`+state+`"}`)
	if code != http.StatusOK || !strings.Contains(b, `"profile":"work"`) {
		t.Fatalf("pkce complete = %d %s", code, b)
	}
	if code, _ := do(admin, "POST", "/v1/auth/oauth/"+start.SessionID+"/complete", `{"callback_url":"abc123"}`); code != http.StatusNotFound {
		t.Fatalf("second complete = %d, want 404", code)
	}

	var def, work api.AuthStatusResult
	_, status := do(admin, "GET", "/v1/auth/status", "")
	json.Unmarshal([]byte(status), &def)
	_, workStatus := do(admin, "GET", "/v1/credential-profiles/work/auth/status", "")
	json.Unmarshal([]byte(workStatus), &work)
	health := func(st api.AuthStatusResult, name string) string {
		for _, e := range st.Entries {
			if e.Name == name {
				return e.Health
			}
		}
		return ""
	}
	if def.Profile != "default" || health(def, "gh") != "" || health(def, "claude") != auth.HealthMissing ||
		work.Profile != "work" || health(work, "claude") != auth.HealthValid || health(work, "gh") != "" {
		t.Fatalf("status: default %s, work %s", status, workStatus)
	}
	for _, secret := range []string{"realdevicetoken", "pkce_real_access", "pkce_real_refresh"} {
		if strings.Contains(seen.String(), secret) {
			t.Fatalf("a response leaked %q", secret)
		}
	}
}

// TestClaudeHostLogin logs Claude in from hutchd, as the console's "Log in"
// and `hutch login claude` do: Claude Code's sign-in link, the pasted
// code#state, a JSON token request like Claude Code's own, then the login
// files Claude Code expects, which boxes get with placeholders only.
func TestClaudeHostLogin(t *testing.T) {
	var got map[string]string
	prov := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/oauth/token":
			got = tokenRequest(r)
			got["content-type"] = r.Header.Get("Content-Type")
			json.NewEncoder(w).Encode(map[string]any{
				"access_token": "sk-ant-oat01-realaccess1234567890", "refresh_token": "sk-ant-ort01-realrefresh1234567890",
				"expires_in": 28800, "token_type": "Bearer",
				"scope":        "user:inference user:profile user:sessions:claude_code",
				"account":      map[string]any{"uuid": "acct-1", "email_address": "ada@example.com"},
				"organization": map[string]any{"uuid": "org-1", "name": "Ada's Org"},
			})
		case "/api/oauth/profile":
			if r.Header.Get("Authorization") != "Bearer sk-ant-oat01-realaccess1234567890" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"account":      map[string]any{"uuid": "acct-1", "email": "ada@example.com", "display_name": "Ada", "full_name": "Ada Lovelace"},
				"organization": map[string]any{"uuid": "org-1", "name": "Ada's Org", "organization_type": "claude_max", "rate_limit_tier": "default_claude_max_20x", "billing_type": "stripe_subscription", "has_extra_usage_enabled": false},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer prov.Close()
	defer func(u string) { claudeProfileURL = u }(claudeProfileURL)
	claudeProfileURL = prov.URL + "/api/oauth/profile"

	s := newTestServer(t)
	s.authHTTPClient = prov.Client()
	// Sign in after sealing a key. Both credentials stay in the profile.
	raw, _ := json.Marshal(api.AuthSetParams{Name: "claude", APIKey: "sk-ant-api03-oldkey1234567890"})
	if _, err := s.authSet(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	// Only the token endpoint is overridden: everything else is claude.toml's.
	sess, start, err := s.startOAuth(t.Context(), api.AuthOAuthStartParams{Adapter: "claude", TokenURL: prov.URL + "/v1/oauth/token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.addOAuthSession(sess); err != nil {
		t.Fatal(err)
	}
	link, _ := url.Parse(start.AuthorizeURL)
	q := link.Query()
	if start.Flow != "pkce" || link.Host != "claude.com" || link.Path != "/cai/oauth/authorize" ||
		q.Get("client_id") != "9d1c250a-e61b-44d9-88ed-5944d1962f5e" || q.Get("code") != "true" ||
		q.Get("redirect_uri") != "https://platform.claude.com/oauth/code/callback" || q.Get("code_challenge_method") != "S256" ||
		!strings.Contains(q.Get("scope"), "user:inference") || q.Get("state") == "" {
		t.Fatalf("sign-in link = %s", start.AuthorizeURL)
	}
	// Anthropic's page shows code#state to paste back.
	raw, _ = json.Marshal(api.AuthOAuthCompleteParams{SessionID: start.SessionID, CallbackURL: "the-code#" + q.Get("state")})
	entryAny, err := s.authOAuthComplete(t.Context(), raw, nil)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got["content-type"] != "application/json" || got["grant_type"] != "authorization_code" || got["code"] != "the-code" ||
		got["state"] != q.Get("state") || got["code_verifier"] == "" || got["client_id"] != "9d1c250a-e61b-44d9-88ed-5944d1962f5e" ||
		got["redirect_uri"] != "https://platform.claude.com/oauth/code/callback" {
		t.Fatalf("token request = %v", got)
	}
	if e := entryAny.(api.AuthEntry); e.Name != "claude" || e.Kind != "oauth" {
		t.Fatalf("entry = %+v", e)
	}

	// The stored login is Claude Code's own files.
	p, err := s.store.layerPart(loginFilesPart(defaultProfile, "claude"))
	if err != nil {
		t.Fatal(err)
	}
	var files []guestproto.File
	json.Unmarshal(p.content, &files)
	byPath := map[string]map[string]any{}
	for _, f := range files {
		var m map[string]any
		json.Unmarshal(f.Data, &m)
		byPath[f.Path] = m
		if !f.Merge || f.Mode != 0o600 {
			t.Fatalf("%s: merge=%v mode=%o", f.Path, f.Merge, f.Mode)
		}
	}
	creds, _ := byPath["~/.claude/.credentials.json"]["claudeAiOauth"].(map[string]any)
	acct, _ := byPath["~/.claude.json"]["oauthAccount"].(map[string]any)
	if creds["accessToken"] != "sk-ant-oat01-realaccess1234567890" || creds["subscriptionType"] != "max" ||
		creds["rateLimitTier"] != "default_claude_max_20x" || creds["accountUuid"] != "acct-1" || creds["expiresAt"] == nil ||
		len(creds["scopes"].([]any)) != 3 {
		t.Fatalf("claudeAiOauth = %v", creds)
	}
	if acct["emailAddress"] != "ada@example.com" || acct["organizationName"] != "Ada's Org" || acct["displayName"] != "Ada" ||
		acct["organizationType"] != "claude_max" || acct["profileFetchedAt"] == nil {
		t.Fatalf("oauthAccount = %v", acct)
	}

	// Boxes get the active sign-in as placeholders.
	boxFiles, err := s.boxFiles([]string{"default:claude"})
	if err != nil {
		t.Fatal(err)
	}
	all, _ := json.Marshal(boxFiles)
	for _, f := range boxFiles {
		all = append(all, f.Data...)
	}
	if strings.Contains(string(all), "realaccess") || strings.Contains(string(all), "realrefresh") || !strings.Contains(string(all), "accessToken") {
		t.Fatalf("box files = %s", all)
	}
	st, _ := s.authStatus(t.Context(), nil, nil)
	stJSON, _ := json.Marshal(st)
	var claude []api.AuthEntry
	for _, e := range st.(api.AuthStatusResult).Entries {
		if e.Name == "claude" {
			claude = append(claude, e)
		}
	}
	if len(claude) != 2 || claude[0].Kind != "api_key" || claude[0].Active ||
		claude[1].Kind != "oauth" || !claude[1].Active || strings.Contains(string(stJSON), "real") {
		t.Fatalf("status after login = %s", stJSON)
	}
	if env, err := s.authEnvForBox([]string{"default:claude"}); err != nil || len(env) != 0 {
		t.Fatalf("API key environment after login = %v, %v", env, err)
	}
}

// fakeJWT is an unsigned JWT with these claims, as OpenAI's tokens look.
func fakeJWT(claims map[string]any) string {
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	return enc(map[string]any{"alg": "RS256", "typ": "JWT"}) + "." + enc(claims) + ".c2lnbmF0dXJlLXJlYWxzZWNyZXQtMTIzNDU2Nzg5MA"
}

// TestCodexHostLogin logs Codex in from hutchd: Codex's own sign-in link, the
// pasted address its local listener would have got, a standard form token
// request, then the ~/.codex/auth.json Codex expects, placeholders in boxes.
func TestCodexHostLogin(t *testing.T) {
	idToken := fakeJWT(map[string]any{"email": "ada@example.com", "exp": time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-codex-1", "chatgpt_plan_type": "plus"}})
	access := fakeJWT(map[string]any{"exp": time.Now().Add(10 * 24 * time.Hour).Unix(), "sub": "user-1"})
	var got map[string]string
	polls := 0
	prov := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Host != "auth.openai.com" {
			w.WriteHeader(http.StatusMisdirectedRequest)
			return
		}
		req := tokenRequest(r)
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			if req["client_id"] != "app_EMoamEEZ73f0CkXaXp7hrann" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"device_auth_id": "deviceauth_1", "user_code": "ABCD-12345", "interval": "1",
				"expires_at": time.Now().Add(15 * time.Minute).Format(time.RFC3339)})
		case "/api/accounts/deviceauth/token":
			if req["device_auth_id"] != "deviceauth_1" || req["user_code"] != "ABCD-12345" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if polls++; polls == 1 { // not approved yet
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "deviceauth_authorization_pending"}})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"authorization_code": "the-code", "code_challenge": "ch", "code_verifier": "the-verifier"})
		case "/oauth/token":
			got = req
			got["content-type"] = r.Header.Get("Content-Type")
			json.NewEncoder(w).Encode(map[string]any{"id_token": idToken, "access_token": access, "refresh_token": "rt_realrefresh1234567890abcdef", "token_type": "Bearer", "expires_in": 864000})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer prov.Close()
	s := newTestServer(t)
	// codex.toml's own URLs, answered by the fake.
	tr := prov.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.ServerName = "example.com"
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, prov.Listener.Addr().String())
	}
	s.authHTTPClient = &http.Client{Transport: tr}

	sess, start, err := s.startOAuth(t.Context(), api.AuthOAuthStartParams{Adapter: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.addOAuthSession(sess); err != nil {
		t.Fatal(err)
	}
	if start.Flow != "device" || start.UserCode != "ABCD-12345" || start.VerificationURI != "https://auth.openai.com/codex/device" {
		t.Fatalf("start = %+v", start)
	}
	// Completing waits for approval, then exchanges the code OpenAI hands back.
	raw, _ := json.Marshal(api.AuthOAuthCompleteParams{SessionID: start.SessionID})
	if _, err := s.authOAuthComplete(t.Context(), raw, nil); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if polls != 2 || !strings.Contains(got["content-type"], "form") || got["grant_type"] != "authorization_code" || got["code"] != "the-code" ||
		got["code_verifier"] != "the-verifier" || got["client_id"] != "app_EMoamEEZ73f0CkXaXp7hrann" ||
		got["redirect_uri"] != "https://auth.openai.com/deviceauth/callback" {
		t.Fatalf("polls = %d, token request = %v", polls, got)
	}

	p, err := s.store.layerPart(loginFilesPart(defaultProfile, "codex"))
	if err != nil {
		t.Fatal(err)
	}
	var files []guestproto.File
	json.Unmarshal(p.content, &files)
	if len(files) != 1 || files[0].Path != "~/.codex/auth.json" || files[0].Merge {
		t.Fatalf("files = %+v", files)
	}
	var authJSON struct {
		Mode   string `json:"auth_mode"`
		Tokens struct {
			ID, Access, Refresh, Account string
			Provenance                   map[string]string `json:"oauth_provenance"`
		} `json:"tokens"`
	}
	json.Unmarshal(files[0].Data, &authJSON)
	var whole map[string]any
	json.Unmarshal(files[0].Data, &whole)
	tk, _ := whole["tokens"].(map[string]any)
	if authJSON.Mode != "chatgpt" || tk["account_id"] != "acct-codex-1" || tk["refresh_token"] != "rt_realrefresh1234567890abcdef" ||
		tk["id_token"] != idToken || authJSON.Tokens.Provenance["client_id"] != "app_EMoamEEZ73f0CkXaXp7hrann" {
		t.Fatalf("auth.json = %s", files[0].Data)
	}

	// Boxes get placeholders; the ID token's placeholder keeps the claims Codex reads.
	boxFiles, err := s.boxFiles([]string{"default:codex"})
	if err != nil {
		t.Fatal(err)
	}
	var boxed map[string]any
	for _, f := range boxFiles {
		if f.Path == "~/.codex/auth.json" {
			json.Unmarshal(f.Data, &boxed)
		}
	}
	bt, _ := boxed["tokens"].(map[string]any)
	bid, _ := bt["id_token"].(string)
	if bt == nil || strings.Contains(fmt.Sprint(boxed), "realrefresh") || strings.Contains(bid, "realsecret") || bid == idToken ||
		chatGPTAccountID(bid) != "acct-codex-1" {
		t.Fatalf("box auth.json = %v", boxed)
	}
}

// TestAgyHostLogin logs agy in from hutchd with Google PKCE + client_secret,
// verifies the stored ~/.gemini/antigravity-cli/antigravity-oauth-token file,
// checks that boxes get placeholders only and clear modelProvider, and confirms
// switching back to an API key sets modelProvider = "gemini" and GEMINI_API_KEY.
func TestAgyHostLogin(t *testing.T) {
	idToken := fakeJWT(map[string]any{"email": "ada@example.com", "exp": time.Now().Add(time.Hour).Unix()})
	var got map[string]string
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/token" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		got = tokenRequest(r)
		got["content-type"] = r.Header.Get("Content-Type")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.realaccess1234567890abcdef",
			"refresh_token": "1//realrefresh1234567890abcdef",
			"id_token":      idToken,
			"token_type":    "Bearer",
			"expires_in":    3599,
		})
	}))
	defer prov.Close()

	s := newTestServer(t)
	s.authHTTPClient = prov.Client()

	// Start with an API key: boxes get GEMINI_API_KEY placeholder and modelProvider = "gemini".
	raw, _ := json.Marshal(api.AuthSetParams{Name: "agy", APIKey: "AIzaSyRealKey1234567890abcdef"})
	if _, err := s.authSet(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	apiBoxFiles, err := s.boxFiles([]string{"default:agy"})
	if err != nil {
		t.Fatal(err)
	}
	var gotSettings map[string]any
	for _, f := range apiBoxFiles {
		if f.Path == "~/.gemini/antigravity-cli/settings.json" && f.Merge {
			json.Unmarshal(f.Data, &gotSettings)
		}
	}
	if gotSettings["modelProvider"] != "gemini" {
		t.Fatalf("API key mode settings = %v, want modelProvider=gemini", gotSettings)
	}
	apiEnv, err := s.authEnvForBox([]string{"default:agy"})
	if err != nil || len(apiEnv) != 1 || !strings.HasPrefix(apiEnv[0], "GEMINI_API_KEY=") || strings.Contains(apiEnv[0], "AIzaSyRealKey") {
		t.Fatalf("API key env = %v err=%v", apiEnv, err)
	}

	// Now sign in with Google OAuth (only token_url overridden for the test server).
	sess, start, err := s.startOAuth(t.Context(), api.AuthOAuthStartParams{Adapter: "agy", TokenURL: prov.URL + "/token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.addOAuthSession(sess); err != nil {
		t.Fatal(err)
	}
	link, _ := url.Parse(start.AuthorizeURL)
	q := link.Query()
	if start.Flow != "pkce" || link.Host != "accounts.google.com" || link.Path != "/o/oauth2/auth" ||
		q.Get("client_id") != "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com" ||
		q.Get("redirect_uri") != "https://antigravity.google/oauth-callback" ||
		!strings.Contains(q.Get("scope"), "https://www.googleapis.com/auth/aicode") ||
		!strings.Contains(q.Get("scope"), "openid") ||
		q.Get("access_type") != "offline" || q.Get("prompt") != "consent" ||
		q.Get("code_challenge_method") != "S256" || q.Get("state") == "" {
		t.Fatalf("sign-in link = %s", start.AuthorizeURL)
	}

	raw, _ = json.Marshal(api.AuthOAuthCompleteParams{SessionID: start.SessionID, CallbackURL: "https://antigravity.google/oauth-callback?code=the-google-code&state=" + q.Get("state")})
	entryAny, err := s.authOAuthComplete(t.Context(), raw, nil)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if !strings.Contains(got["content-type"], "form") || got["grant_type"] != "authorization_code" ||
		got["code"] != "the-google-code" || got["code_verifier"] == "" ||
		got["client_id"] != "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com" ||
		got["client_secret"] != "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" ||
		got["redirect_uri"] != "https://antigravity.google/oauth-callback" {
		t.Fatalf("token request = %v", got)
	}
	if e := entryAny.(api.AuthEntry); e.Name != "agy" || e.Kind != "oauth" {
		t.Fatalf("entry = %+v", e)
	}

	// Stored login is agy's antigravity-oauth-token file with real tokens.
	p, err := s.store.layerPart(loginFilesPart(defaultProfile, "agy"))
	if err != nil {
		t.Fatal(err)
	}
	var files []guestproto.File
	json.Unmarshal(p.content, &files)
	if len(files) != 1 || files[0].Path != "~/.gemini/antigravity-cli/antigravity-oauth-token" || files[0].Mode != 0o600 {
		t.Fatalf("files = %+v", files)
	}
	var stored map[string]any
	json.Unmarshal(files[0].Data, &stored)
	tokObj, _ := stored["token"].(map[string]any)
	if stored["auth_method"] != "consumer" || stored["id_token_email"] != "ada@example.com" ||
		tokObj["access_token"] != "ya29.realaccess1234567890abcdef" || tokObj["refresh_token"] != "1//realrefresh1234567890abcdef" ||
		tokObj["token_type"] != "Bearer" || tokObj["expiry"] == nil {
		t.Fatalf("stored token = %s", files[0].Data)
	}

	// Boxes get placeholders only and settings.json clears modelProvider.
	boxFiles, err := s.boxFiles([]string{"default:agy"})
	if err != nil {
		t.Fatal(err)
	}
	var boxedTok map[string]any
	gotSettings = nil
	for _, f := range boxFiles {
		switch f.Path {
		case "~/.gemini/antigravity-cli/antigravity-oauth-token":
			json.Unmarshal(f.Data, &boxedTok)
		case "~/.gemini/antigravity-cli/settings.json":
			json.Unmarshal(f.Data, &gotSettings)
		}
	}
	bt, _ := boxedTok["token"].(map[string]any)
	if bt == nil || boxedTok["auth_method"] != "consumer" ||
		strings.Contains(fmt.Sprint(boxedTok), "realaccess") || strings.Contains(fmt.Sprint(boxedTok), "realrefresh") ||
		bt["access_token"] == "" || bt["refresh_token"] == "" {
		t.Fatalf("box token = %v", boxedTok)
	}
	if gotSettings["modelProvider"] != "" {
		t.Fatalf("OAuth mode settings = %v, want empty modelProvider", gotSettings)
	}
	// The stored key is inactive, so it is absent from the box environment.
	if envAfter, _ := s.authEnvForBox([]string{"default:agy"}); len(envAfter) != 0 {
		t.Fatalf("expected API key env cleared after OAuth login, got %v", envAfter)
	}
}

// Sign-in endpoints a request names are reached only on public addresses, so
// the OAuth routes can't probe the machine or its network (audit 2026-12-09 S13).
func TestOAuthEndpointsPublicOnly(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("hutchd reached a loopback endpoint")
	}))
	defer local.Close()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = s.startOAuth(t.Context(), api.AuthOAuthStartParams{Adapter: "gh", Flow: "device", ClientID: "c",
		DeviceURL: local.URL + "/device", TokenURL: local.URL + "/token"})
	if err == nil || !strings.Contains(err.Error(), "not reachable") {
		t.Fatalf("err = %v; want the loopback endpoint refused", err)
	}
}

// An agent's thread doesn't see another agent's API-key variables from
// /etc/hutch/env (OpenCode's ANTHROPIC_API_KEY would stop Claude Code at "use
// this key?"), but keeps its own (MOU-103).
func TestForeignAuthEnv(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	for _, p := range []api.AuthSetParams{{Name: "opencode", APIKey: "sk-ant-api03-real-opencode-secret-1"}} {
		raw, _ := json.Marshal(p)
		if _, err := s.authSet(ctx, raw, nil); err != nil {
			t.Fatalf("authSet %s: %v", p.Name, err)
		}
	}
	set := agents.Builtin()
	all := []string{"default:*"}
	if got, err := s.foreignAuthEnv(all, "claude", set); err != nil || !slices.Equal(got, []string{"ANTHROPIC_API_KEY"}) {
		t.Fatalf("claude: %q %v", got, err)
	}
	if got, _ := s.foreignAuthEnv(all, "opencode", set); len(got) != 0 {
		t.Fatalf("opencode keeps its own key: %q", got)
	}
	raw, _ := json.Marshal(api.AuthSetParams{Name: "claude", APIKey: "sk-ant-api03-real-claude-secret-2"})
	if _, err := s.authSet(ctx, raw, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.foreignAuthEnv(all, "claude", set); len(got) != 0 {
		t.Fatalf("claude's own API key stays: %q", got)
	}
}

// hutch run --provider: the headless command gets the provider's environment and
// arguments as a thread's does, without other agents' API-key variables (MOU-146).
func TestHeadlessArgvProvider(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	for _, p := range []api.AuthSetParams{
		{Name: "openrouter", Kind: "provider", Protocol: "openai", BaseURL: "https://openrouter.ai/api/v1", APIKey: "sk-or-v1-realsecret1234567890"},
		{Name: "opencode", APIKey: "sk-ant-api03-real-opencode-secret-1"},
	} {
		raw, _ := json.Marshal(p)
		if _, err := s.authSet(ctx, raw, nil); err != nil {
			t.Fatalf("authSet %s: %v", p.Name, err)
		}
	}
	if err := s.store.ensureWorker("w1", "w1"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("b1", []string{"default:*"}); err != nil {
		t.Fatal(err)
	}
	set := agents.Builtin()
	p := api.RunParams{ID: "b1", Agent: "codex", Prompt: "hi", Autonomy: agents.AutonomyFull, Model: "openai/gpt-4o-mini", Provider: "openrouter"}
	launch, err := s.threadProvider(ctx, p.ID, p.Agent, p.Provider, p.Model, set)
	if err != nil {
		t.Fatal(err)
	}
	argv, err := s.headlessArgv(p, set, launch)
	if err != nil {
		t.Fatal(err)
	}
	a := strings.Join(argv, " ")
	if !strings.HasPrefix(a, "env -u ANTHROPIC_API_KEY OPENAI_BASE_URL=https://openrouter.ai/api/v1 OPENAI_API_KEY=") ||
		!strings.Contains(a, " codex exec --json ") || !strings.Contains(a, `-c model_providers.hutch.base_url="https://openrouter.ai/api/v1"`) ||
		!strings.HasSuffix(a, " hi") || strings.Contains(a, "realsecret") {
		t.Fatalf("argv %q", argv)
	}
	plain, err := s.headlessArgv(api.RunParams{ID: "b1", Agent: "opencode", Prompt: "hi", Autonomy: agents.AutonomyFull}, set, providerLaunch{})
	if err != nil || plain[0] != "opencode" {
		t.Fatalf("opencode keeps its own key, no env wrapper: %q %v", plain, err)
	}
}

func TestCustomProviderRefusedBeforeBoxStarts(t *testing.T) {
	for _, tt := range []struct{ agent, message string }{
		{"agy", "agent agy can't use a custom provider"},
		{"pi", "pi requires --model with --provider; use a model ID in the provider's format"},
	} {
		t.Run(tt.agent, func(t *testing.T) {
			s := newTestServer(t)
			ctx := t.Context()
			raw, err := json.Marshal(api.ThreadParams{Box: "test", Agent: tt.agent, Provider: "openrouter"})
			if err != nil {
				t.Fatal(err)
			}
			assertRefused := func(err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), tt.message) {
					t.Fatalf("expected %s provider refusal, got %v", tt.agent, err)
				}
			}
			preflight := s.apiMux()[api.CheckProvider]
			_, err = preflight(ctx, raw, nil)
			assertRefused(err)

			_, status, err := s.createBoxWithThread(ctx, nil, createBoxHTTPRequest{
				Thread: &createThreadOpts{Agent: tt.agent, Provider: "openrouter"},
			})
			assertRefused(err)
			if status != http.StatusBadRequest {
				t.Fatalf("create status = %d", status)
			}

			mcp := &tokenMCPBackend{s: s, tok: &api.APIToken{Scopes: []string{"boxes:write", "run"}}}
			_, err = mcp.CreateBox(ctx, mcpserver.CreateBoxRequest{
				ID: "rejected", Thread: &mcpserver.CreateBoxThread{Agent: tt.agent, Provider: "openrouter"},
			})
			assertRefused(err)
			if err := s.store.ensureWorker("w1", "w1"); err != nil {
				t.Fatal(err)
			}
			if err := s.store.putBox(api.Box{ID: "test", Worker: "w1", State: api.BoxAsleep}); err != nil {
				t.Fatal(err)
			}
			_, err = s.threadNew(ctx, raw, nil)
			assertRefused(err)
			_, err = mcp.RunAgent(ctx, mcpserver.RunAgentRequest{Box: "test", Agent: tt.agent, Provider: "openrouter", Prompt: "hi"})
			assertRefused(err)
		})
	}
}

func TestMultiProviderSimultaneousAPIKeys(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Seal multiple provider slots for opencode and one for pi.
	seals := []struct {
		name   string
		key    string
		env    string
		host   string
		header string
	}{
		{"opencode:anthropic", "sk-ant-real-oc-11111111", "ANTHROPIC_API_KEY", "api.anthropic.com", "X-Api-Key"},
		{"opencode:openai", "sk-proj-real-oc-22222222", "OPENAI_API_KEY", "api.openai.com", ""},
		{"opencode:openrouter", "sk-or-real-oc-33333333", "OPENROUTER_API_KEY", "openrouter.ai", ""},
		{"opencode:gemini", "AIzaSy-real-oc-44444444", "GEMINI_API_KEY", "generativelanguage.googleapis.com", "X-Goog-Api-Key"},
		{"pi:xai", "xai-real-pi-55555555", "XAI_API_KEY", "api.x.ai", ""},
	}
	for _, tc := range seals {
		raw, _ := json.Marshal(api.AuthSetParams{Name: tc.name, Kind: "api_key", APIKey: tc.key})
		res, err := s.authSet(ctx, raw, nil)
		if err != nil {
			t.Fatalf("authSet %s: %v", tc.name, err)
		}
		entry := res.(api.AuthEntry)
		if entry.Env != tc.env || !slices.Equal(entry.Hosts, []string{tc.host}) {
			t.Fatalf("%s entry = env:%q hosts:%v, want env:%q hosts:[%s]", tc.name, entry.Env, entry.Hosts, tc.env, tc.host)
		}
	}

	// The wildcard grant "default:*" injects ALL enabled opencode & pi slots simultaneously.
	wildEnv, err := s.authEnvForBox([]string{"default:*"})
	if err != nil {
		t.Fatal(err)
	}
	joinedWild := strings.Join(wildEnv, "\n")
	for _, wantVar := range []string{"ANTHROPIC_API_KEY=", "OPENAI_API_KEY=", "OPENROUTER_API_KEY=", "GEMINI_API_KEY=", "XAI_API_KEY="} {
		if !strings.Contains(joinedWild, wantVar) {
			t.Errorf("wildcard box env missing %s:\n%s", wantVar, joinedWild)
		}
	}
	for _, secretTail := range []string{"11111111", "22222222", "33333333", "44444444", "55555555"} {
		if strings.Contains(joinedWild, secretTail) {
			t.Fatalf("real key leaked into box env: %s", joinedWild)
		}
	}

	// Scoped grant ["default:opencode"] gets only opencode's 4 slots, not pi:xai.
	ocEnv, err := s.authEnvForBox([]string{"default:opencode"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ocEnv) != 4 {
		t.Fatalf("opencode-granted env = %v, want 4 entries", ocEnv)
	}
	if claudeEnv, err := s.authEnvForBox([]string{"default:claude"}); err != nil || len(claudeEnv) != 0 {
		t.Fatalf("claude-granted env = %v (err=%v), want empty", claudeEnv, err)
	}

	// Each slot is registered in authLogins with its own isolated host (HUTCH-212).
	logins, err := s.authLogins()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]keys.Login{}
	for _, l := range logins {
		byName[l.Name] = l
	}
	for _, tc := range seals {
		l, ok := byName["default:auth/"+tc.name]
		if !ok {
			t.Fatalf("missing keys.Login for auth/%s", tc.name)
		}
		if !slices.Equal(l.Hosts, []string{tc.host}) {
			t.Errorf("login %s hosts = %v, want [%s]", l.Name, l.Hosts, tc.host)
		}
		wantAdapter := "default:" + strings.Split(tc.name, ":")[0]
		if l.Adapter != wantAdapter {
			t.Errorf("login %s adapter = %q, want %q", l.Name, l.Adapter, wantAdapter)
		}
	}

	// foreignAuthEnv keeps all opencode slots for opencode, and strips them for claude.
	set, _ := s.adapters()
	ocForeign, err := s.foreignAuthEnv([]string{"default:*"}, "opencode", set)
	if err != nil {
		t.Fatal(err)
	}
	for _, ownVar := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "OPENROUTER_API_KEY", "GEMINI_API_KEY"} {
		if slices.Contains(ocForeign, ownVar) {
			t.Errorf("opencode foreignAuthEnv stripped own var %s: %v", ownVar, ocForeign)
		}
	}
	claudeForeign, err := s.foreignAuthEnv([]string{"default:*"}, "claude", set)
	if err != nil {
		t.Fatal(err)
	}
	for _, foreignVar := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "OPENROUTER_API_KEY", "GEMINI_API_KEY", "XAI_API_KEY"} {
		if !slices.Contains(claudeForeign, foreignVar) {
			t.Errorf("claude foreignAuthEnv missed %s: %v", foreignVar, claudeForeign)
		}
	}

	// /v1/agents exposes declared api_keys slots for opencode and pi.
	rec := httptest.NewRecorder()
	s.httpListAgents(rec, httptest.NewRequest(http.MethodGet, "/v1/agents", nil), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/agents = %d %s", rec.Code, rec.Body.String())
	}
	var gotAgents []agentInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &gotAgents); err != nil {
		t.Fatal(err)
	}
	var ocInfo *agentInfo
	for i := range gotAgents {
		if gotAgents[i].Name == "opencode" {
			ocInfo = &gotAgents[i]
		}
	}
	if ocInfo == nil || !ocInfo.Authenticated || len(ocInfo.APIKeys) != 6 {
		t.Fatalf("opencode agentInfo = %+v, want authenticated with 6 api_keys slots", ocInfo)
	}
}

// Two agents' keys can share a variable (Codex's OPENAI_API_KEY and OpenCode's
// openai slot), and /etc/hutch/env is box-wide with the last line winning; a
// thread's launch sets its own agent's value, so each runs on its own key.
func TestOwnAuthEnvKeepsEachAgentOnItsOwnKey(t *testing.T) {
	ctx := t.Context()
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	placeholder := map[string]string{}
	for _, name := range []string{"codex", "opencode", "opencode:anthropic", "opencode:openai", "pi:openai", "agy", "opencode:gemini"} {
		raw, _ := json.Marshal(api.AuthSetParams{Name: name, Kind: "api_key", APIKey: "sk-real-" + strings.ReplaceAll(name, ":", "-") + "-00000000"})
		if _, err := s.authSet(ctx, raw, nil); err != nil {
			t.Fatalf("authSet %s: %v", name, err)
		}
		secs, err := s.authSecrets(defaultProfile, name)
		if err != nil || len(secs) == 0 || len(secs[0].Placeholders) == 0 {
			t.Fatalf("authSecrets %s = %v, %v", name, secs, err)
		}
		placeholder[name] = secs[0].Placeholders[0]
	}
	box, err := s.authEnvForBox([]string{"default:*"})
	if err != nil {
		t.Fatal(err)
	}
	// resolve is what a launched agent sees: the box's env, then its launch's
	// own lines, the later of each name winning.
	resolve := func(agent string) map[string]string {
		own, err := s.ownAuthEnv([]string{"default:*"}, agent)
		if err != nil {
			t.Fatal(err)
		}
		env := map[string]string{}
		for _, l := range append(slices.Clone(box), own...) {
			k, v, _ := strings.Cut(l, "=")
			env[k] = v
		}
		return env
	}
	for _, tc := range []struct{ agent, env, login string }{
		{"codex", "OPENAI_API_KEY", "codex"},
		{"opencode", "OPENAI_API_KEY", "opencode:openai"},
		{"pi", "OPENAI_API_KEY", "pi:openai"},
		{"agy", "GEMINI_API_KEY", "agy"},
		{"opencode", "GEMINI_API_KEY", "opencode:gemini"},
		{"opencode", "ANTHROPIC_API_KEY", "opencode:anthropic"}, // a declared slot beats the default key
	} {
		if got := resolve(tc.agent)[tc.env]; got != placeholder[tc.login] {
			t.Errorf("%s's %s = %q, want %s's %q", tc.agent, tc.env, got, tc.login, placeholder[tc.login])
		}
	}
	if own, _ := s.ownAuthEnv([]string{"default:opencode"}, "codex"); len(own) != 0 {
		t.Errorf("codex not granted, own env = %v, want none", own)
	}
}
