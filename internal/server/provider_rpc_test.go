package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestProviderRPC(t *testing.T) {
	s := newTestServer(t)
	call := func(method string, p api.ProviderRPCParams, dst any) error {
		t.Helper()
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		v, err := s.apiMux()[method](t.Context(), raw, nil)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "fixture-secret") {
			t.Fatal("secret leaked")
		}
		if dst != nil {
			if err := json.Unmarshal(encoded, dst); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	if err := call(api.ProviderAdd, api.ProviderRPCParams{Name: "openrouter", APIKey: "fixture-secret", BaseURL: "https://example.com", Protocol: "openai"}, nil); rpc.KindOf(err) != rpc.Invalid {
		t.Fatalf("built-in add: %v", err)
	}
	if err := call(api.ProviderKeyPut, api.ProviderRPCParams{Name: "anthropic", APIKey: "fixture-secret"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := call(api.ProviderAdd, api.ProviderRPCParams{Name: "gateway", APIKey: "fixture-secret", BaseURL: "https://example.com", Protocol: "openai"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := call(api.AgentProvider, api.ProviderRPCParams{Name: "pi", Provider: "gateway"}, nil); err != nil {
		t.Fatal(err)
	}
	var status api.ProvidersResult
	if err := call(api.ProviderList, api.ProviderRPCParams{}, &status); err != nil {
		t.Fatal(err)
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
	if err := call(api.ProviderRm, api.ProviderRPCParams{Name: "gateway"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := call(api.ProviderKeyRm, api.ProviderRPCParams{Name: "anthropic"}, nil); err != nil {
		t.Fatal(err)
	}
	key, _ := json.Marshal(providerKey{Value: "fixture-secret", Hosts: []string{"openrouter.ai"}})
	if err := s.store.putLayerParts(map[string][]byte{providerKeyPart(defaultProfile, "openrouter"): key}); err != nil {
		t.Fatal(err)
	}
	if err := call(api.ProviderKeyRm, api.ProviderRPCParams{Name: "openrouter"}, nil); err != nil {
		t.Fatalf("remove migrated key without an alias: %v", err)
	}
	if key, err := s.providerKey(defaultProfile, "openrouter"); err != nil || key.Value != "" {
		t.Fatalf("migrated key remains: %v", err)
	}
	if err := call(api.ProviderOAuth, api.ProviderRPCParams{Name: "openrouter"}, nil); rpc.KindOf(err) != rpc.Invalid {
		t.Fatalf("unsupported sign-in: %v", err)
	}
}
