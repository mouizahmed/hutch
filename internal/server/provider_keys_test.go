package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestSeveralProviderKeys(t *testing.T) {
	s := newTestServer(t)
	call := adminAPI(t, s)
	keyA, keyB := "sk-ant-api03-first-secret-aaaa", "sk-ant-api03-second-secret-bbbb"
	held := func() api.Provider {
		var res api.ProvidersResult
		if err := json.Unmarshal(call("GET", "/v1/providers", "", http.StatusOK), &res); err != nil {
			t.Fatal(err)
		}
		for _, p := range res.Providers {
			if p.Name == "anthropic" {
				return p
			}
		}
		t.Fatal("no anthropic provider")
		return api.Provider{}
	}

	sealKey(t, s, "", "anthropic", keyA)
	envBefore := boxEnv(t, s, "default:claude")
	sealKey(t, s, "", "anthropic", keyB)
	if got := held().Keys; len(got) != 2 || got[0] != (api.ProviderKey{Hint: "aaaa"}) || got[1] != (api.ProviderKey{Hint: "bbbb", Active: true}) {
		t.Fatalf("keys after adding a second = %v", got)
	}
	// A key ending like another is refused, and a short one too.
	call("PUT", "/v1/providers/anthropic/key", `{"api_key":"sk-ant-api03-other-secret-bbbb"}`, http.StatusConflict)

	// Switching changes the real key and leaves the box's placeholder alone.
	call("PUT", "/v1/providers/anthropic/key/active", `{"hint":"aaaa"}`, http.StatusOK)
	if key, _ := s.providerKey(defaultProfile, "anthropic"); key.Value != keyA {
		t.Fatalf("key in use after switching = %q, want the first", key.Value)
	}
	if envAfter := boxEnv(t, s, "default:claude"); len(envAfter) != 1 || envAfter[0] != envBefore[0] {
		t.Fatalf("placeholder changed on switch: %v -> %v", envBefore, envAfter)
	}
	call("PUT", "/v1/providers/anthropic/key/active", `{"hint":"zzzz"}`, http.StatusNotFound)

	// Removing the key in use puts the other in its place; removing the last one leaves none.
	call("DELETE", "/v1/providers/anthropic/key", "", http.StatusOK)
	if p := held(); p.KeyHint != "bbbb" || len(p.Keys) != 1 {
		t.Fatalf("after removing the key in use: hint %q keys %v", p.KeyHint, p.Keys)
	}
	call("DELETE", "/v1/providers/anthropic/key", "", http.StatusOK)
	if p := held(); p.KeySet || len(p.Keys) != 0 {
		t.Fatalf("after removing the last key: %+v", p)
	}

	// A spare key can be removed by its hint without touching the one in use.
	sealKey(t, s, "", "anthropic", keyA)
	sealKey(t, s, "", "anthropic", keyB)
	call("DELETE", "/v1/providers/anthropic/key?hint=aaaa", "", http.StatusOK)
	if p := held(); p.KeyHint != "bbbb" || len(p.Keys) != 1 {
		t.Fatalf("after removing a spare: hint %q keys %v", p.KeyHint, p.Keys)
	}
}
