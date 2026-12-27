package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestProviderRoutes(t *testing.T) {
	s := newTestServer(t)
	h := s.HTTPHandler()
	call := func(method, path string, body, dst any) int {
		t.Helper()
		r := httptest.NewRequest(method, "http://localhost/v1"+path, bytes.NewReader(mustJSON(body)))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), cliCaller{}, &api.APIToken{Scopes: []string{"admin"}})))
		if strings.Contains(w.Body.String(), "fixture-secret") {
			t.Fatal("secret leaked")
		}
		if dst != nil {
			if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
				t.Fatal(err)
			}
		}
		return w.Code
	}
	if code := call("POST", "/providers", api.ProviderAddParams{Name: "openrouter", APIKey: "fixture-secret", BaseURL: "https://example.com", Protocol: "openai"}, nil); code != http.StatusBadRequest {
		t.Fatalf("built-in add: %d", code)
	}
	if code := call("PUT", "/providers/anthropic/key", api.ProviderKeyParams{APIKey: "fixture-secret"}, nil); code != http.StatusOK {
		t.Fatal(code)
	}
	if code := call("POST", "/providers", api.ProviderAddParams{Name: "gateway", APIKey: "fixture-secret", BaseURL: "https://example.com", Protocol: "openai"}, nil); code != http.StatusCreated {
		t.Fatal(code)
	}
	if code := call("PUT", "/agents/pi/provider", api.AgentProviderParams{Provider: "gateway"}, nil); code != http.StatusOK {
		t.Fatal(code)
	}
	var status api.ProvidersResult
	if code := call("GET", "/providers", nil, &status); code != http.StatusOK {
		t.Fatal(code)
	}
	found := false
	for _, p := range status.Providers {
		if p.Name == "gateway" && p.Custom && p.KeySet && len(p.DefaultFor) > 0 {
			found = true
		}
	}
	if !found {
		t.Fatal("provider status missing default")
	}
	if code := call("DELETE", "/providers/gateway", nil, nil); code != http.StatusOK {
		t.Fatal(code)
	}
	if code := call("DELETE", "/providers/anthropic/key", nil, nil); code != http.StatusOK {
		t.Fatal(code)
	}
	key, _ := json.Marshal(providerKey{Value: "fixture-secret", Hosts: []string{"openrouter.ai"}})
	if err := s.store.putLayerParts(map[string][]byte{providerKeyPart(defaultProfile, "openrouter"): key}); err != nil {
		t.Fatal(err)
	}
	if code := call("DELETE", "/providers/openrouter/key", nil, nil); code != http.StatusOK {
		t.Fatalf("remove migrated key without an alias: %d", code)
	}
	if key, err := s.providerKey(defaultProfile, "openrouter"); err != nil || key.Value != "" {
		t.Fatalf("migrated key remains: %v", err)
	}
	if code := call("POST", "/providers/openrouter/oauth", nil, nil); code != http.StatusBadRequest {
		t.Fatalf("unsupported sign-in: %d", code)
	}
}
