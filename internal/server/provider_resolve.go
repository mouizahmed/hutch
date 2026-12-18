package server

import (
	"cmp"
	"context"
	"encoding/json"
	"log"
	"maps"
	"slices"
	"strings"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A built-in provider's key has one placeholder, one variable in
// /etc/hutch/env and one login in the keys table, whichever agent sends it. A
// box is granted it by name ("work:providers/openrouter") or through an agent
// that uses it natively: custom providers keep their "provider/<name>".

// providerKeyHeaders are the request headers a provider's key goes in besides
// keys.AuthHeaders.
var providerKeyHeaders = map[string]string{"google": "X-Goog-Api-Key"}

func providerGrant(profile, provider string) string { return profLogin(profile, "providers/"+provider) }

// storeProviderKey seals a built-in provider key without changing the agents'
// selected credentials or the placeholders of an existing key.
func (s *Server) storeProviderKey(ctx context.Context, profile, name, value string, hosts []string) error {
	s.keysMu.Lock()
	prof, err := s.resolveProfile(s.currentProfile(profile))
	if err == nil {
		err = s.putProviderKey(prof, name, value, hosts)
	}
	s.keysMu.Unlock()
	if err != nil {
		return err
	}
	s.pushKeys(ctx, nil)
	s.pushProviderKeyBoxes(ctx, prof, name)
	return nil
}

func (s *Server) putProviderKey(profile, name, value string, hosts []string) error {
	key, err := s.providerKey(profile, name)
	if err != nil {
		return err
	}
	set, err := s.adapters()
	if err != nil {
		return err
	}
	put := map[string][]byte{}
	if key.Value == "" {
		if err := s.preserveSignInSelections(profile, name, set, put); err != nil {
			return err
		}
	}
	if len(key.Placeholders) == 0 || key.Value != value && keys.IsJWT(value) {
		key.Placeholders = append([]string{keys.Placeholder(value)}, key.Placeholders...)
	}
	if key.Value == value {
		for _, host := range key.Hosts {
			if !slices.Contains(hosts, host) {
				hosts = append(hosts, host)
			}
		}
	}
	key.Value, key.Hosts = value, hosts
	put[providerKeyPart(profile, name)], _ = json.Marshal(key)
	return s.store.putLayerParts(put)
}

func (s *Server) pushProviderKeyBoxes(ctx context.Context, profile, provider string) {
	set, err := s.adapters()
	if err != nil {
		log.Printf("provider key: update %s boxes in %s: %v", provider, profile, err)
		return
	}
	s.pushAuthEnv(ctx, providerGrant(profile, provider))
	for _, a := range set.Sorted() {
		if slices.Contains(a.Providers[provider], agents.CredentialKey) {
			s.pushSelectedAuth(ctx, profile, a.Name)
		}
	}
}

// ensureProviderPlaceholders gives every stored provider key its placeholder.
func (s *Server) ensureProviderPlaceholders() error {
	names, err := s.profileNames()
	if err != nil {
		return err
	}
	put := map[string][]byte{}
	for _, profile := range names {
		for id := range builtinProviderSpecs {
			key, err := s.providerKey(profile, id)
			if err != nil {
				return err
			}
			if key.Value == "" || len(key.Placeholders) > 0 {
				continue
			}
			key.Placeholders = []string{keys.Placeholder(key.Value)}
			put[providerKeyPart(profile, id)], _ = json.Marshal(key)
		}
	}
	if len(put) == 0 {
		return nil
	}
	return s.store.putLayerParts(put)
}

// providerLogins are the keys table's logins for every profile's built-in
// provider keys.
func (s *Server) providerLogins() ([]keys.Login, error) {
	names, err := s.profileNames()
	if err != nil {
		return nil, err
	}
	var out []keys.Login
	for _, profile := range names {
		for _, id := range slices.Sorted(maps.Keys(builtinProviderSpecs)) {
			key, err := s.providerKey(profile, id)
			if err != nil {
				return nil, err
			}
			if key.Value == "" || len(key.Hosts) == 0 || len(key.Placeholders) == 0 {
				continue
			}
			var headers []string
			if h := providerKeyHeaders[id]; h != "" {
				headers = []string{h}
			}
			out = append(out, keys.Login{
				Name:    profLogin(profile, "providers/"+id),
				Adapter: providerGrant(profile, id),
				Hosts:   key.Hosts,
				Headers: headers,
				Secrets: []keys.Secret{{Key: keys.Norm(builtinProviderSpecs[id].KeyEnv), Real: key.Value, Placeholders: key.Placeholders}},
			})
		}
	}
	return out, nil
}

// agentUsesKey is whether a's thread works from provider's API key: it
// supports the provider natively with a key, and where it keeps a sign-in
// beside the key, the key is the one in use.
func (s *Server) agentUsesKey(profile string, a *agents.Adapter, provider string) (bool, error) {
	if !a.Agent() || !slices.Contains(a.Providers[provider], agents.CredentialKey) {
		return false, nil
	}
	_, active, err := s.authMethods(profile, a)
	return active != signInMethod || !slices.Contains(a.Providers[provider], agents.CredentialSignIn), err
}

// grantedProviders are the built-in providers whose keys creds give a box, in
// creds' profile: those it's granted by name and those an agent it's granted
// works from natively.
func (s *Server) grantedProviders(creds []string, set agents.Set) (string, []string, error) {
	profile := keys.GrantProfile(creds)
	if profile == "" {
		return "", nil, nil
	}
	var out []string
	for _, id := range slices.Sorted(maps.Keys(builtinProviderSpecs)) {
		ok := slices.Contains(creds, providerGrant(profile, id))
		for _, a := range set.Sorted() {
			if ok || !keys.Granted(creds, profLogin(profile, a.Name)) {
				continue
			}
			var err error
			if ok, err = s.agentUsesKey(profile, a, id); err != nil {
				return "", nil, err
			}
		}
		if ok {
			out = append(out, id)
		}
	}
	return profile, out, nil
}

// withProviderGrants is creds and the providers they give a box, for the keys
// table.
func (s *Server) withProviderGrants(creds []string, set agents.Set) ([]string, error) {
	profile, ids, err := s.grantedProviders(creds, set)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(creds)
	for _, id := range ids {
		if g := providerGrant(profile, id); !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	return out, nil
}

// providerEnv is KEY=VALUE lines (placeholders only) for the variables of the
// provider keys creds give a box; unused is the same variables' names where
// an agent's thread doesn't use the key.
func (s *Server) providerEnv(creds []string, a *agents.Adapter) (lines, unused []string, err error) {
	set, err := s.adapters()
	if err != nil {
		return nil, nil, err
	}
	profile, ids, err := s.grantedProviders(creds, set)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range ids {
		key, err := s.providerKey(profile, id)
		if err != nil {
			return nil, nil, err
		}
		if key.Value == "" || len(key.Placeholders) == 0 {
			continue
		}
		env := builtinProviderSpecs[id].KeyEnv
		lines = append(lines, env+"="+key.Placeholders[0])
		if a == nil {
			continue
		}
		uses, err := s.agentUsesKey(profile, a, id)
		if err != nil {
			return nil, nil, err
		}
		if !uses && !slices.Contains(unused, env) {
			unused = append(unused, env)
		}
	}
	return lines, unused, nil
}

// modelProvider is the provider a model ID names, for an agent that works from
// several ("anthropic/claude-sonnet-5-5"), or "".
func modelProvider(a *agents.Adapter, model string) string {
	prefix, _, ok := strings.Cut(model, "/")
	if _, known := builtinProviderSpecs[prefix]; !ok || !known || len(a.Providers) < 2 {
		return ""
	}
	return prefix
}

// providerChoice is where a thread's model requests go.
type providerChoice struct {
	id string
	// native: the agent reaches the provider itself, with the key or sign-in
	// it already has. Otherwise rec is the endpoint it's pointed at.
	native bool
	// implied: the provider came from the model's prefix or the profile's
	// default, not from --provider.
	implied bool
	// custom: rec is a user-defined provider, granted as "provider/<name>".
	custom bool
	rec    *authRecord
	ph     string
}

// resolveProvider decides where agent's thread in profile sends its requests.
// --provider names any provider: the native path when the agent supports it,
// else the endpoint path when the provider has an endpoint in a protocol the
// agent speaks. For an agent that works from several providers, a model
// prefix implies the provider and must agree with --provider. Without
// either, the profile's default provider applies, falling back to the agent's
// own credentials when it no longer resolves. A zero choice means no change.
func (s *Server) resolveProvider(profile string, a *agents.Adapter, provider, model string) (providerChoice, error) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		if prefix := modelProvider(a, model); prefix != "" {
			if nativeProvider(a, prefix) {
				return providerChoice{id: prefix, native: true, implied: true}, nil
			}
			choice, err := s.resolveNamedProvider(profile, a, prefix, model, false)
			choice.implied = true
			return choice, err
		}
		def := s.defaultProvider(profile, a.Name)
		if def == "" {
			return providerChoice{}, nil
		}
		choice, err := s.resolveNamedProvider(profile, a, def, model, false)
		if err != nil {
			return providerChoice{}, nil
		}
		choice.implied = true
		if choice.native && len(a.Providers) < 2 {
			return providerChoice{}, nil
		}
		return choice, nil
	}
	return s.resolveNamedProvider(profile, a, provider, model, false)
}

