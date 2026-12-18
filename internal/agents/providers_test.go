package agents

import (
	"slices"
	"testing"
)

func TestBuiltinProviders(t *testing.T) {
	providers := BuiltinProviders()
	slots := Builtin()["pi"].APIKeys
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
	for id, want := range map[string]string{
		"google":  "https://generativelanguage.googleapis.com/v1beta/openai",
		"xai":     "https://api.x.ai/v1",
		"mistral": "https://api.mistral.ai/v1",
	} {
		if got := providers[id].Endpoints["openai"]; got != want {
			t.Errorf("%s OpenAI endpoint = %q, want %q", id, got, want)
		}
	}
}
