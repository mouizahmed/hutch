package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
)

func TestBuiltinProviders(t *testing.T) {
	providers := builtinProviders()
	slots := agents.Builtin()["pi"].APIKeys
	if len(providers) != len(slots) {
		t.Fatalf("got %d providers, want %d", len(providers), len(slots))
	}
	for id, provider := range providers {
		slot := id
		if id == "google" {
			slot = "gemini"
		}
		key := slots[slot]
		if provider.Label == "" || provider.KeyEnv != key.Env || provider.KeyURL != key.KeyURL || !slices.Equal(provider.Hosts, key.Hosts) {
			t.Errorf("%s definition does not match the adapter's key metadata: %+v", id, provider)
		}
	}
	if got := providers["openrouter"].Endpoints; got["anthropic"] != "https://openrouter.ai/api" || got["openai"] != "https://openrouter.ai/api/v1" {
		t.Errorf("OpenRouter endpoints = %v", got)
	}
}

func TestListAgentsProviderMetadata(t *testing.T) {
	s := newTestServer(t)
	layer, err := json.Marshal(api.UserLayer{Adapters: map[string]string{
		"custom.toml": "name = \"custom\"\nstart = \"custom {prompt}\"\n",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.putLayerPart("config", 0, layer); err != nil {
		t.Fatal(err)
	}
	token, err := s.createToken(api.TokenCreateParams{Name: "agents", Scopes: []string{"boxes:read"}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://localhost/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer "+token.Secret)
	rec := httptest.NewRecorder()
	s.HTTPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/agents = %d %s", rec.Code, rec.Body.String())
	}
	type metadata struct {
		Name         string              `json:"name"`
		DisplayName  string              `json:"display_name"`
		DisplayOrder int                 `json:"display_order"`
		Providers    map[string][]string `json:"providers"`
		Protocols    []string            `json:"protocols"`
	}
	var list []metadata
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	want := []metadata{
		{"agy", "Antigravity", 5, map[string][]string{"google": {"key", "sign-in"}}, []string{}},
		{"claude", "Claude Code", 1, map[string][]string{"anthropic": {"key", "sign-in"}}, []string{"anthropic"}},
		{"codex", "Codex", 2, map[string][]string{"openai": {"key", "sign-in"}}, []string{"openai"}},
		{"custom", "", 0, nil, []string{}},
		{"opencode", "OpenCode", 4, map[string][]string{
			"openai": {"key", "sign-in"}, "anthropic": {"key"}, "openrouter": {"key"},
			"google": {"key"}, "xai": {"key"}, "mistral": {"key"},
		}, []string{"anthropic", "openai"}},
		{"pi", "pi", 3, map[string][]string{
			"anthropic": {"key"}, "openai": {"key"}, "openrouter": {"key"},
			"google": {"key"}, "xai": {"key"}, "mistral": {"key"},
		}, []string{"anthropic", "openai"}},
	}
	if !reflect.DeepEqual(list, want) {
		t.Errorf("GET /v1/agents metadata = %+v, want %+v", list, want)
	}
}
