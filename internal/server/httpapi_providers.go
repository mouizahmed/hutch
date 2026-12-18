package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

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
	set, err := s.adapters()
	if err != nil {
		return api.ProvidersResult{}, err
	}
	entries, err := s.collectAuthStatus(prof)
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
	for _, id := range slices.Sorted(maps.Keys(builtinProviderSpecs)) {
		bp := builtinProviderSpecs[id]
		key, err := s.providerKey(prof, id)
		if err != nil {
			return api.ProvidersResult{}, err
		}
		out = append(out, api.Provider{Name: id, Label: bp.Label, KeySet: key.Value != "", KeyURL: bp.KeyURL, KeyEnv: bp.KeyEnv, Hosts: slices.Clone(bp.Hosts)})
	}
	for _, r := range recs {
		if r.Kind != "provider" {
			continue
		}
		secs, err := s.authSecrets(prof, r.ID)
		if err != nil {
			return api.ProvidersResult{}, err
		}
		out = append(out, api.Provider{Name: strings.TrimPrefix(r.ID, "provider/"), Custom: true, KeySet: len(secs) > 0, KeyUpdated: r.Updated,
			Hosts: slices.Clone(r.Hosts), Protocol: r.Protocol, BaseURL: publicProviderURL(r.BaseURL)})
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
			// Codex and OpenCode share their ChatGPT accounts: one sign-in, two agents.
			for _, e := range entries {
				if e.Kind != "oauth" || e.Adapter != a.Name || e.Health == "missing" {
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
	return api.ProvidersResult{Profile: prof, Providers: out, Agents: agentCredentials}, nil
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

func (s *Server) httpProviderList(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	prof, err := s.resolveProfile(strings.TrimSpace(r.URL.Query().Get("profile")))
	if err == nil {
		err = s.allowProfile(r.Context(), prof)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	res, err := s.providerStatus(prof)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// sealAuth checks and stores a key the way hutch auth set does.
func (s *Server) sealAuth(ctx context.Context, p api.AuthSetParams) (string, error) {
	rec, err := s.authRecordFor(&p)
	if err != nil {
		return "", rpc.Errorf(rpc.Invalid, "%v", err)
	}
	if rec.Profile, err = s.resolveProfile(p.Profile); err != nil {
		return "", err
	}
	if err = s.allowProfile(ctx, rec.Profile); err != nil {
		return "", err
	}
	_, err = s.storeAuth(ctx, rec, p.APIKey)
	return rec.Profile, err
}

// httpProviderAdd adds a custom provider, as POST /v1/auth does with
// kind=provider.
func (s *Server) httpProviderAdd(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.AuthSetParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	p.Kind = "provider"
	p.Name = strings.TrimPrefix(strings.TrimSpace(p.Name), "provider/")
	if _, ok := builtinProviderSpecs[p.Name]; ok {
		writeJSONError(w, http.StatusBadRequest, p.Name+" is a built-in provider: set its key with PUT /v1/providers/"+p.Name+"/key")
		return
	}
	prof, err := s.sealAuth(r.Context(), p)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := s.providerOf(prof, p.Name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// httpProviderRm removes a custom provider and its key.
func (s *Server) httpProviderRm(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	name := r.PathValue("provider")
	if _, ok := builtinProviderSpecs[name]; ok {
		writeJSONError(w, http.StatusBadRequest, name+" is a built-in provider: remove its key with DELETE /v1/providers/"+name+"/key")
		return
	}
	profile := strings.TrimSpace(r.URL.Query().Get("profile"))
	prof, err := s.resolveProfile(profile)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err = s.allowProfile(r.Context(), prof); err != nil {
		writeErr(w, err)
		return
	}
	s.keysMu.Lock()
	rec, err := s.authRecord(prof, "provider/"+name)
	s.keysMu.Unlock()
	if err != nil {
		writeErr(w, err)
		return
	}
	if rec == nil {
		writeJSONError(w, http.StatusNotFound, "no custom provider "+name+" in credential profile "+prof)
		return
	}
	raw, _ := json.Marshal(api.AuthRmParams{Name: name, Kind: "provider", Profile: prof})
	if _, err := s.authRm(r.Context(), raw, nil); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, authRemovedHTTPResponse{Removed: name})
}

// providerKeySlot is the stored key that holds a built-in provider's API key:
// pi's slot for it, which beside the other agents' keys changes none of their
// choices of sign-in or key.
func providerKeySlot(provider string) string {
	pi := builtinCredentialAdapters["pi"]
	for _, slot := range pi.APIKeySlotOrder {
		if id := "pi:" + slot; providerForKey(pi, id) == provider {
			return id
		}
	}
	return ""
}

func (s *Server) httpProviderKeyPut(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	name := r.PathValue("provider")
	slot := providerKeySlot(name)
	p, err := decodeBody[api.ProviderKeyParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	var prof string
	if slot != "" {
		prof, err = s.sealAuth(r.Context(), api.AuthSetParams{Name: slot, Kind: "api_key", Profile: p.Profile, APIKey: p.APIKey})
	} else {
		prof, err = s.resolveProfile(p.Profile)
		if err == nil {
			err = s.allowProfile(r.Context(), prof)
		}
		if err == nil {
			if e := validateAPIKeyValue(strings.TrimSpace(p.APIKey)); e != nil {
				err = rpc.Errorf(rpc.Invalid, "%v", e)
			}
		}
		var rec *authRecord
		if err == nil {
			s.keysMu.Lock()
			rec, err = s.authRecord(prof, "provider/"+name)
			s.keysMu.Unlock()
		}
		if err == nil && (rec == nil || rec.Kind != "provider") {
			err = rpc.Errorf(rpc.NotFound, "no provider %q", name)
		}
		if err == nil {
			rec.Updated = time.Now().UTC()
			_, err = s.storeAuth(r.Context(), *rec, strings.TrimSpace(p.APIKey))
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := s.providerOf(prof, name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// httpProviderKeyRm removes a built-in provider's key from every login that
// holds it, so no agent still has one.
func (s *Server) httpProviderKeyRm(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	name := r.PathValue("provider")
	prof, err := s.resolveProfile(strings.TrimSpace(r.URL.Query().Get("profile")))
	if err != nil {
		writeErr(w, err)
		return
	}
	if err = s.allowProfile(r.Context(), prof); err != nil {
		writeErr(w, err)
		return
	}
	if _, builtin := builtinProviderSpecs[name]; !builtin {
		s.keysMu.Lock()
		rec, e := s.authRecord(prof, "provider/"+name)
		if e == nil && rec != nil && rec.Kind == "provider" {
			var secs []keys.Secret
			secs, e = s.authSecrets(prof, rec.ID)
			if e == nil && len(secs) == 0 {
				e = rpc.Errorf(rpc.NotFound, "no key for provider %q", name)
			}
			if e == nil {
				e = s.store.deleteLayerPart(authKeysPart(prof, rec.ID))
			}
		} else if e == nil {
			e = rpc.Errorf(rpc.NotFound, "no provider %q", name)
		}
		s.keysMu.Unlock()
		if e != nil {
			writeErr(w, e)
			return
		}
		s.pushKeys(r.Context(), nil)
		s.pushAuthEnv(r.Context(), profLogin(prof, rec.ID))
		out, e := s.providerOf(prof, name)
		if e != nil {
			writeErr(w, e)
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	s.keysMu.Lock()
	recs, err := s.authRecords(prof)
	s.keysMu.Unlock()
	if err != nil {
		writeErr(w, err)
		return
	}
	s.keysMu.Lock()
	key, err := s.providerKey(prof, name)
	s.keysMu.Unlock()
	if err != nil {
		writeErr(w, err)
		return
	}
	removed := key.Value != ""
	for _, rec := range recs {
		if rec.Kind != "api_key" || rec.Provider != name {
			continue
		}
		raw, _ := json.Marshal(api.AuthRmParams{Name: rec.ID, Kind: "api_key", Profile: prof})
		if _, err := s.authRm(r.Context(), raw, nil); err != nil {
			writeErr(w, err)
			return
		}
		removed = true
	}
	// A migrated custom provider can have a key without an agent alias.
	if key.Value != "" {
		s.keysMu.Lock()
		err = s.store.deleteLayerPart(providerKeyPart(prof, name))
		s.keysMu.Unlock()
		if err != nil {
			writeErr(w, err)
			return
		}
		s.pushKeys(r.Context(), nil)
	}
	if removed {
		for _, a := range builtinCredentialAdapters.Sorted() {
			if slices.Contains(a.Providers[name], agents.CredentialSignIn) {
				s.pushSelectedAuth(r.Context(), prof, a.Name)
			}
		}
	}
	if !removed {
		writeJSONError(w, http.StatusNotFound, "no "+name+" key in credential profile "+prof)
		return
	}
	out, err := s.providerOf(prof, name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// httpProviderOAuth starts a sign-in to a provider, through the first agent
// that signs in to it or the one named. It's finished through
// /v1/auth/oauth/{id}.
func (s *Server) httpProviderOAuth(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	name := r.PathValue("provider")
	p, err := decodeBody[api.ProviderOAuthParams](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	prof, err := s.resolveProfile(p.Profile)
	if err == nil {
		err = s.allowProfile(r.Context(), prof)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	p.Profile = prof
	set, err := s.adapters()
	if err != nil {
		writeErr(w, err)
		return
	}
	var agent string
	var names []string
	for _, a := range set.Sorted() {
		if a.Agent() && slices.Contains(a.Providers[name], agents.CredentialSignIn) {
			names = append(names, a.Name)
		}
	}
	switch {
	case len(names) == 0:
		writeJSONError(w, http.StatusBadRequest, "provider "+name+" has no sign-in: give it an API key")
		return
	case p.Agent == "":
		agent = names[0]
	case slices.Contains(names, p.Agent):
		agent = p.Agent
	default:
		writeJSONError(w, http.StatusBadRequest, p.Agent+" doesn't sign in to "+name+"; use one of: "+strings.Join(names, ", "))
		return
	}
	s.serveOAuthStart(w, r, api.AuthOAuthStartParams{Adapter: agent, Profile: p.Profile})
}

// httpAgentProvider makes a provider the agent's default in a profile, as
// PUT /v1/auth/use with a provider does.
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
	prof, err := s.resolveProfile(p.Profile)
	if err == nil {
		err = s.allowProfile(r.Context(), prof)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	raw, _ := json.Marshal(api.AuthUseParams{Name: r.PathValue("agent"), Profile: prof, Provider: p.Provider, Credential: p.Credential})
	res, err := s.authUse(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// signInAgent validates an agent's sign-in belongs to the requested provider.
func (s *Server) signInAgent(provider, agent string) (string, error) {
	set, err := s.adapters()
	if err != nil {
		return "", err
	}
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
	if err != nil {
		writeErr(w, err)
		return
	}
	prof, err := s.resolveProfile(q.Get("profile"))
	if err == nil {
		err = s.allowProfile(r.Context(), prof)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	raw, _ := json.Marshal(api.AuthRmParams{Name: agent, Kind: "oauth", Profile: prof, Account: q.Get("account")})
	if _, err := s.authRm(r.Context(), raw, nil); err != nil {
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
	if err != nil {
		writeErr(w, err)
		return
	}
	prof, err := s.resolveProfile(p.Profile)
	if err == nil {
		err = s.allowProfile(r.Context(), prof)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	raw, _ := json.Marshal(api.AuthUseParams{Name: agent, Profile: prof, Method: "sign-in", Account: p.Account})
	res, err := s.authUse(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
