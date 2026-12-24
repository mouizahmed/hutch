package server

import (
	"context"
	"encoding/json"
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
	"github.com/mouizahmed/hutch/internal/keys"
)

// routeAnthropicTo sends the requests hutchd makes to Anthropic with a key to
// the fixture, which keeps the other hosts' addresses.
func routeAnthropicTo(s *Server, fixture *httptest.Server) {
	u, _ := url.Parse(fixture.URL)
	s.authHTTPClient = &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.anthropic.com" {
			r = r.Clone(r.Context())
			r.URL.Host = u.Host
		}
		return fixture.Client().Transport.RoundTrip(r)
	})}
}

func TestModelLists(t *testing.T) {
	const providerKey = "sk-or-v1-realproviderkey1234567890"
	const claudeKey = "sk-ant-api03-realclaudekey1234567890"
	var calls atomic.Int32
	prov := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/api/v1/models": // OpenRouter-style, OpenAI protocol
			if r.Header.Get("Authorization") != "Bearer "+providerKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "x-ai/grok-5"}, {"id": "openai/gpt-6.1-sol"}}})
		case "/v1/models": // Anthropic, which turns the key down
			if r.Header.Get("X-Api-Key") != claudeKey || r.Header.Get("Anthropic-Version") == "" {
				t.Errorf("anthropic request headers = %v", r.Header)
			}
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"invalid x-api-key ` + claudeKey + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer prov.Close()

	s := newTestServer(t)
	routeAnthropicTo(s, prov)
	ctx := t.Context()
	sealKey(t, s, "", "anthropic", claudeKey)
	addProvider(t, s, api.ProviderAddParams{Name: "gateway", Protocol: "openai", BaseURL: prov.URL + "/api/v1", APIKey: providerKey})
	// agy's own list, as a default template build leaves it.
	if _, _, err := s.store.putLayerPart(agentModelsPrefix+"agy", -1, []byte(`["gemini-4-neon-high","gemini-4-argon-low"]`)); err != nil {
		t.Fatal(err)
	}

	res, err := s.modelLists(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(res)
	if strings.Contains(string(out), "realproviderkey") || strings.Contains(string(out), "realclaudekey") {
		t.Fatalf("a real key reached the caller: %s", out)
	}
	byName := map[string]api.ModelList{}
	for _, l := range res.Lists {
		byName[l.Name] = l
	}
	ids := func(l api.ModelList) []string {
		var out []string
		for _, m := range l.Models {
			out = append(out, m.ID)
		}
		return out
	}

	or := byName["provider/gateway"]
	if or.Source != "provider" || or.Note != "" || !slices.Equal(ids(or), []string{"x-ai/grok-5", "openai/gpt-6.1-sol"}) {
		t.Fatalf("gateway = %+v", or)
	}
	if !slices.Equal(or.Agents, []string{"codex", "opencode", "pi"}) || !slices.Equal(or.Models[0].Agents, or.Agents) {
		t.Fatalf("gateway agents = %v, model agents = %v", or.Agents, or.Models[0].Agents)
	}

	cl := byName["claude"]
	if cl.Kind != "api_key" || cl.Protocol != "anthropic" || cl.Source != "adapter" || !strings.Contains(cl.Note, "401") {
		t.Fatalf("claude = %+v", cl)
	}
	if !slices.Equal(ids(cl), []string{"fable", "opus", "sonnet", "haiku"}) {
		t.Fatalf("claude fallback models = %v", ids(cl))
	}

	agy := byName["agy"]
	if agy.Kind != "agent" || agy.Source != "agent" || ids(agy)[0] != "gemini-4-neon-high" || !slices.Contains(ids(agy), "gemini-4-carbon-medium") {
		t.Fatalf("agy = %+v", agy)
	}
	if cx := byName["codex"]; cx.Source != "adapter" || cx.Note == "" || len(cx.Models) == 0 {
		t.Fatalf("codex, with no list yet = %+v", cx)
	}

	// The provider's answers are reused, failures included.
	n := calls.Load()
	if _, err := s.modelLists(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != n {
		t.Fatalf("a second list asked the providers again: %d calls, then %d", n, calls.Load())
	}
}

func TestModelListsClaudeLoginLive(t *testing.T) {
	prov := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "sk-ant-api03-realclaudekey1234567890" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Query().Get("after_id") {
		case "":
			json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "claude-opus-5-5"}}, "has_more": true, "last_id": "claude-opus-5-5"})
		default:
			json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "claude-sonnet-5-5"}}})
		}
	}))
	defer prov.Close()
	s := newTestServer(t)
	routeAnthropicTo(s, prov)
	sealKey(t, s, "", "anthropic", "sk-ant-api03-realclaudekey1234567890")
	res, err := s.modelLists(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range res.Lists {
		if l.Name != "claude" {
			continue
		}
		var ids []string
		for _, m := range l.Models {
			ids = append(ids, m.ID)
		}
		// The provider's list, then the aliases Claude Code defines.
		if l.Source != "provider" || !slices.Equal(ids, []string{"claude-opus-5-5", "claude-sonnet-5-5", "fable", "opus", "sonnet", "haiku"}) {
			t.Fatalf("claude = %+v", l)
		}
		return
	}
	t.Fatal("no claude list")
}

