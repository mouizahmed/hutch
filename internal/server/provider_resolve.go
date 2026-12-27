package server

import (
	"cmp"
	"context"
	"encoding/json"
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
var providerKeyHeaders = map[string]string{"google": "X-Goog-Api-Key", "opencode-go": "X-Goog-Api-Key"}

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
	set := s.adapters()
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
	set := s.adapters()
	s.pushAuthEnv(ctx, providerGrant(profile, provider))
	for _, a := range set.Sorted() {
		if slices.Contains(a.Providers[provider], agents.CredentialKey) {
			s.pushSelectedAuth(ctx, profile, a.Name)
		}
	}
}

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
			if id == openCodeGo {
				if secrets, err := s.loginSecrets(profile, id); err != nil {
					return nil, err
				} else if len(secrets) > 0 {
					out = append(out, keys.Login{Name: profLogin(profile, id), Adapter: providerGrant(profile, id),
						Hosts: openCodeGoAdapter.Hosts, ExactHost: true, Headers: []string{providerKeyHeaders[id]},
						Secrets: secrets, TokenURL: openCodeGoAdapter.TokenURL, RefreshJSON: true})
				}
			}
			if key.Value == "" || len(key.Hosts) == 0 || len(key.Placeholders) == 0 {
				continue
			}
			var headers []string
			if h := providerKeyHeaders[id]; h != "" {
				headers = []string{h}
			}
			out = append(out, keys.Login{
				Name:      profLogin(profile, "providers/"+id),
				Adapter:   providerGrant(profile, id),
				Hosts:     key.Hosts,
				ExactHost: builtinProviderSpecs[id].ExactHost,
				Headers:   headers,
				Secrets:   []keys.Secret{{Key: keys.Norm(builtinProviderSpecs[id].KeyEnv), Real: key.Value, Placeholders: key.Placeholders}},
			})
		}
	}
	return out, nil
}

// agentUsesKey is whether a's thread works from provider's API key: it
// supports the provider natively with a key, and where it keeps a sign-in
// beside the key, the key is the one in use.
func (s *Server) agentUsesKey(profile string, a *agents.Adapter, provider string) (bool, error) {
	if !a.Agent() || provider == openCodeGo && !nativeProvider(a, provider) || !slices.Contains(a.Providers[provider], agents.CredentialKey) {
		return false, nil
	}
	signIn, err := s.usesSignIn(profile, a, provider)
	return !signIn, err
}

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
	set := s.adapters()
	profile, ids, err := s.grantedProviders(creds, set)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range ids {
		key, _, err := s.providerCredential(profile, id, "opencode")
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
	if _, known := builtinProviderSpecs[prefix]; !ok || !known || agentProviderCount(a) < 2 {
		return ""
	}
	return prefix
}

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
// prefix implies the provider and must agree with a native --provider. Without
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
		if choice.native && agentProviderCount(a) < 2 {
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
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "no provider %q in credential profile %s: add it there, with its base URL and protocol (anthropic or openai); usable: %s",
			name, profile, strings.Join(s.usableProviders(profile, a), ", "))
	}
	key, _, err := s.providerCredential(profile, name, a.Name)
	if err != nil {
		return providerChoice{}, err
	}
	// Through a gateway the prefix names the model's vendor, not a provider.
	if prefix := modelProvider(a, model); prefix != "" && prefix != name && nativeProvider(a, name) {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "model %s is a %s model, which disagrees with provider %s", model, prefix, name)
	}
	if nativeProvider(a, name) {
		signedIn, err := s.borrowedSignInHeld(profile, a, name)
		if err != nil {
			return providerChoice{}, err
		}
		if borrowedSignIn(a, name) == "" && slices.Contains(a.Providers[name], agents.CredentialSignIn) {
			files, err := s.store.layerPart(loginFilesPart(profile, a.Name))
			if err != nil {
				return providerChoice{}, err
			}
			signedIn = files.version != 0
		}
		if key.Value == "" && !signedIn {
			return providerChoice{}, rpc.Errorf(rpc.Invalid, "no %s credential in credential profile %s: sign in to %s, or add an API key", name, profile, cmp.Or(borrowedSignIn(a, name), a.Name))
		}
		return providerChoice{id: name, native: true}, nil
	}
	if protocol := endpointProtocol(a, bp, model); protocol != "" {
		if key.Value == "" || len(key.Placeholders) == 0 {
			return providerChoice{}, rpc.Errorf(rpc.Invalid, "no %s API key in credential profile %s: add one there", name, profile)
		}
		rec := &authRecord{ID: "providers/" + name, Kind: "provider", Profile: profile, Protocol: protocol, BaseURL: bp.Endpoints[protocol], Env: bp.KeyEnv}
		return providerChoice{id: name, rec: rec, ph: key.Placeholders[0]}, nil
	}
	return providerChoice{}, rpc.Errorf(rpc.Invalid, "agent %s can't use provider %s; usable: %s", a.Name, name, strings.Join(s.usableProviders(profile, a), ", "))
}