func (s *Server) resolveNamedProvider(profile string, a *agents.Adapter, provider, model string, allowModelLater bool) (providerChoice, error) {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	return s.namedProvider(profile, a, provider, model, allowModelLater)
}

func (s *Server) namedProvider(profile string, a *agents.Adapter, provider, model string, allowModelLater bool) (providerChoice, error) {
	name := strings.TrimPrefix(provider, "provider/")
	if !validAuthToken(name) {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "invalid provider name %q", provider)
	}
	rec, err := s.authRecord(profile, "provider/"+name)
	if err != nil {
		return providerChoice{}, err
	}
	if rec != nil {
		return s.customProvider(profile, a, name, rec, model, allowModelLater)
	}
	bp, ok := builtinProviderSpecs[name]
	if !ok {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "no provider %q in credential profile %s: hutch auth provider add %s --profile %s --base-url ... --protocol anthropic|openai; usable: %s",
			name, profile, name, profile, strings.Join(s.usableProviders(profile, a), ", "))
	}
	key, err := s.providerKey(profile, name)
	if err != nil {
		return providerChoice{}, err
	}
	if prefix := modelProvider(a, model); prefix != "" && prefix != name {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "model %s is a %s model, which disagrees with --provider %s", model, prefix, name)
	}
	if nativeProvider(a, name) {
		signedIn := false
		if slices.Contains(a.Providers[name], agents.CredentialSignIn) {
			files, err := s.store.layerPart(loginFilesPart(profile, a.Name))
			if err != nil {
				return providerChoice{}, err
			}
			signedIn = files.version != 0
		}
		if key.Value == "" && !signedIn {
			return providerChoice{}, rpc.Errorf(rpc.Invalid, "no %s credential in credential profile %s: hutch auth set %s or hutch login %s --profile %s", name, profile, name, a.Name, profile)
		}
		return providerChoice{id: name, native: true}, nil
	}
	if protocol := endpointProtocol(a, bp, model); protocol != "" {
		if key.Value == "" || len(key.Placeholders) == 0 {
			return providerChoice{}, rpc.Errorf(rpc.Invalid, "no %s API key in credential profile %s: hutch auth set %s --profile %s", name, profile, name, profile)
		}
		rec := &authRecord{ID: "providers/" + name, Kind: "provider", Profile: profile, Protocol: protocol, BaseURL: bp.Endpoints[protocol], Env: bp.KeyEnv}
		return providerChoice{id: name, rec: rec, ph: key.Placeholders[0]}, nil
	}
	return providerChoice{}, rpc.Errorf(rpc.Invalid, "agent %s can't use provider %s; usable: %s", a.Name, name, strings.Join(s.usableProviders(profile, a), ", "))
}