func TestParseModelIDs(t *testing.T) {
	got := parseModelIDs("gemini-4-neon-high\n\nFetching available models...\n  anthropic/claude-opus-5-5 \ngemini-4-neon-high\n")
	if !slices.Equal(got, []string{"gemini-4-neon-high", "anthropic/claude-opus-5-5"}) {
		t.Fatalf("parseModelIDs = %v", got)
	}
}

// A subscription sign-in isn't used to call the provider: hutchd never sends it
// anywhere itself, so Claude's list is its adapter's.
func TestModelListsClaudeSignInNotCalled(t *testing.T) {
	called := false
	prov := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer prov.Close()
	s := newTestServer(t)
	s.authHTTPClient = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, prov.Listener.Addr().String())
		},
	}}
	if _, _, err := s.store.putLayerPart(loginFilesPart(defaultProfile, "claude"), -1, []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	if err := s.putLoginSecrets(defaultProfile, "claude", []keys.Secret{{Key: keys.Norm("accessToken"), Real: "sk-ant-oat01-realaccess1234567890", Placeholders: []string{"sk-ant-oat01-hutch"}}}); err != nil {
		t.Fatal(err)
	}
	res, err := s.modelLists(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("hutchd called the provider with a subscription sign-in")
	}
	for _, l := range res.Lists {
		if l.Name == "claude" {
			if l.Kind != "oauth" || l.Source != "adapter" || len(l.Models) == 0 {
				t.Fatalf("claude = %+v", l)
			}
			return
		}
	}
	t.Fatal("no claude list")
}

// Claude Code's IDs come from pi's and OpenCode's own lists, the ones both
// name under anthropic/, so a subscription sign-in still goes nowhere; an API
// key's own list replaces them.
func TestModelListsClaudeCatalog(t *testing.T) {
	var calls atomic.Int32
	prov := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-Api-Key") != "sk-ant-api03-realclaudekey1234567890" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "claude-opus-5-5"}}})
	}))
	defer prov.Close()
	s := newTestServer(t)
	routeAnthropicTo(s, prov)
	for name, ids := range map[string][]string{
		"pi":       {"anthropic/claude-opus-5-5", "anthropic/claude-opus-4-5", "anthropic/claude-sonnet-5-5", "openai/gpt-6.1-sol"},
		"opencode": {"anthropic/claude-sonnet-5-5", "anthropic/claude-opus-5-5", "anthropic/claude-opus-5-5-fast"},
	} {
		data, _ := json.Marshal(ids)
		if _, _, err := s.store.putLayerPart(agentModelsPrefix+name, -1, data); err != nil {
			t.Fatal(err)
		}
	}
	claude := func() api.ModelList {
		t.Helper()
		res, err := s.modelLists(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range res.Lists {
			if l.Name == "claude" {
				return l
			}
		}
		t.Fatal("no claude list")
		return api.ModelList{}
	}
	ids := func(l api.ModelList) []string {
		var out []string
		for _, m := range l.Models {
			out = append(out, m.ID)
		}
		return out
	}

	if _, _, err := s.store.putLayerPart(loginFilesPart(defaultProfile, "claude"), -1, []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	if err := s.putLoginSecrets(defaultProfile, "claude", []keys.Secret{{Key: keys.Norm("accessToken"), Real: "sk-ant-oat01-realaccess1234567890", Placeholders: []string{"sk-ant-oat01-hutch"}}}); err != nil {
		t.Fatal(err)
	}
	l := claude()
	want := []string{"claude-opus-5-5", "claude-sonnet-5-5", "fable", "opus", "sonnet", "haiku"}
	if l.Kind != "oauth" || l.Source != "catalog" || l.Note != "" || !slices.Equal(ids(l), want) {
		t.Fatalf("subscription: claude = %+v", l)
	}
	if calls.Load() != 0 {
		t.Fatal("hutchd called the provider with a subscription sign-in")
	}

	// An API key lists its own models; a failing one keeps the catalog's.
	if err := s.store.deleteLayerPart(loginFilesPart(defaultProfile, "claude")); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"sk-ant-api03-realclaudekey1234567890", "sk-ant-api03-wrongclaudekey123456789"} {
		sealKey(t, s, "", "anthropic", key)
		l = claude()
		if strings.Contains(key, "wrong") {
			if l.Source != "catalog" || l.Note == "" || !slices.Equal(ids(l), want) {
				t.Fatalf("failing key: claude = %+v", l)
			}
			continue
		}
		if l.Kind != "api_key" || l.Source != "provider" || !slices.Equal(ids(l), []string{"claude-opus-5-5", "fable", "opus", "sonnet", "haiku"}) {
			t.Fatalf("key: claude = %+v", l)
		}
	}
}

