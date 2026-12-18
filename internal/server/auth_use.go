package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The selection points to a stored account by storage kind and account ID.
// The CLI selectors are aliases for the accounts available today.
type authMethod string

const (
	signInMethod authMethod = "login/" + primaryAccount
	apiKeyMethod authMethod = "auth/" + primaryAccount
)

func activeAuthPart(profile, agent string) string {
	return profileParts(profile) + "default-provider/" + agent
}

// Method remains part of the selection until boxes choose by provider.
type authSelection struct {
	Provider string     `json:"provider,omitempty"`
	Method   authMethod `json:"method"`
}

func encodeAuthSelection(a *agents.Adapter, method authMethod) []byte {
	var provider string
	switch method {
	case signInMethod:
		provider = providerFor(a, nil, agents.CredentialSignIn)
	case apiKeyMethod:
		if a != nil {
			provider = providerForKey(a, a.Name)
		}
	}
	data, _ := json.Marshal(authSelection{Provider: provider, Method: method})
	return data
}

// keepsSignIns is whether agent keeps a sign-in per account, one of them in
// use: every agent hutchd signs in to itself.
func keepsSignIns(a *agents.Adapter) bool { return a != nil && a.Agent() && a.OAuth != nil }

func selectsAuthMethod(a *agents.Adapter) bool {
	return a != nil && a.Agent() && a.APIKey != nil && len(a.APIKeys) == 0
}

func (s *Server) authMethods(profile string, a *agents.Adapter) ([]authMethod, authMethod, error) {
	if !selectsAuthMethod(a) {
		return nil, "", nil
	}
	rec, err := s.authRecord(profile, a.Name)
	if err != nil {
		return nil, "", err
	}
	files, err := s.store.layerPart(loginFilesPart(profile, a.Name))
	if err != nil {
		return nil, "", err
	}
	// Before selections were stored, a key could coexist with a sign-in
	// only if it was set afterward.
	var methods []authMethod
	if rec != nil && rec.Kind == "api_key" {
		methods = append(methods, apiKeyMethod)
	}
	if files.version != 0 {
		methods = append(methods, signInMethod)
	}
	switch len(methods) {
	case 0:
		return nil, "", nil
	case 1:
		return methods, methods[0], nil
	}
	p, err := s.store.layerPart(activeAuthPart(profile, a.Name))
	if err != nil {
		return nil, "", err
	}
	var selection authSelection
	if p.version != 0 {
		if err := json.Unmarshal(p.content, &selection); err != nil {
			return nil, "", err
		}
	}
	active := selection.Method
	if !slices.Contains(methods, active) {
		active = methods[0]
	}
	return methods, active, nil
}

