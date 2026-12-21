package server

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (s *Server) registerProviderRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/providers", s.withMachineAuth("admin", s.httpProviderList))
	mux.HandleFunc("POST /v1/providers", s.withMachineAuth("admin", s.httpProviderAdd))
	mux.HandleFunc("DELETE /v1/providers/{provider}", s.withMachineAuth("admin", s.httpProviderRm))
	mux.HandleFunc("PUT /v1/providers/{provider}/key", s.withMachineAuth("admin", s.httpProviderKeyPut))
	mux.HandleFunc("DELETE /v1/providers/{provider}/key", s.withMachineAuth("admin", s.httpProviderKeyRm))
	mux.HandleFunc("PUT /v1/providers/{provider}/key/active", s.withMachineAuth("admin", s.httpProviderKeyUse))
	mux.HandleFunc("POST /v1/providers/{provider}/oauth", s.withMachineAuth("admin", s.httpProviderOAuth))
	mux.HandleFunc("DELETE /v1/providers/{provider}/sign-ins", s.withMachineAuth("admin", s.httpProviderSignInRemove))
	mux.HandleFunc("PUT /v1/providers/{provider}/sign-ins/active", s.withMachineAuth("admin", s.httpProviderSignInUse))
	mux.HandleFunc("PUT /v1/agents/{agent}/provider", s.withMachineAuth("admin", s.httpAgentProvider))
}

// providerStatus is every provider of a credential profile ("" is the default
// profile): the six built-in ones and the custom ones, with whether each has a
// key, the accounts signed in to it, and the agents that can use it. It
// carries no secret.
func (s *Server) providerStatus(profile string) (api.ProvidersResult, error) {
	prof, err := s.resolveProfile(profile)
	if err != nil {
		return api.ProvidersResult{}, err
	}
	set := s.adapters()
	entries, err := s.collectAuthStatus(prof)
	if err != nil {
		return api.ProvidersResult{}, err
	}
	mcpSignIns, err := s.mcpOAuthSignIns(prof)
	if err != nil {
		return api.ProvidersResult{}, err
	}
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	recs, err := s.authRecords(prof)
	if err != nil {
		return api.ProvidersResult{}, err
	}
	var out []api.Provider
	for _, id := range builtinProviderOrder() {
		bp := builtinProviderSpecs[id]
		key, err := s.providerKey(prof, id)
		if err != nil {
			return api.ProvidersResult{}, err
		}
		spare, err := s.spareKeys(prof, id)
		if err != nil {
			return api.ProvidersResult{}, err
		}
		out = append(out, api.Provider{Name: id, Label: bp.Label, KeySet: key.Value != "", KeyHint: keyHint(key.Value), Keys: keyList(key.Value, spare), KeyURL: bp.KeyURL, KeyEnv: bp.KeyEnv, Hosts: slices.Clone(bp.Hosts)})
	}
	for _, r := range recs {
		if r.Kind != "provider" {
			continue
		}
		secs, err := s.authSecrets(prof, r.ID)
		if err != nil {
			return api.ProvidersResult{}, err
		}
		active := ""
		if len(secs) > 0 {
			active = secs[0].Real
		}
		spare, err := s.spareKeys(prof, strings.TrimPrefix(r.ID, "provider/"))
		if err != nil {
			return api.ProvidersResult{}, err
		}
		hint := keyHint(active)
		out = append(out, api.Provider{Name: strings.TrimPrefix(r.ID, "provider/"), Custom: true, KeySet: len(secs) > 0, KeyHint: hint, Keys: keyList(active, spare), KeyUpdated: r.Updated,
			Hosts: slices.Clone(r.Hosts), Protocol: r.Protocol, BaseURL: publicProviderURL(r.BaseURL), KeyEnv: r.Env})
	}
	agentCredentials := []api.AgentCredential{}
	for _, a := range set.Sorted() {
		if !a.Agent() {
			continue
		}
		credential, err := s.agentCredential(prof, a)
		if err != nil {
			return api.ProvidersResult{}, err
		}
		agentCredentials = append(agentCredentials, credential)
	}
	for i := range out {
		p := &out[i]
		p.SignIns, p.Agents, p.DefaultFor = []api.ProviderSignIn{}, []api.ProviderAgent{}, []string{}
		if p.Protocol == "http" {
			continue
		}
		for _, a := range set.Sorted() {
			if !a.Agent() {
				continue
			}
			if kinds := a.Providers[p.Name]; nativeProvider(a, p.Name) && !p.Custom {
				pa := api.ProviderAgent{Name: a.Name, Native: true}
				for _, k := range kinds {
					pa.Credentials = append(pa.Credentials, string(k))
				}
				p.Agents = append(p.Agents, pa)
			} else if slices.Contains(s.usableProviders(prof, a), p.Name) {
				p.Agents = append(p.Agents, api.ProviderAgent{Name: a.Name})
			}
			if s.defaultProvider(prof, a.Name) == p.Name {
				p.DefaultFor = append(p.DefaultFor, a.Name)
			}
			if p.Custom || !slices.Contains(a.Providers[p.Name], agents.CredentialSignIn) {
				continue
			}
			// Codex and OpenCode share their ChatGPT accounts: one sign-in, two
			// agents. OpenCode uses Claude Code's sign-in while Claude Code does.
			from := cmp.Or(borrowedSignIn(a, p.Name), a.Name)
			if from != a.Name {
				if held, err := s.borrowedSignInHeld(prof, a, p.Name); err != nil {
					return api.ProvidersResult{}, err
				} else if !held {
					continue
				}
			}
			for _, e := range entries {
				if e.Kind != "oauth" || e.Adapter != from || e.Health == "missing" {
					continue
				}
				at := slices.IndexFunc(p.SignIns, func(si api.ProviderSignIn) bool { return si.Account == e.Account })
				if at < 0 {
					p.SignIns = append(p.SignIns, api.ProviderSignIn{Account: e.Account, Health: e.Health, ExpiresAt: e.ExpiresAt})
					at = len(p.SignIns) - 1
				}
				p.SignIns[at].Agents = append(p.SignIns[at].Agents, a.Name)
				p.SignIns[at].Active = p.SignIns[at].Active || e.Active
			}
		}
	}
	return api.ProvidersResult{Profile: prof, Providers: out, Agents: agentCredentials, MCPSignIns: mcpSignIns}, nil
}