// OpenRouter's two endpoints let multi-protocol agents match the model's wire
// protocol while other native provider integrations keep their own routing.
func nativeProvider(a *agents.Adapter, name string) bool {
	return len(a.Providers[name]) != 0 && name != "openrouter"
}

func endpointProtocol(a *agents.Adapter, bp agents.BuiltinProvider, model string) string {
	if a.NoCustomProviders {
		return ""
	}
	model = strings.ToLower(strings.TrimSpace(model))
	preferred := ""
	if model != "" {
		preferred = "openai"
		if i := strings.LastIndexByte(model, '/'); i >= 0 {
			model = model[i+1:]
		}
		if model == "claude" || strings.HasPrefix(model, "claude-") {
			preferred = "anthropic"
		}
	}
	if bp.Endpoints[preferred] != "" && slices.Contains(a.Protocols, preferred) {
		return preferred
	}
	for _, protocol := range a.Protocols {
		if bp.Endpoints[protocol] != "" {
			return protocol
		}
	}
	return ""
}

// customProvider checks a user-defined provider suits the agent. Called with
// keysMu held.
func (s *Server) customProvider(profile string, a *agents.Adapter, name string, rec *authRecord, model string, allowModelLater bool) (providerChoice, error) {
	if a.NoCustomProviders {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "agent %s can't use a custom provider", a.Name)
	}
	if a.Name == "pi" && strings.TrimSpace(model) == "" && !allowModelLater {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "pi requires --model with --provider; use a model ID in the provider's format")
	}
	secs, err := s.authSecrets(profile, rec.ID)
	if err != nil {
		return providerChoice{}, err
	}
	if rec.Kind != "provider" || len(secs) == 0 || len(secs[0].Placeholders) == 0 {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "no provider %q in credential profile %s: hutch auth provider add %s --profile %s --base-url ... --protocol anthropic|openai", name, profile, name, profile)
	}
	if len(a.Protocols) > 0 && !slices.Contains(a.Protocols, rec.Protocol) {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "agent %s speaks %s, which is incompatible with provider %s (%s)",
			a.Name, strings.Join(a.Protocols, "/"), name, rec.Protocol)
	}
	return providerChoice{id: name, custom: true, rec: rec, ph: secs[0].Placeholders[0]}, nil
}

