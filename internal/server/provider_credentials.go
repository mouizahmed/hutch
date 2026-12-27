package server

import (
	"encoding/json"
	"slices"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/keys"
)

var builtinProviderSpecs = agents.BuiltinProviders()
var builtinCredentialAdapters = agents.Builtin()

const openCodeGo = "opencode-go"
const openCodeConsole = "https://opencode.ai/console"

var openCodeGoAdapter = &agents.Adapter{
	Name: openCodeGo, Hosts: builtinProviderSpecs[openCodeGo].Hosts, TokenURL: openCodeConsole + "/auth/device/token",
	OAuth: &agents.OAuthSpec{Flow: agents.OAuthDevice, DeviceAPI: "opencode", ClientID: "opencode-cli",
		DeviceURL: openCodeConsole + "/auth/device/code", TokenURL: openCodeConsole + "/auth/device/token"},
}

func (s *Server) providerCredential(profile, provider, agent string) (providerKey, bool, error) {
	key, err := s.providerKey(profile, provider)
	if err != nil || provider != openCodeGo {
		return key, false, err
	}
	if key.Value != "" {
		sel, err := s.readSelection(profile, agent)
		if err != nil || sel.OpenCodeGo == agents.CredentialKey {
			return key, false, err
		}
		if sel.OpenCodeGo == "" {
			providerSelection, err := s.readSelection(profile, provider)
			if err != nil || providerSelection.Credential != agents.CredentialSignIn {
				return key, false, err
			}
		}
	}
	in, err := s.loadSignIn(profile, provider, primaryAccount)
	if err != nil || in == nil {
		return key, false, err
	}
	for _, sec := range in.secrets {
		if sec.Key == keys.Norm("access_token") {
			return providerKey{Value: sec.Real, Hosts: openCodeGoAdapter.Hosts, Placeholders: sec.Placeholders}, true, nil
		}
	}
	return key, false, nil
}

func providerFor(a *agents.Adapter, spec *agents.APIKeySpec, kind agents.CredentialKind) string {
	if a == nil {
		return ""
	}
	for id, kinds := range a.Providers {
		p, ok := builtinProviderSpecs[id]
		if id == openCodeGo || kind == agents.CredentialSignIn && borrowedSignIn(a, id) != "" {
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
