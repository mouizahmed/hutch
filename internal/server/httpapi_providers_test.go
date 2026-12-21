package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestProviderHTTP(t *testing.T) {
	s := newTestServer(t)
	token, err := s.createToken(api.TokenCreateParams{Name: "providers", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token.Secret)
		rec := httptest.NewRecorder()
		s.HTTPHandler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
		}
		if bytes.Contains(rec.Body.Bytes(), []byte("secret-test-value")) {
			t.Fatal("response exposed secret")
		}
		return rec.Body.Bytes()
	}
	var result api.ProvidersResult
	if err := json.Unmarshal(call("GET", "/v1/providers", "", http.StatusOK), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Providers) != 7 {
		t.Fatalf("providers: %+v", result.Providers)
	}
	var provider api.Provider
	if err := json.Unmarshal(call("PUT", "/v1/providers/anthropic/key", `{"api_key":"secret-test-value"}`, http.StatusOK), &provider); err != nil {
		t.Fatal(err)
	}
	if !provider.KeySet || provider.Name != "anthropic" || len(provider.Agents) == 0 {
		t.Fatalf("provider status: %+v", provider)
	}
	call("PUT", "/v1/agents/claude/provider", `{"provider":"anthropic","credential":"sign-in"}`, http.StatusBadRequest)
	call("PUT", "/v1/agents/claude/provider", `{"provider":"anthropic","credential":"key"}`, http.StatusOK)
	call("PUT", "/v1/providers/openrouter/key", `{"api_key":"secret-test-value"}`, http.StatusOK)
	call("PUT", "/v1/agents/codex/provider", `{"provider":"openrouter","credential":"key"}`, http.StatusOK)
	if err := json.Unmarshal(call("GET", "/v1/providers", "", http.StatusOK), &result); err != nil {
		t.Fatal(err)
	}
	for _, want := range []api.AgentCredential{
		{Name: "claude", Provider: "anthropic", Credential: "key"},
		{Name: "codex", Provider: "openrouter", Credential: "key", Protocol: "openai"},
	} {
		if !slices.Contains(result.Agents, want) {
			t.Fatalf("missing route %+v in providers response", want)
		}
	}
	const codex = "codex"
	var agentList []agentInfo
	if err := json.Unmarshal(call("GET", "/v1/agents", "", http.StatusOK), &agentList); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(agentList, func(a agentInfo) bool {
		return a.Name == codex && a.Credential.Protocol == "openai" && a.Credential.Credential == "key"
	}) {
		t.Fatal("agent list omitted Codex's endpoint route")
	}
	call("POST", "/v1/providers", `{"name":"example","base_url":"https://example.com","protocol":"openai","api_key":"secret-test-value"}`, http.StatusCreated)
	call("PUT", "/v1/agents/pi/provider", `{"provider":"example"}`, http.StatusOK)
	call("PUT", "/v1/providers/example/key", `{"api_key":"secret-test-value"}`, http.StatusOK)
	if err := json.Unmarshal(call("DELETE", "/v1/providers/example/key", "", http.StatusOK), &provider); err != nil {
		t.Fatal(err)
	}
	if provider.KeySet {
		t.Fatalf("key still set: %+v", provider)
	}
	call("PUT", "/v1/providers/example/key", `{"api_key":"secret-test-value"}`, http.StatusOK)
	call("GET", "/v1/providers", "", http.StatusOK)
	call("DELETE", "/v1/providers/example", "", http.StatusOK)
	call("DELETE", "/v1/providers/anthropic/key", "", http.StatusOK)
	call("DELETE", "/v1/providers/anthropic/key", "", http.StatusNotFound)
	call("POST", "/v1/providers/anthropic/oauth", `{}`, http.StatusOK)
	call("POST", "/v1/providers/anthropic/oauth", `{"agent":"codex"}`, http.StatusBadRequest)
	call("POST", "/v1/providers/openrouter/oauth", `{}`, http.StatusBadRequest)
	call("PUT", "/v1/providers/anthropic/sign-ins/active", `{"agent":"codex"}`, http.StatusBadRequest)
	call("DELETE", "/v1/providers/anthropic/sign-ins?agent=codex", "", http.StatusBadRequest)
	call("POST", "/v1/providers", `{"name":"openai","api_key":"secret-test-value"}`, http.StatusBadRequest)
}