// usableProviders are the providers a can be pointed at in profile.
func (s *Server) usableProviders(profile string, a *agents.Adapter) []string {
	var out []string
	for id, bp := range builtinProviderSpecs {
		if nativeProvider(a, id) {
			out = append(out, id)
			continue
		}
		for _, protocol := range a.Protocols {
			if _, ok := bp.Endpoints[protocol]; ok && !a.NoCustomProviders {
				out = append(out, id)
				break
			}
		}
	}
	if recs, err := s.authRecords(profile); err == nil && !a.NoCustomProviders {
		for _, r := range recs {
			if r.Kind == "provider" && (len(a.Protocols) == 0 || slices.Contains(a.Protocols, r.Protocol)) {
				out = append(out, strings.TrimPrefix(r.ID, "provider/"))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// defaultProvider is the provider the profile's default for agent names, or
// "".
func (s *Server) defaultProvider(profile, agent string) string {
	selection, _ := s.readAuthSelection(profile, agent)
	return selection.Provider
}

// agentCredential reports the default route. Called with keysMu held.
func (s *Server) agentCredential(profile string, a *agents.Adapter) (api.AgentCredential, error) {
	result := api.AgentCredential{Name: a.Name}
	model := s.profileModel(profile, a.Name)
	provider := cmp.Or(modelProvider(a, model), s.defaultProvider(profile, a.Name))
	if provider != "" {
		choice, err := s.namedProvider(profile, a, provider, model, true)
		if err == nil {
			result.Provider = choice.id
			if !choice.native {
				result.Protocol = choice.rec.Protocol
				result.Credential = "key"
				return result, nil
			}
		}
	}
	_, active, err := s.authMethods(profile, a)
	if err != nil {
		return result, err
	}
	if result.Provider == "" {
		if active == signInMethod || a.Name == "opencode" && active == apiKeyMethod {
			result.Provider = providerFor(a, nil, agents.CredentialSignIn)
		} else if len(a.Providers) == 1 || a.Name == "pi" {
			result.Provider = providerForKey(a, a.Name)
		}
	}
	if slices.Contains(a.Providers[result.Provider], agents.CredentialSignIn) && active == signInMethod {
		result.Credential = "sign-in"
		login, err := s.loadSignIn(profile, a.Name, primaryAccount)
		if login != nil {
			result.Account = login.label
		}
		return result, err
	}
	if result.Provider != "" {
		key, err := s.providerKey(profile, result.Provider)
		if key.Value != "" {
			result.Credential = "key"
		}
		return result, err
	}
	return result, nil
}

// nativeLaunch points a multi-provider agent at provider with its own flags.
func nativeLaunch(a *agents.Adapter, c providerChoice, model string) (providerLaunch, error) {
	if len(a.Providers) < 2 {
		return providerLaunch{model: model}, nil
	}
	named := modelProvider(a, model) != ""
	switch a.Name {
	case "pi":
		if named {
			return providerLaunch{model: model}, nil
		}
		return providerLaunch{model: model, args: []string{"--provider", c.id}}, nil
	case "opencode":
		if model == "" && !c.implied {
			return providerLaunch{}, rpc.Errorf(rpc.Invalid, "opencode requires --model with --provider; use the provider's model ID")
		}
		if model != "" && !named {
			model = c.id + "/" + model
		}
	}
	return providerLaunch{model: model}, nil
}

// grantProvider gives a box the provider's key if its grants don't already.
func (s *Server) grantProvider(ctx context.Context, box, profile, provider string, creds []string, set agents.Set) error {
	_, ids, err := s.grantedProviders(creds, set)
	if err != nil || slices.Contains(ids, provider) {
		return err
	}
	grant := providerGrant(profile, provider)
	if err := s.addGrant(ctx, box, grant); err != nil {
		return err
	}
	s.pushKeys(ctx, nil)
	s.pushAuthEnv(ctx, grant)
	return nil
}

// unusedProviderEnv names the variables in /etc/hutch/env that a thread of a
// mustn't see: provider keys it doesn't use, which would stop Claude Code at
// "use this API key?" and take over from its own sign-in.
func (s *Server) unusedProviderEnv(creds []string, a *agents.Adapter) ([]string, error) {
	if a == nil {
		return nil, nil
	}
	_, unused, err := s.providerEnv(creds, a)
	return unused, err
}