// activeAuthRecords keeps all simultaneous credentials and only the active
// records for agents whose credentials are selected one at a time.
func (s *Server) activeAuthRecords(recs []authRecord) ([]authRecord, error) {
	set, err := s.adapters()
	if err != nil {
		return nil, err
	}
	out := recs[:0]
	for _, r := range recs {
		if r.Kind == "api_key" && !r.Slot {
			_, active, err := s.authMethods(r.Profile, set[r.Adapter])
			if err != nil {
				return nil, err
			}
			if active == signInMethod {
				continue
			}
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Server) authUse(ctx context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.AuthUseParams
	if err := rpc.Decode(raw, &p); err != nil {
		return nil, err
	}
	if p.Provider != "" {
		if p.Method != "" || p.Account != "" {
			return nil, rpc.Errorf(rpc.Invalid, "a default provider replaces the method and account: pick one")
		}
		return s.useProvider(p)
	}
	if p.Account != "" {
		p.Method = cmp.Or(p.Method, "sign-in")
	}
	methods := map[string]authMethod{"sign-in": signInMethod, "api-key": apiKeyMethod}
	method, ok := methods[p.Method]
	if !ok || p.Account != "" && method != signInMethod {
		return nil, rpc.Errorf(rpc.Invalid, "method must be sign-in or api-key, and an account is a sign-in's")
	}
	profile, live, err := s.selectAuth(p, method)
	if err != nil {
		return nil, err
	}
	// The selection is saved. Finish updating boxes if the caller disconnects.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	s.pushKeys(ctx, nil)
	used := cmp.Or(p.Account, p.Method)
	if live {
		// Boxes' placeholders now stand for the other account's tokens. An
		// inactive sign-in wasn't refreshed, so it may be due.
		s.checkProactiveRefreshes(ctx)
		s.pushLiveSwitch(ctx, profile, p.Name)
		return api.AuthUseResult{Profile: profile, Restart: []api.Thread{}}, nil
	}
	threads, err := s.rewriteAuthBoxes(ctx, profile, p.Name)
	if err != nil {
		return nil, fmt.Errorf("%s in %s now uses %s, but some boxes couldn't be updated (%w); try again or let the boxes sleep and wake", p.Name, profile, used, err)
	}
	return api.AuthUseResult{Profile: profile, Restart: threads}, nil
}

// liveSwitch is whether switching between agent's sign-ins needs no restart:
// the keys proxy's new table switches requests. Claude Code sends only its
// tokens; its oauthAccount is for display, and it re-reads its files. Codex
// and OpenCode send their ChatGPT account ID beside their token, which the
// proxy sets to the active sign-in's (accountHeaders). Antigravity's token file names its
// account, so its boxes get the other account's files, and their terminals
// restart.
func liveSwitch(agent string) bool {
	return agent == "claude" || agent == "codex" || agent == "opencode"
}

// useSignIn makes agent's stored sign-in to account the active one. Called with
// keysMu held.
func (s *Server) useSignIn(profile, agent, account string) error {
	cur, err := s.loadSignIn(profile, agent, primaryAccount)
	if err != nil {
		return err
	}
	if cur != nil && cur.label == account {
		return nil
	}
	next, err := s.storedSignIn(profile, agent, account)
	if err != nil {
		return err
	}
	if err := s.activateSignIn(profile, agent, next, false); err != nil {
		return err
	}
	s.loginWorks(profLogin(profile, agent))
	return nil
}

// pushLiveSwitch updates running boxes after a live switch between agent's
// sign-ins. Claude Code re-reads its files, so rewriting them shows the other
// account in /status. Codex keeps its sign-in in memory and, when it refreshes,
// saves the new tokens only over the auth.json it loaded, and loads one from
// disk only for its own account: rewriting the file under it would fail its
// next refresh. OpenCode imports its file into its database when a thread
// starts there, logging out the sign-in it imported before. Their boxes keep
// their files, whose placeholders the keys proxy now answers for the active
// account, and get the active one's when they next wake.
func (s *Server) pushLiveSwitch(ctx context.Context, profile, agent string) {
	if agent == "claude" {
		s.pushSelectedAuth(ctx, profile, agent)
	}
}

// selectAuth saves the selection, and reports whether it was a switch between
// sign-ins that running boxes take without restarting (see liveSwitch).
func (s *Server) selectAuth(p api.AuthUseParams, method authMethod) (string, bool, error) {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	profile, err := s.resolveProfile(p.Profile)
	if err != nil {
		return "", false, err
	}
	set, err := s.adapters()
	if err != nil {
		return "", false, err
	}
	a := set[p.Name]
	if !selectsAuthMethod(a) {
		// An agent whose keys are in use beside its sign-in (OpenCode) only
		// switches between its sign-ins.
		if !keepsSignIns(a) || p.Account == "" || method != signInMethod {
			return "", false, rpc.Errorf(rpc.Invalid, "%s does not support switching sign-in and API key", p.Name)
		}
		if err := s.useSignIn(profile, p.Name, p.Account); err != nil {
			return "", false, err
		}
		return profile, liveSwitch(p.Name), nil
	}
	methods, active, err := s.authMethods(profile, a)
	if err != nil {
		return "", false, err
	}
	if !slices.Contains(methods, method) {
		return "", false, rpc.Errorf(rpc.NotFound, "%s has no %s in %s", p.Name, p.Method, profile)
	}
	live := false
	if p.Account != "" {
		if err := s.useSignIn(profile, p.Name, p.Account); err != nil {
			return "", false, err
		}
		live = active == signInMethod && liveSwitch(p.Name)
	}
	if active == method {
		return profile, live, nil
	}
	_, _, err = s.store.putLayerPart(activeAuthPart(profile, p.Name), -1, encodeAuthSelection(a, method))
	return profile, live, err
}

// rewriteAuthBoxes applies the selected login like a profile move. Sleeping
// boxes get it on wake. Repeating a selection retries the writes and returns
// the terminals again so they can be restarted later.
func (s *Server) rewriteAuthBoxes(ctx context.Context, profile, agent string) ([]api.Thread, error) {
	boxes, err := s.store.boxes()
	if err != nil {
		return nil, err
	}
	restart := []api.Thread{}
	var failures []error
	for _, b := range boxes {
		if b.State != api.BoxRunning {
			continue
		}
		creds, err := s.store.boxCredentials(b.ID)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", b.ID, err))
			continue
		}
		if !granted(creds, profLogin(profile, agent)) {
			continue
		}
		w, err := s.worker(b.Worker)
		if err == nil && !s.proxied(ctx, w, b.ID) {
			continue
		}
		if err == nil {
			err = s.writeLogins(ctx, w, b.ID)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", b.ID, err))
			continue
		}
		for _, t := range b.Threads {
			if t.Agent == agent && t.State != api.ThreadExited {
				restart = append(restart, t)
			}
		}
	}
	return restart, errors.Join(failures...)
}

func (s *Server) pushSelectedAuth(ctx context.Context, profile, agent string) {
	if _, err := s.rewriteAuthBoxes(ctx, profile, agent); err != nil {
		log.Printf("auth: update boxes for %s in %s: %v", agent, profile, err)
	}
}

// useProvider makes p.Provider the default provider of agent p.Name. The
// method that picks between its sign-in and key stays as it was.
func (s *Server) useProvider(p api.AuthUseParams) (any, error) {
	set, err := s.adapters()
	if err != nil {
		return nil, err
	}
	a := set[p.Name]
	if a == nil || !a.Agent() {
		return nil, rpc.Errorf(rpc.NotFound, "no agent %q", p.Name)
	}
	profile, err := s.resolveProfile(p.Profile)
	if err != nil {
		return nil, err
	}
	choice, err := s.resolveNamedProvider(profile, a, p.Provider, "", true)
	if err != nil {
		return nil, err
	}
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	var method authMethod
	if _, active, err := s.authMethods(profile, a); err != nil {
		return nil, err
	} else {
		method = active
	}
	data, _ := json.Marshal(authSelection{Provider: choice.id, Method: method})
	if _, _, err := s.store.putLayerPart(activeAuthPart(profile, p.Name), -1, data); err != nil {
		return nil, err
	}
	return api.AuthUseResult{Profile: profile, Restart: []api.Thread{}}, nil
}
