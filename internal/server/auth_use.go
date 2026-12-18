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
	return keepsSignIns(a) && (providerFor(a, nil, agents.CredentialSignIn) != "" || a.APIKey != nil && len(a.APIKeys) == 0)
}

func (s *Server) readAuthSelection(profile, agent string) (authSelection, error) {
	var selection authSelection
	p, err := s.store.layerPart(activeAuthPart(profile, agent))
	if err == nil && p.version != 0 {
		err = json.Unmarshal(p.content, &selection)
	}
	return selection, err
}

func (s *Server) authMethods(profile string, a *agents.Adapter) ([]authMethod, authMethod, error) {
	if !selectsAuthMethod(a) {
		return nil, "", nil
	}
	provider := providerFor(a, nil, agents.CredentialSignIn)
	var hasKey bool
	if provider != "" {
		key, err := s.providerKey(profile, provider)
		if err != nil {
			return nil, "", err
		}
		hasKey = key.Value != ""
	} else {
		rec, err := s.authRecord(profile, a.Name)
		if err != nil {
			return nil, "", err
		}
		hasKey = rec != nil && rec.Kind == "api_key"
	}
	return s.availableAuthMethods(profile, a.Name, hasKey)
}

func (s *Server) availableAuthMethods(profile, agent string, hasKey bool) ([]authMethod, authMethod, error) {
	files, err := s.store.layerPart(loginFilesPart(profile, agent))
	if err != nil {
		return nil, "", err
	}
	var methods []authMethod
	if hasKey {
		methods = append(methods, apiKeyMethod)
	}
	if files.version != 0 {
		methods = append(methods, signInMethod)
	}
	if len(methods) < 2 {
		if len(methods) == 1 {
			return methods, methods[0], nil
		}
		return nil, "", nil
	}
	selection, err := s.readAuthSelection(profile, agent)
	if selection.Method == signInMethod {
		return methods, signInMethod, err
	}
	return methods, apiKeyMethod, err
}

// preserveSignInSelections records the effective sign-in before the first
// key (including a replacement for a removed key) makes both kinds available.
func (s *Server) preserveSignInSelections(profile, provider string, set agents.Set, put map[string][]byte) error {
	for _, a := range set.Sorted() {
		if !slices.Contains(a.Providers[provider], agents.CredentialSignIn) {
			continue
		}
		_, active, err := s.authMethods(profile, a)
		if err != nil {
			return err
		}
		if active != signInMethod {
			continue
		}
		selection, err := s.readAuthSelection(profile, a.Name)
		if err != nil {
			return err
		}
		selection.Method = signInMethod
		put[activeAuthPart(profile, a.Name)], _ = json.Marshal(selection)
	}
	return nil
}

