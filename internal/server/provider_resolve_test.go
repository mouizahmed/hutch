package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
)

func setKeys(t *testing.T, s *Server, names ...string) {
	t.Helper()
	for _, name := range names {
		raw, _ := json.Marshal(api.AuthSetParams{Name: name, APIKey: "sk-real-" + strings.ReplaceAll(name, ":", "-") + "-00000000"})
		if _, err := s.authSet(t.Context(), raw, nil); err != nil {
			t.Fatalf("authSet %s: %v", name, err)
		}
	}
}

func testBox(t *testing.T, s *Server, grants ...string) {
	t.Helper()
	if err := s.store.ensureWorker("w1", "w1"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "b1", Worker: "w1", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.setBoxCredentials("b1", grants); err != nil {
		t.Fatal(err)
	}
}

func providerPlaceholder(t *testing.T, s *Server, provider string) string {
	t.Helper()
	key, err := s.providerKey(defaultProfile, provider)
	if err != nil || len(key.Placeholders) == 0 {
		t.Fatalf("%s key = %+v, %v", provider, key, err)
	}
	return key.Placeholders[0]
}

// --provider names any provider: the agent's own path when it supports it, an
// endpoint when the provider has one in a protocol the agent speaks, else an
// error naming the providers it can use.
func TestResolveProvider(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	set := agents.Builtin()
	setKeys(t, s, "pi:openrouter", "claude")
	testBox(t, s, "default:claude")
	ph := providerPlaceholder(t, s, "openrouter")

	// Endpoint path: Claude Code speaks Anthropic's protocol, which OpenRouter has.
	launch, err := s.threadProvider(ctx, "b1", "claude", "openrouter", "", set)
	if err != nil {
		t.Fatal(err)
	}
	env := strings.Join(launch.env, "\n")
	if !strings.Contains(env, "ANTHROPIC_BASE_URL=https://openrouter.ai/api\n") || !strings.Contains(env, "ANTHROPIC_AUTH_TOKEN="+ph) || strings.Contains(env, "00000000") {
		t.Fatalf("claude env = %q", launch.env)
	}
	creds, _ := s.store.boxCredentials("b1")
	if !slices.Contains(creds, "default:providers/openrouter") {
		t.Fatalf("box grants = %v, want the provider", creds)
	}

	// Codex speaks OpenAI's.
	launch, err = s.threadProvider(ctx, "b1", "codex", "openrouter", "", set)
	if err != nil || !strings.Contains(strings.Join(launch.args, " "), "https://openrouter.ai/api/v1") || !strings.Contains(strings.Join(launch.env, " "), "OPENAI_API_KEY="+ph) {
		t.Fatalf("codex = %+v, %v", launch, err)
	}

	// Pi and OpenCode use OpenRouter's endpoint with the protocol of the model.
	launch, err = s.threadProvider(ctx, "b1", "pi", "openrouter", "x/y", set)
	if err != nil || !slices.Equal(launch.args, []string{"--provider", "hutch-openrouter", "--model", "x/y"}) || !strings.Contains(string(launch.files[0].Data), "openai-completions") {
		t.Fatalf("pi = %+v, %v", launch, err)
	}
	launch, err = s.threadProvider(ctx, "b1", "opencode", "openrouter", "x/y", set)
	if err != nil || launch.model != "hutch-openrouter/x/y" || !strings.Contains(strings.Join(launch.env, " "), "openai-compatible") {
		t.Fatalf("opencode = %+v, %v", launch, err)
	}
	launch, err = s.threadProvider(ctx, "b1", "opencode", "openrouter", "gpt", set)
	if err != nil || launch.model != "hutch-openrouter/gpt" {
		t.Fatalf("opencode = %+v, %v", launch, err)
	}
	if _, err := s.threadProvider(ctx, "b1", "opencode", "openrouter", "", set); err == nil {
		t.Fatal("opencode with a provider and no model")
	}

	// Errors name what the agent can use.
	for _, tc := range []struct{ agent, provider string }{{"claude", "google"}, {"codex", "xai2"}, {"agy", "openrouter"}} {
		if _, err := s.threadProvider(ctx, "b1", tc.agent, tc.provider, "", set); err == nil {
			t.Fatalf("%s + %s: want an error", tc.agent, tc.provider)
		}
	}
	_, err = s.threadProvider(ctx, "b1", "claude", "google", "", set)
	if err == nil || !strings.Contains(err.Error(), "usable: anthropic, openrouter") {
		t.Fatalf("claude + google = %v", err)
	}
	// A provider without a key.
	if _, err := s.threadProvider(ctx, "b1", "codex", "mistral", "", set); err == nil || !strings.Contains(err.Error(), "no mistral API key") {
		t.Fatalf("codex + mistral = %v", err)
	}
	if _, err := s.threadProvider(ctx, "b1", "pi", "xai", "", set); err == nil || !strings.Contains(err.Error(), "no xai credential") {
		t.Fatalf("pi + xai = %v", err)
	}
}

// For Pi and OpenCode a model's provider prefix implies the provider, and must
// agree with --provider.
func TestModelPrefixImpliesProvider(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	set := agents.Builtin()
	setKeys(t, s, "pi:openrouter", "claude")
	testBox(t, s, "default:*")

	launch, err := s.threadProvider(ctx, "b1", "pi", "", "openrouter/x/y", set)
	if err != nil || !slices.Equal(launch.args, []string{"--provider", "hutch-openrouter", "--model", "x/y"}) {
		t.Fatalf("prefix alone = %+v, %v", launch, err)
	}
	if _, err := s.threadProvider(ctx, "b1", "pi", "openrouter", "openrouter/x/y", set); err != nil {
		t.Fatalf("agreeing: %v", err)
	}
	for _, agent := range []string{"pi", "opencode"} {
		_, err = s.threadProvider(ctx, "b1", agent, "openrouter", "anthropic/claude-sonnet-5-5", set)
		if err == nil || !strings.Contains(err.Error(), "disagrees") {
			t.Fatalf("%s: err = %v, want a disagreement", agent, err)
		}
	}
	// An agent with one provider has no prefix: Claude Code's model IDs are its own.
	if _, err := s.threadProvider(ctx, "b1", "claude", "", "anthropic/x", set); err != nil {
		t.Fatalf("claude: %v", err)
	}
}

// A default provider per agent per profile applies when no provider is named,
// and gives way to the agent's own credentials when it no longer resolves.
func TestDefaultProvider(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	set := agents.Builtin()
	setKeys(t, s, "pi:openrouter", "claude")
	testBox(t, s, "default:claude")

	launch, err := s.threadProvider(ctx, "b1", "claude", "", "", set)
	if err != nil || len(launch.env) != 0 || len(launch.args) != 0 {
		t.Fatalf("no default: %+v, %v", launch, err)
	}
	if _, err := s.authUse(ctx, mustJSON(api.AuthUseParams{Name: "claude", Provider: "google"}), nil); err == nil {
		t.Fatal("a default the agent can't use")
	}
	if _, err := s.authUse(ctx, mustJSON(api.AuthUseParams{Name: "claude", Provider: "openrouter"}), nil); err != nil {
		t.Fatal(err)
	}
	if got := s.defaultProvider(defaultProfile, "claude"); got != "openrouter" {
		t.Fatalf("default = %q", got)
	}
	launch, err = s.threadProvider(ctx, "b1", "claude", "", "", set)
	if err != nil || !strings.Contains(strings.Join(launch.env, " "), "ANTHROPIC_BASE_URL=https://openrouter.ai/api") {
		t.Fatalf("default openrouter: %+v, %v", launch, err)
	}
	// --provider wins, and so does the native path.
	launch, err = s.threadProvider(ctx, "b1", "claude", "anthropic", "", set)
	if err != nil || len(launch.env) != 0 {
		t.Fatalf("--provider anthropic: %+v, %v", launch, err)
	}
	// Pi's default provider applies when its model names none.
	if _, err := s.authUse(ctx, mustJSON(api.AuthUseParams{Name: "pi", Provider: "openrouter"}), nil); err != nil {
		t.Fatal(err)
	}
	launch, err = s.threadProvider(ctx, "b1", "pi", "", "x/y", set)
	if err != nil || !slices.Equal(launch.args, []string{"--provider", "hutch-openrouter", "--model", "x/y"}) {
		t.Fatalf("pi default: %+v, %v", launch, err)
	}
	// The key goes: the default no longer resolves, so the agent's own applies.
	if err := s.removeProviderKey(ctx, defaultProfile, "openrouter"); err != nil {
		t.Fatal(err)
	}
	launch, err = s.threadProvider(ctx, "b1", "claude", "", "", set)
	if err != nil || len(launch.env) != 0 {
		t.Fatalf("stale default: %+v, %v", launch, err)
	}
}

// A provider's key has one placeholder, one variable in /etc/hutch/env and one
// login in the keys table, whichever agents use it; a thread doesn't see keys
// its agent doesn't use.
func TestProviderEnvAndLogins(t *testing.T) {
	s := newTestServer(t)
	setKeys(t, s, "codex", "opencode:openai", "pi:openai", "claude", "pi:openrouter")
	all := []string{"default:*"}

	env, err := s.authEnvForBox(all)
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{}
	for _, l := range env {
		k, v, _ := strings.Cut(l, "=")
		if _, dup := vars[k]; dup {
			t.Fatalf("%s set twice: %v", k, env)
		}
		vars[k] = v
	}
	for provider, name := range map[string]string{"openai": "OPENAI_API_KEY", "anthropic": "ANTHROPIC_API_KEY", "openrouter": "OPENROUTER_API_KEY"} {
		if want := providerPlaceholder(t, s, provider); vars[name] != want {
			t.Errorf("%s = %q, want %q", name, vars[name], want)
		}
	}
	if len(vars) != 3 || strings.Contains(strings.Join(env, "\n"), "00000000") {
		t.Fatalf("env = %v", env)
	}
	set := agents.Builtin()
	for agent, want := range map[string][]string{
		"codex":    {"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"},
		"opencode": nil,
		"pi":       nil,
		"claude":   {"OPENAI_API_KEY", "OPENROUTER_API_KEY"},
	} {
		got, err := s.unusedProviderEnv(all, set[agent])
		slices.Sort(got)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s unused = %v, %v; want %v", agent, got, err, want)
		}
	}
	// Granted by agent: Claude Code gets its provider alone; a name adds one.
	if env, _ := s.authEnvForBox([]string{"default:claude"}); len(env) != 1 || !strings.HasPrefix(env[0], "ANTHROPIC_API_KEY=") {
		t.Fatalf("claude grant env = %v", env)
	}
	if env, _ := s.authEnvForBox([]string{"default:claude", "default:providers/openrouter"}); len(env) != 2 {
		t.Fatalf("named grant env = %v", env)
	}

	testBox(t, s, "default:claude", "default:providers/openrouter")
	tbl, err := s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, l := range tbl.Logins {
		if strings.HasPrefix(l.Name, "default:providers/") {
			found = append(found, l.Name)
			if want := providerPlaceholder(t, s, strings.TrimPrefix(l.Name, "default:providers/")); l.Secrets[0].Placeholders[0] != want {
				t.Errorf("%s placeholder %q", l.Name, l.Secrets[0].Placeholders[0])
			}
			if len(l.Hosts) == 0 {
				t.Errorf("%s has no hosts", l.Name)
			}
		}
	}
	slices.Sort(found)
	if !slices.Equal(found, []string{"default:providers/anthropic", "default:providers/openai", "default:providers/openrouter"}) {
		t.Fatalf("provider logins = %v", found)
	}
	grants := tbl.Grants["b1"]
	for _, id := range []string{"anthropic", "openrouter"} {
		if !keys.Granted(grants, "default:providers/"+id) {
			t.Errorf("b1 isn't granted %s: %v", id, grants)
		}
	}
	if keys.Granted(grants, "default:providers/openai") {
		t.Errorf("b1 is granted openai: %v", grants)
	}
}