// OpenRouter's two endpoints let multi-protocol agents match the model's wire
// protocol while other native provider integrations keep their own routing.
func nativeProvider(a *agents.Adapter, name string) bool {
	return len(a.Providers[name]) != 0 && name != "openrouter" && (name != openCodeGo || a.Name == "opencode")
}

func agentProviderCount(a *agents.Adapter) int {
	n := len(a.Providers)
	if a.Name != "opencode" && len(a.Providers[openCodeGo]) != 0 {
		n--
	}
	return n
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

// Called with keysMu held.
func (s *Server) customProvider(profile string, a *agents.Adapter, name string, rec *authRecord, model string, allowModelLater bool) (providerChoice, error) {
	if rec.Protocol == "http" {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "provider %s has protocol http and cannot be used by agents", name)
	}
	if a.NoCustomProviders {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "agent %s can't use a custom provider", a.Name)
	}
	if a.ProviderNeedsModel && strings.TrimSpace(model) == "" && !allowModelLater {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "%s needs a model with a provider: use a model ID in the provider's format", a.Name)
	}
	secs, err := s.authSecrets(profile, rec.ID)
	if err != nil {
		return providerChoice{}, err
	}
	if rec.Kind != "provider" || len(secs) == 0 || len(secs[0].Placeholders) == 0 {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "no provider %q in credential profile %s: add it there, with its base URL and protocol (anthropic or openai)", name, profile)
	}
	if len(a.Protocols) > 0 && !slices.Contains(a.Protocols, rec.Protocol) {
		return providerChoice{}, rpc.Errorf(rpc.Invalid, "agent %s speaks %s, which is incompatible with provider %s (%s)",
			a.Name, strings.Join(a.Protocols, "/"), name, rec.Protocol)
	}
	return providerChoice{id: name, custom: true, rec: rec, ph: secs[0].Placeholders[0]}, nil
}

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
			if r.Kind == "provider" && r.Protocol != "http" && (len(a.Protocols) == 0 || slices.Contains(a.Protocols, r.Protocol)) {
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
	sel, _ := s.readSelection(profile, agent)
	return sel.Provider
}

// Called with keysMu held.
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
			}
			if choice.id == openCodeGo {
				_, signIn, err := s.providerCredential(profile, choice.id, a.Name)
				if !signIn || err != nil {
					result.Credential = "key"
					return result, err
				}
				result.Credential = "sign-in"
				in, err := s.loadSignIn(profile, openCodeGo, primaryAccount)
				if in != nil {
					result.Account = in.label
				}
				return result, err
			}
			if !choice.native {
				result.Credential = "key"
				return result, nil
			}
		}
	}
	_, active, err := s.heldCredentials(profile, a)
	if err != nil {
		return result, err
	}
	if result.Provider == "" {
		switch p := signInProvider(a); {
		case p == "":
			result.Provider = providerForKey(a, a.Name)
		case active != "" || agentProviderCount(a) == 1:
			result.Provider = p
		}
	}
	signIn, err := s.usesSignIn(profile, a, result.Provider)
	if err != nil {
		return result, err
	}
	if signIn {
		result.Credential = "sign-in"
		login, err := s.loadSignIn(profile, cmp.Or(borrowedSignIn(a, result.Provider), a.Name), primaryAccount)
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

func nativeLaunch(a *agents.Adapter, c providerChoice, model string) (providerLaunch, error) {
	if agentProviderCount(a) < 2 {
		return providerLaunch{model: model}, nil
	}
	if model == "" {
		// pi refuses --provider without a model, and OpenCode left to itself picks
		// its own free models: both run the adapter's model for the provider.
		i := slices.IndexFunc(a.Models, func(m string) bool { return strings.HasPrefix(m, c.id+"/") })
		if i < 0 {
			return providerLaunch{}, rpc.Errorf(rpc.Invalid, "%s needs a model with provider %s: use the provider's model ID", a.Name, c.id)
		}
		return providerLaunch{model: a.Models[i]}, nil
	}
	named := modelProvider(a, model) != ""
	switch {
	case named:
	case a.Name == "pi":
		return providerLaunch{model: model, args: []string{"--provider", c.id}}, nil
	case a.Name == "opencode":
		model = c.id + "/" + model
	}
	return providerLaunch{model: model}, nil
}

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
