package server

import (
	"encoding/json"
	"slices"

	"github.com/mouizahmed/hutch/internal/agents"
)

var builtinProviderSpecs = agents.BuiltinProviders()
var builtinCredentialAdapters = agents.Builtin()

func providerFor(a *agents.Adapter, spec *agents.APIKeySpec, kind agents.CredentialKind) string {
	if a == nil {
		return ""
	}
	for id, kinds := range a.Providers {
		p, ok := builtinProviderSpecs[id]
		if kind == agents.CredentialSignIn && borrowedSignIn(a, id) != "" {
			continue
		}
		if ok && slices.Contains(kinds, kind) && (spec == nil || p.KeyEnv == spec.Env) {
			return id
		}
	}
	return ""
}

func providerForKey(a *agents.Adapter, id string) string {
	if a == nil {
		return ""
	}
	if a.APIKey == nil || id != a.Name {
		return ""
	}
	return providerFor(a, a.APIKey, agents.CredentialKey)
}

func providerPart(profile, provider string) string {
	return profileParts(profile) + "providers/" + provider + "/"
}

type providerKey struct {
	Value string   `json:"value"`
	Hosts []string `json:"hosts"`
	// Placeholders stand for Value in boxes: one per provider, whichever
	// agent sends it. The first is the one boxes are given.
	Placeholders []string `json:"placeholders,omitempty"`
}

func providerKeyPart(profile, provider string) string {
	return providerPart(profile, provider) + "key"
}

func (s *Server) providerKey(profile, provider string) (providerKey, error) {
	var key providerKey
	p, err := s.store.layerPart(providerKeyPart(profile, provider))
	if err != nil || p.version == 0 {
		return key, err
	}
	return key, json.Unmarshal(p.content, &key)
}