// migrateAuthSelections captures the old alias-based choice before aliases
// are retired. Preserve an unset provider for agents whose own defaults apply.
func (s *Server) migrateAuthSelections() error {
	const marker = "migration/auth-selections"
	done, err := s.store.layerPart(marker)
	if err != nil || done.version != 0 {
		return err
	}
	names, err := s.profileNames()
	if err != nil {
		return err
	}
	set, err := s.adapters()
	if err != nil {
		return err
	}
	put := map[string][]byte{marker: []byte("true")}
	for _, profile := range names {
		for _, a := range set.Sorted() {
			if !a.Agent() {
				continue
			}
			selection, err := s.readAuthSelection(profile, a.Name)
			if err != nil {
				return err
			}
			if a.Name == "opencode" {
				// OpenCode used its imported ChatGPT login alongside other
				// providers' keys. Preserve it for OpenAI when present.
				files, err := s.store.layerPart(loginFilesPart(profile, a.Name))
				if err != nil {
					return err
				}
				if files.version != 0 {
					selection.Method = signInMethod
				} else {
					selection.Method = apiKeyMethod
				}
			} else if selectsAuthMethod(a) {
				rec, err := s.authRecord(profile, a.Name)
				if err != nil {
					return err
				}
				_, selection.Method, err = s.availableAuthMethods(profile, a.Name, rec != nil && rec.Kind == "api_key")
				if err != nil {
					return err
				}
			} else if len(a.Providers) != 0 {
				selection.Method = apiKeyMethod
			}
			put[activeAuthPart(profile, a.Name)], _ = json.Marshal(selection)
		}
	}
	if err := s.store.putLayerParts(put); err != nil {
		return err
	}
	log.Printf("credentials migration: saved default credential selections for %d profiles", len(names))
	return nil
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
		return s.useProvider(ctx, p)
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
	selection, err := s.readAuthSelection(profile, p.Name)
	if err != nil {
		return "", false, err
	}
	selection.Method = method
	data, _ := json.Marshal(selection)
	_, _, err = s.store.putLayerPart(activeAuthPart(profile, p.Name), -1, data)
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

// useProvider saves the default provider and any explicit credential choice.
func (s *Server) useProvider(ctx context.Context, p api.AuthUseParams) (any, error) {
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
	rewrite, err := s.saveProviderSelection(profile, a, choice, p.Credential)
	s.keysMu.Unlock()
	if err != nil {
		return nil, err
	}
	// A default model naming another provider would override this choice at
	// launch; drop it so the agent uses the provider just chosen.
	if model := s.profileModel(profile, a.Name); model != "" {
		if mp := modelProvider(a, model); mp != "" && mp != choice.id {
			if _, err := s.updateProfile(ctx, api.ProfileParams{Name: profile, Models: map[string]string{a.Name: ""}}); err != nil {
				return nil, err
			}
		}
	}
	restart := []api.Thread{}
	if rewrite {
		if restart, err = s.selectionThreads(profile, a.Name); err != nil {
			return nil, err
		}
		// The choice is saved, and new boxes and launches read it. Running
		// boxes are updated after answering, so the switch doesn't wait on them.
		s.selectionPushes.Add(1)
		go func() {
			defer s.selectionPushes.Done()
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			s.pushKeys(ctx, nil)
			s.pushSelectedAuth(ctx, profile, a.Name)
		}()
	}
	return api.AuthUseResult{Profile: profile, Restart: restart}, nil
}

// saveProviderSelection retains the native credential when choosing another
// provider. It still applies to launches that explicitly use the native one.
func (s *Server) saveProviderSelection(profile string, a *agents.Adapter, choice providerChoice, credential string) (bool, error) {
	methods, active, err := s.authMethods(profile, a)
	if err != nil {
		return false, err
	}
	method := active
	signIn := choice.native && slices.Contains(a.Providers[choice.id], agents.CredentialSignIn)
	switch credential {
	case "":
	case "sign-in":
		if !signIn || !slices.Contains(methods, signInMethod) {
			return false, rpc.Errorf(rpc.Invalid, "%s has no %s sign-in in %s", a.Name, choice.id, profile)
		}
		method = signInMethod
	case "key":
		if signIn {
			if !slices.Contains(methods, apiKeyMethod) {
				return false, rpc.Errorf(rpc.Invalid, "no %s API key in %s", choice.id, profile)
			}
			method = apiKeyMethod
		}
	default:
		return false, rpc.Errorf(rpc.Invalid, "credential must be sign-in or key")
	}
	if !selectsAuthMethod(a) {
		method = apiKeyMethod
	}
	prev, err := s.readAuthSelection(profile, a.Name)
	if err != nil {
		return false, err
	}
	if prev.Provider == choice.id && prev.Method == method {
		return false, nil // unchanged: nothing to save or push
	}
	data, _ := json.Marshal(authSelection{Provider: choice.id, Method: method})
	_, _, err = s.store.putLayerPart(activeAuthPart(profile, a.Name), -1, data)
	// Boxes' files only change when the agent moves between its sign-in and its key.
	return signIn && prev.Method != method, err
}

// selectionThreads is the running terminals of agent in boxes granted
// profile's login for it: those a change of its credential reaches.
func (s *Server) selectionThreads(profile, agent string) ([]api.Thread, error) {
	boxes, err := s.store.boxes()
	if err != nil {
		return nil, err
	}
	restart := []api.Thread{}
	for _, b := range boxes {
		if b.State != api.BoxRunning {
			continue
		}
		creds, err := s.store.boxCredentials(b.ID)
		if err != nil {
			return nil, err
		}
		if !granted(creds, profLogin(profile, agent)) {
			continue
		}
		for _, t := range b.Threads {
			if t.Agent == agent && t.State != api.ThreadExited {
				restart = append(restart, t)
			}
		}
	}
	return restart, nil
}