func TestGroupModelsByProvider(t *testing.T) {
	lists := []api.ModelList{
		{Name: "claude", Kind: "agent", Agents: []string{"claude"}, Source: "adapter", Models: []api.Model{{ID: "sonnet"}}},
		{Name: "pi", Kind: "api_key", Agents: []string{"pi"}, Source: "agent", Models: []api.Model{{ID: "openai/gpt"}, {ID: "anthropic/sonnet"}}},
		{Name: "provider/example", Kind: "provider", Protocol: "openai", Source: "provider", Models: []api.Model{{ID: "model"}}},
	}
	grouped := groupModels(lists, agents.Builtin())
	byName := map[string]api.ModelProvider{}
	for _, p := range grouped {
		byName[p.Name] = p
	}
	if len(byName["anthropic"].Models) != 2 || len(byName["openai"].Models) != 0 || !byName["example"].Custom || len(byName["example"].Models) != 1 {
		t.Fatalf("grouped: %+v", grouped)
	}
}

// A sign-in's list, recorded in a box that has it, replaces the template's,
// which the agent printed with no sign-in.
func TestModelListsSignedInList(t *testing.T) {
	s := newTestServer(t)
	if _, _, err := s.store.putLayerPart(agentModelsPrefix+"agy", -1, []byte(`["gemini-4-argon-low"]`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putLayerPart(loginFilesPart(defaultProfile, "agy"), -1, []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	agy := func() []string {
		t.Helper()
		res, err := s.modelLists(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range res.Lists {
			if l.Name == "agy" {
				var ids []string
				for _, m := range l.Models {
					ids = append(ids, m.ID)
				}
				return ids
			}
		}
		t.Fatal("no agy list")
		return nil
	}
	if ids := agy(); ids[0] != "gemini-4-argon-low" {
		t.Fatalf("before = %v", ids)
	}
	data, _ := json.Marshal(signInModels{At: time.Now(), IDs: []string{"gemini-helium-high"}})
	if _, _, err := s.store.putLayerPart(signInModelsPart(defaultProfile, "agy", ""), -1, data); err != nil {
		t.Fatal(err)
	}
	if ids := agy(); ids[0] != "gemini-helium-high" || slices.Contains(ids, "gemini-4-argon-low") {
		t.Fatalf("signed in = %v", ids)
	}
}

// Sign-in model lists are keyed by account: switching accounts immediately
// switches the list, removing a sign-in deletes its list, and renaming or
// deleting a profile moves or cleans up its lists.
func TestSignInModelsPerAccountAndCleanup(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()

	if _, _, err := s.store.putLayerPart(agentModelsPrefix+"agy", -1, []byte(`["gemini-4-argon-low"]`)); err != nil {
		t.Fatal(err)
	}
	storeAgyLogin := func(prof, slot, email string) {
		t.Helper()
		parts := signInParts(prof, "agy", slot, &storedLogin{
			meta: authMeta{Account: email, Updated: time.Now().UTC()},
		})
		for name, content := range parts {
			if _, _, err := s.store.putLayerPart(name, -1, content); err != nil {
				t.Fatal(err)
			}
		}
	}
	storeList := func(prof, email string, ids []string) {
		t.Helper()
		data, _ := json.Marshal(signInModels{At: time.Now(), IDs: ids})
		if _, _, err := s.store.putLayerPart(signInModelsPart(prof, "agy", email), -1, data); err != nil {
			t.Fatal(err)
		}
	}
	agyIDs := func(prof string) []string {
		t.Helper()
		res, err := s.modelLists(ctx, prof)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range res.Lists {
			if l.Name == "agy" {
				var ids []string
				for _, m := range l.Models {
					ids = append(ids, m.ID)
				}
				return ids
			}
		}
		t.Fatal("no agy list")
		return nil
	}

	// Two accounts on defaultProfile: alice has a recorded list, bob does not.
	storeAgyLogin(defaultProfile, primaryAccount, "alice@example.com")
	storeAgyLogin(defaultProfile, accountSlot("bob@example.com"), "bob@example.com")
	storeList(defaultProfile, "alice@example.com", []string{"gemini-helium-alice"})

	if ids := agyIDs(defaultProfile); ids[0] != "gemini-helium-alice" {
		t.Fatalf("alice active = %v", ids)
	}

	// Switching to bob immediately falls back to template instead of keeping alice's list.
	if _, err := s.useAccount(ctx, defaultProfile, "agy", "bob@example.com"); err != nil {
		t.Fatal(err)
	}
	if ids := agyIDs(defaultProfile); ids[0] != "gemini-4-argon-low" || slices.Contains(ids, "gemini-helium-alice") {
		t.Fatalf("bob active without list = %v", ids)
	}

	// Once bob has a list, switching back and forth picks each account's list immediately.
	storeList(defaultProfile, "bob@example.com", []string{"gemini-helium-bob"})
	if ids := agyIDs(defaultProfile); ids[0] != "gemini-helium-bob" {
		t.Fatalf("bob active with list = %v", ids)
	}
	if _, err := s.useAccount(ctx, defaultProfile, "agy", "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if ids := agyIDs(defaultProfile); ids[0] != "gemini-helium-alice" {
		t.Fatalf("back to alice = %v", ids)
	}

	// Removing bob (inactive) deletes bob's list and keeps alice's.
	if err := s.removeSignIn(ctx, defaultProfile, "agy", "bob@example.com"); err != nil {
		t.Fatal(err)
	}
	if m := s.storedSignInModels(defaultProfile, "agy", "bob@example.com"); len(m.IDs) != 0 {
		t.Fatalf("bob's list survived removal: %+v", m)
	}
	if m := s.storedSignInModels(defaultProfile, "agy", "alice@example.com"); len(m.IDs) == 0 {
		t.Fatalf("alice's list was deleted when removing bob")
	}

	// Removing alice (the last sign-in) deletes alice's list too.
	if err := s.removeSignIn(ctx, defaultProfile, "agy", ""); err != nil {
		t.Fatal(err)
	}
	if m := s.storedSignInModels(defaultProfile, "agy", "alice@example.com"); len(m.IDs) != 0 {
		t.Fatalf("alice's list survived removal: %+v", m)
	}

	// Profile rename moves the list; profile delete removes it.
	if _, err := s.profileCreate(ctx, mustJSON(api.ProfileParams{Name: "work"}), nil); err != nil {
		t.Fatal(err)
	}
	storeAgyLogin("work", primaryAccount, "work@example.com")
	storeList("work", "work@example.com", []string{"gemini-helium-work"})
	if _, err := s.profileUpdate(ctx, mustJSON(api.ProfileParams{Name: "work", Rename: "corp"}), nil); err != nil {
		t.Fatal(err)
	}
	if m := s.storedSignInModels("work", "agy", "work@example.com"); len(m.IDs) != 0 {
		t.Fatalf("old profile list survived rename: %+v", m)
	}
	if ids := agyIDs("corp"); ids[0] != "gemini-helium-work" {
		t.Fatalf("renamed profile list = %v", ids)
	}
	if err := s.removeProfile(ctx, "corp"); err != nil {
		t.Fatal(err)
	}
	if m := s.storedSignInModels("corp", "agy", "work@example.com"); len(m.IDs) != 0 {
		t.Fatalf("deleted profile list survived removeProfile: %+v", m)
	}
}

func TestModelsCacheSignInInFlight(t *testing.T) {
	var c modelsCache
	if !c.startSignInList("k") {
		t.Fatal("first startSignInList returned false")
	}
	if c.startSignInList("k") {
		t.Fatal("duplicate startSignInList returned true")
	}
	c.finishSignInList("k")
	if !c.startSignInList("k") {
		t.Fatal("startSignInList after finish returned false")
	}
}

// A built-in gateway with a key lists its models for the agents that reach it
// through an endpoint, as a custom provider does.
func TestModelListsBuiltinGateway(t *testing.T) {
	prov := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer sk-or-v1-gatewaykey1234567890" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "vendor/model"}}})
	}))
	defer prov.Close()
	was := builtinProviderSpecs["openrouter"]
	t.Cleanup(func() { builtinProviderSpecs["openrouter"] = was })
	gateway := was
	gateway.Endpoints = map[string]string{"anthropic": prov.URL, "openai": prov.URL + "/v1"}
	builtinProviderSpecs["openrouter"] = gateway

	s := newTestServer(t)
	routeAnthropicTo(s, prov)
	find := func() *api.ModelProvider {
		t.Helper()
		res, err := s.modelLists(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		for i, p := range res.Providers {
			if p.Name == "openrouter" {
				return &res.Providers[i]
			}
		}
		return nil
	}
	if p := find(); p != nil {
		t.Fatalf("listed without a key: %+v", p)
	}
	sealKey(t, s, "", "openrouter", "sk-or-v1-gatewaykey1234567890")
	p := find()
	if p == nil || p.Custom || p.Label != "OpenRouter" || len(p.Models) != 1 || p.Models[0].ID != "vendor/model" || !slices.Equal(p.Models[0].Agents, []string{"claude", "codex", "opencode", "pi"}) {
		t.Fatalf("openrouter = %+v", p)
	}
}
