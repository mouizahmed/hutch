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
}
