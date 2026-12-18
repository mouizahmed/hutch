package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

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
