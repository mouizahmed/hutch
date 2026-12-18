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
		Name      string              `json:"name"`
		Providers map[string][]string `json:"providers"`
		Protocols []string            `json:"protocols"`
	}
	var list []metadata
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	// An agent declaring none lists empty protocols, not null.
	want := map[string]metadata{
		"claude": {"claude", map[string][]string{"anthropic": {"key", "sign-in"}}, []string{"anthropic"}},
		"custom": {"custom", nil, []string{}},
	}
	for _, got := range list {
		if w, ok := want[got.Name]; ok && !reflect.DeepEqual(got, w) {
			t.Errorf("GET /v1/agents %s = %+v, want %+v", got.Name, got, w)
		}
	}
}