// A key's placeholder outlives its rotation, and rotating a key one agent set
// reaches every agent that works from the provider.
func TestProviderPlaceholderStable(t *testing.T) {
	s := newTestServer(t)
	setKeys(t, s, "claude")
	before := providerPlaceholder(t, s, "anthropic")
	raw, _ := json.Marshal(api.AuthSetParams{Name: "pi:anthropic", APIKey: "sk-ant-api03-rotated-0000000000"})
	if _, err := s.authSet(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	if after := providerPlaceholder(t, s, "anthropic"); after != before {
		t.Fatalf("placeholder %q became %q", before, after)
	}
	key, _ := s.providerKey(defaultProfile, "anthropic")
	if key.Value != "sk-ant-api03-rotated-0000000000" {
		t.Fatalf("key = %q", key.Value)
	}
}

func TestOpenRouterEndpointProtocol(t *testing.T) {
	s := newTestServer(t)
	setKeys(t, s, "pi:openrouter")
	for _, agent := range []string{"opencode", "pi"} {
		for _, tc := range []struct{ model, protocol string }{
			{"", "anthropic"}, {"claude-sonnet", "anthropic"}, {"openrouter/anthropic/claude-opus", "anthropic"},
			{"gpt-6", "openai"}, {"openrouter/google/gemini-4", "openai"},
		} {
			route, err := s.resolveNamedProvider(defaultProfile, builtinCredentialAdapters[agent], "openrouter", tc.model, true)
			if err != nil || route.rec == nil || route.rec.Protocol != tc.protocol {
				t.Errorf("%s model %q: want %s endpoint, err = %v", agent, tc.model, tc.protocol, err)
			}
		}
	}
}

// An agent's default model and default provider never disagree: a model that
// names a provider moves the default there, and choosing another provider
// drops a model that names a different one.
func TestDefaultModelFollowsProvider(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	setKeys(t, s, "opencode:anthropic", "opencode:openai")
	models := func(m string) {
		t.Helper()
		if _, err := s.updateProfile(ctx, api.ProfileParams{Name: defaultProfile, Models: map[string]string{"opencode": m}}); err != nil {
			t.Fatal(err)
		}
	}
	models("anthropic/claude-sonnet-5-5")
	if got := s.defaultProvider(defaultProfile, "opencode"); got != "anthropic" {
		t.Fatalf("after an anthropic model, default provider = %q", got)
	}
	if _, err := s.useProvider(ctx, api.AuthUseParams{Name: "opencode", Provider: "openai"}); err != nil {
		t.Fatal(err)
	}
	s.selectionPushes.Wait()
	if got := s.defaultProvider(defaultProfile, "opencode"); got != "openai" {
		t.Fatalf("default provider = %q, want openai", got)
	}
	if got := s.profileModel(defaultProfile, "opencode"); got != "" {
		t.Fatalf("the anthropic model stayed with openai chosen: %q", got)
	}
	models("openai/gpt-6.1-sol") // same provider: kept as is
	if got := s.defaultProvider(defaultProfile, "opencode"); got != "openai" {
		t.Fatalf("default provider = %q, want openai", got)
	}
}