// publicProviderURL excludes URL credentials and query parameters from status.
func publicProviderURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// providerOf is one provider's status, for an answer after a change.
func (s *Server) providerOf(profile, name string) (api.Provider, error) {
	res, err := s.providerStatus(profile)
	if err != nil {
		return api.Provider{}, err
	}
	for _, p := range res.Providers {
		if p.Name == name {
			return p, nil
		}
	}
	return api.Provider{}, rpc.Errorf(rpc.NotFound, "no provider %q", name)
}

// allowedProfile is the credential profile a request names ("" is the default),
// when its token may use it.
func (s *Server) allowedProfile(r *http.Request, name string) (string, error) {
	prof, err := s.resolveProfile(strings.TrimSpace(name))
	if err == nil {
		err = s.allowProfile(r.Context(), prof)
	}
	return prof, err
}

// answerProvider answers a change to a provider with its status, or with err.
func (s *Server) answerProvider(w http.ResponseWriter, status int, profile, name string, err error) {
	var out api.Provider
	if err == nil {
		out, err = s.providerOf(profile, name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, status, out)
}

func (s *Server) httpProviderList(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	prof, err := s.allowedProfile(r, r.URL.Query().Get("profile"))
	var res api.ProvidersResult
	if err == nil {
		res, err = s.providerStatus(prof)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// httpProviderAdd adds a custom provider and seals its key.
func (s *Server) httpProviderAdd(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.ProviderAddParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	p.Name = strings.TrimPrefix(strings.TrimSpace(p.Name), "provider/")
	if _, ok := builtinProviderSpecs[p.Name]; ok {
		writeJSONError(w, http.StatusBadRequest, p.Name+" is a built-in provider: set its key with PUT /v1/providers/"+p.Name+"/key")
		return
	}
	rec, err := customProviderRecord(p)
	if err != nil {
		writeErr(w, rpc.Errorf(rpc.Invalid, "%v", err))
		return
	}
	if rec.Profile, err = s.allowedProfile(r, p.Profile); err == nil {
		err = s.storeProvider(r.Context(), rec, strings.TrimSpace(p.APIKey))
	}
	s.answerProvider(w, http.StatusCreated, rec.Profile, p.Name, err)
}

// httpProviderRm removes a custom provider and its key.
func (s *Server) httpProviderRm(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	name := r.PathValue("provider")
	if _, ok := builtinProviderSpecs[name]; ok {
		writeJSONError(w, http.StatusBadRequest, name+" is a built-in provider: remove its key with DELETE /v1/providers/"+name+"/key")
		return
	}
	prof, err := s.allowedProfile(r, r.URL.Query().Get("profile"))
	var rec *authRecord
	if err == nil {
		s.keysMu.Lock()
		rec, err = s.authRecord(prof, "provider/"+name)
		s.keysMu.Unlock()
	}
	if err == nil && rec == nil {
		err = rpc.Errorf(rpc.NotFound, "no custom provider %s in credential profile %s", name, prof)
	}
	if err == nil {
		err = s.removeProvider(r.Context(), prof, name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, authRemovedHTTPResponse{Removed: name})
}

func (s *Server) httpProviderKeyPut(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	name := r.PathValue("provider")
	p, err := decodeBody[api.ProviderKeyParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	prof, err := s.allowedProfile(r, p.Profile)
	value := strings.TrimSpace(p.APIKey)
	if err == nil {
		if e := validateAPIKeyValue(value); e != nil {
			err = rpc.Errorf(rpc.Invalid, "%v", e)
		}
	}
	if err == nil {
		err = s.addProviderKey(r.Context(), prof, name, value)
	}
	s.answerProvider(w, http.StatusOK, prof, name, err)
}

// httpProviderKeyUse makes one of a provider's keys the one in use.
func (s *Server) httpProviderKeyUse(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	name := r.PathValue("provider")
	p, err := decodeBody[api.ProviderKeyUseParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	prof, err := s.allowedProfile(r, p.Profile)
	if err == nil {
		err = s.useProviderKey(r.Context(), prof, name, p.Hint)
	}
	s.answerProvider(w, http.StatusOK, prof, name, err)
}

// httpProviderKeyRm removes the key with the given hint, or the one in use.
func (s *Server) httpProviderKeyRm(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	name := r.PathValue("provider")
	prof, err := s.allowedProfile(r, r.URL.Query().Get("profile"))
	if err == nil {
		err = s.removeKeyWithHint(r.Context(), prof, name, r.URL.Query().Get("hint"))
	}
	s.answerProvider(w, http.StatusOK, prof, name, err)
}

// removeCustomKey removes a custom provider's key, and keeps the provider.
func (s *Server) removeCustomKey(ctx context.Context, prof, name string) error {
	s.keysMu.Lock()
	rec, err := s.authRecord(prof, "provider/"+name)
	if err == nil && rec == nil {
		err = rpc.Errorf(rpc.NotFound, "no provider %q", name)
	}
	if err == nil {
		var secs []keys.Secret
		if secs, err = s.authSecrets(prof, rec.ID); err == nil && len(secs) == 0 {
			err = rpc.Errorf(rpc.NotFound, "no key for provider %q", name)
		}
	}
	if err == nil {
		err = s.store.deleteLayerPart(authKeysPart(prof, rec.ID))
	}
	s.keysMu.Unlock()
	if err != nil {
		return err
	}
	s.pushKeys(ctx, nil)
	s.pushAuthEnv(ctx, rec.grantLogin())
	return nil
}

// removeProviderKey removes a built-in provider's key, and its placeholders
// stop working in boxes.
func (s *Server) removeProviderKey(ctx context.Context, prof, name string) error {
	s.keysMu.Lock()
	key, err := s.providerKey(prof, name)
	if err == nil && key.Value == "" {
		err = rpc.Errorf(rpc.NotFound, "no %s key in credential profile %s", name, prof)
	}
	if err == nil {
		// Keep the placeholder identity so a newly sealed key works in
		// processes that still have the same provider placeholder.
		key.Value = ""
		data, _ := json.Marshal(key)
		_, _, err = s.store.putLayerPart(providerKeyPart(prof, name), -1, data)
	}
	s.keysMu.Unlock()
	if err != nil {
		return err
	}
	s.pushKeys(ctx, nil)
	s.pushProviderKeyBoxes(ctx, prof, name)
	return nil
}

// httpProviderOAuth starts a sign-in to a provider, through the first agent
// that signs in to it or the one named. It's finished through
// /v1/auth/oauth/{id}.
func (s *Server) httpProviderOAuth(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.ProviderOAuthParams](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	prof, err := s.allowedProfile(r, p.Profile)
	agent := ""
	if err == nil {
		agent, err = s.signInAgent(r.PathValue("provider"), p.Agent)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.serveOAuthStart(w, r, api.AuthOAuthStartParams{Adapter: agent, Profile: prof})
}

// httpAgentProvider sets the agent's default provider and credential.
func (s *Server) httpAgentProvider(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.AgentProviderParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(p.Provider) == "" {
		writeJSONError(w, http.StatusBadRequest, "provider is required")
		return
	}
	prof, err := s.allowedProfile(r, p.Profile)
	var res api.AuthUseResult
	if err == nil {
		res, err = s.useProvider(r.Context(), prof, r.PathValue("agent"), p.Provider, p.Credential)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// signInAgent validates an agent's sign-in belongs to the requested provider.
func (s *Server) signInAgent(provider, agent string) (string, error) {
	set := s.adapters()
	var names []string
	for _, a := range set.Sorted() {
		if a.Agent() && slices.Contains(a.Providers[provider], agents.CredentialSignIn) {
			names = append(names, a.Name)
		}
	}
	if len(names) == 0 {
		return "", rpc.Errorf(rpc.Invalid, "provider %s has no sign-in", provider)
	}
	if agent == "" {
		return names[0], nil
	}
	if !slices.Contains(names, agent) {
		return "", rpc.Errorf(rpc.Invalid, "%s cannot sign in to %s", agent, provider)
	}
	return agent, nil
}

func (s *Server) httpProviderSignInRemove(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	q := r.URL.Query()
	agent, err := s.signInAgent(r.PathValue("provider"), q.Get("agent"))
	if err == nil {
		var prof string
		if prof, err = s.allowedProfile(r, q.Get("profile")); err == nil {
			err = s.removeSignIn(r.Context(), prof, agent, q.Get("account"))
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, authRemovedHTTPResponse{Removed: agent})
}

func (s *Server) httpProviderSignInUse(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.ProviderSignInParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	agent, err := s.signInAgent(r.PathValue("provider"), p.Agent)
	var res api.AuthUseResult
	if err == nil {
		var prof string
		if prof, err = s.allowedProfile(r, p.Profile); err == nil {
			res, err = s.useAccount(r.Context(), prof, agent, p.Account)
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// keyHint is the last four characters of a key, enough to tell two keys apart.
func keyHint(key string) string {
	if len(key) < minAPIKeyLen {
		return ""
	}
	return key[len(key)-4:]
}

// builtinProviderOrder lists the built-in providers with the three that have
// sign-ins first, then the rest by name.
func builtinProviderOrder() []string {
	first := []string{"anthropic", "openai", "google"}
	rest := slices.DeleteFunc(slices.Sorted(maps.Keys(builtinProviderSpecs)), func(id string) bool { return slices.Contains(first, id) })
	return append(slices.DeleteFunc(first, func(id string) bool { _, ok := builtinProviderSpecs[id]; return !ok }), rest...)
}
