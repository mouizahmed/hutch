package server

import (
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

// selection is an agent's default in a profile: the provider its threads use
// when none names one, and which of the agent's own credentials for that
// provider they use, its API key or its sign-in.
type selection struct {
	Provider   string                `json:"provider,omitempty"`
	Credential agents.CredentialKind `json:"credential,omitempty"`
	// Method is what Credential was called when it was stored: "login/primary"
	// for the sign-in, "auth/primary" for the key.
	Method     string                `json:"method,omitempty"`
	OpenCodeGo agents.CredentialKind `json:"opencode_go,omitempty"`
}

func selectionPart(profile, agent string) string {
	return profileParts(profile) + "default-provider/" + agent
}

func (s *Server) readSelection(profile, agent string) (selection, error) {
	var sel selection
	p, err := s.store.layerPart(selectionPart(profile, agent))
	if err == nil && p.version != 0 {
		err = json.Unmarshal(p.content, &sel)
	}
	if sel.Method != "" && sel.Credential == "" {
		sel.Credential = agents.CredentialKey
		if sel.Method == "login/primary" {
			sel.Credential = agents.CredentialSignIn
		}
	}
	sel.Method = ""
	return sel, err
}

func (s *Server) writeSelection(profile, agent string, sel selection) error {
	data, _ := json.Marshal(sel)
	_, _, err := s.store.putLayerPart(selectionPart(profile, agent), -1, data)
	return err
}

// keepsSignIns is whether agent keeps a sign-in per account, one of them in
// use: every agent hutchd signs in to itself.
func keepsSignIns(a *agents.Adapter) bool {
	return a != nil && (a.Agent() || a.Name == openCodeGo) && a.OAuth != nil
}

// signInProvider is the provider a signs in to through hutchd, or "".
func signInProvider(a *agents.Adapter) string {
	if !keepsSignIns(a) {
		return ""
	}
	if a.Name == openCodeGo {
		return openCodeGo
	}
	return providerFor(a, nil, agents.CredentialSignIn)
}

// heldCredentials are the credentials profile holds for a's sign-in provider,
// and the one in use: the only one, else the selected one, key by default.
func (s *Server) heldCredentials(profile string, a *agents.Adapter) (held []agents.CredentialKind, active agents.CredentialKind, err error) {
	provider := signInProvider(a)
	if provider == "" {
		return nil, "", nil
	}
	key, err := s.providerKey(profile, provider)
	if err != nil {
		return nil, "", err
	}
	files, err := s.store.layerPart(loginFilesPart(profile, a.Name))
	if err != nil {
		return nil, "", err
	}
	if key.Value != "" {
		held = append(held, agents.CredentialKey)
	}
	if files.version != 0 {
		held = append(held, agents.CredentialSignIn)
	}
	switch len(held) {
	case 0:
		return nil, "", nil
	case 1:
		return held, held[0], nil
	}
	sel, err := s.readSelection(profile, a.Name)
	if sel.Credential == agents.CredentialSignIn {
		return held, agents.CredentialSignIn, err
	}
	return held, agents.CredentialKey, err
}

// usesSignIn is whether a's threads on provider use a sign-in, a's own or one
// it borrows, rather than the provider's key.
func (s *Server) usesSignIn(profile string, a *agents.Adapter, provider string) (bool, error) {
	if provider == openCodeGo {
		return false, nil
	}
	if borrowedSignIn(a, provider) != "" {
		return s.usesBorrowedSignIn(profile, a, provider)
	}
	_, active, err := s.heldCredentials(profile, a)
	return active == agents.CredentialSignIn && slices.Contains(a.Providers[provider], agents.CredentialSignIn), err
}

// preserveSignInSelections records the effective sign-in before the first
// key (including a replacement for a removed key) makes both kinds available.
func (s *Server) preserveSignInSelections(profile, provider string, set agents.Set, put map[string][]byte) error {
	for _, a := range set.Sorted() {
		if provider == openCodeGo || !slices.Contains(a.Providers[provider], agents.CredentialSignIn) {
			continue
		}
		// A borrowed sign-in is kept only as the default provider's.
		if borrowedSignIn(a, provider) != "" && s.defaultProvider(profile, a.Name) != provider {
			continue
		}
		uses, err := s.usesSignIn(profile, a, provider)
		if err != nil {
			return err
		}
		if !uses {
			continue
		}
		sel, err := s.readSelection(profile, a.Name)
		if err != nil {
			return err
		}
		sel.Credential = agents.CredentialSignIn
		put[selectionPart(profile, a.Name)], _ = json.Marshal(sel)
	}
	return nil
}

// A switch between the sign-ins of an agent that follows it live (see liveSwitch) needs no restart.
func (s *Server) useAccount(ctx context.Context, profile, agent, account string) (api.AuthUseResult, error) {
	s.keysMu.Lock()
	live, err := s.selectAccount(profile, agent, account)
	s.keysMu.Unlock()
	if err != nil {
		return api.AuthUseResult{}, err
	}
	// The selection is saved. Finish updating boxes if the caller disconnects.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	s.pushKeys(ctx, nil)
	if live {
		// Boxes' placeholders now stand for the other account's tokens. An
		// inactive sign-in wasn't refreshed, so it may be due.
		s.checkProactiveRefreshes(ctx)
		s.pushLiveSwitch(ctx, profile, agent)
		s.recordProfileSignInModels(ctx, profile, agent)
		return api.AuthUseResult{Profile: profile, Restart: []api.Thread{}}, nil
	}
	threads, err := s.rewriteAuthBoxes(ctx, profile, agent)
	if err != nil {
		return api.AuthUseResult{}, fmt.Errorf("%s in %s now uses %s, but some boxes couldn't be updated (%w); try again or let the boxes sleep and wake", agent, profile, account, err)
	}
	return api.AuthUseResult{Profile: profile, Restart: threads}, nil
}

// selectAccount saves the choice, and reports whether it was a switch between
// sign-ins that running boxes take without restarting. Called with keysMu held.
func (s *Server) selectAccount(profile, agent, account string) (bool, error) {
	set := s.adapters()
	a := set[agent]
	held, active, err := s.heldCredentials(profile, a)
	if err != nil {
		return false, err
	}
	if !slices.Contains(held, agents.CredentialSignIn) {
		return false, rpc.Errorf(rpc.NotFound, "%s has no sign-in in %s", agent, profile)
	}
	cur, err := s.loadSignIn(profile, agent, primaryAccount)
	if err != nil {
		return false, err
	}
	if cur == nil || cur.label != account {
		next, err := s.storedSignIn(profile, agent, account)
		if err != nil {
			return false, err
		}
		if err := s.activateSignIn(profile, agent, next, false); err != nil {
			return false, err
		}
		s.loginWorks(profLogin(profile, agent))
	}
	if active == agents.CredentialSignIn {
		return liveSwitch(agent), nil
	}
	sel, err := s.readSelection(profile, agent)
	if err != nil {
		return false, err
	}
	sel.Credential = agents.CredentialSignIn
	return agent == openCodeGo, s.writeSelection(profile, agent, sel)
}

// liveSwitch is whether switching between agent's sign-ins needs no restart:
// the keys proxy's new table switches requests. Claude Code sends only its
// tokens; its oauthAccount is for display, and it re-reads its files. Codex
// and OpenCode send their ChatGPT account ID beside their token, which the
// proxy sets to the active sign-in's (accountHeaders). Antigravity's token file names its
// account, so its boxes get the other account's files, and their terminals
// restart.
func liveSwitch(agent string) bool {
	return agent == openCodeGo || agent == "claude" || agent == "codex" || agent == "opencode"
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
	if agent == openCodeGo {
		s.pushProviderKeyBoxes(ctx, profile, agent)
	}
	if agent == "claude" {
		s.pushSelectedAuth(ctx, profile, agent)
	}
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
		restart = append(restart, agentThreads(b, agent)...)
	}
	return restart, errors.Join(failures...)
}

func agentThreads(b api.Box, agent string) []api.Thread {
	var out []api.Thread
	for _, t := range b.Threads {
		if t.Agent == agent && t.State != api.ThreadExited {
			out = append(out, t)
		}
	}
	return out
}

func (s *Server) pushSelectedAuth(ctx context.Context, profile, agent string) {
	if _, err := s.rewriteAuthBoxes(ctx, profile, agent); err != nil {
		log.Printf("auth: update boxes for %s in %s: %v", agent, profile, err)
	}
}

func (s *Server) useProvider(ctx context.Context, profile, agent, provider, credential string) (api.AuthUseResult, error) {
	set := s.adapters()
	a := set[agent]
	if a == nil || !a.Agent() {
		return api.AuthUseResult{}, rpc.Errorf(rpc.NotFound, "no agent %q", agent)
	}
	choice, err := s.resolveNamedProvider(profile, a, provider, "", true)
	if err != nil {
		return api.AuthUseResult{}, err
	}
	s.keysMu.Lock()
	rewrite, err := s.saveProviderSelection(profile, a, choice, credential)
	s.keysMu.Unlock()
	if err != nil {
		return api.AuthUseResult{}, err
	}
	// A default model naming another provider would override this choice at
	// launch; drop it so the agent uses the provider just chosen.
	if model := s.profileModel(profile, a.Name); model != "" {
		if mp := modelProvider(a, model); mp != "" && mp != choice.id {
			if _, err := s.updateProfile(ctx, api.ProfileParams{Name: profile, Models: map[string]string{a.Name: ""}}); err != nil {
				return api.AuthUseResult{}, err
			}
		}
	}
	restart := []api.Thread{}
	if rewrite {
		if restart, err = s.selectionThreads(profile, a.Name); err != nil {
			return api.AuthUseResult{}, err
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
	held, active, err := s.heldCredentials(profile, a)
	if err != nil {
		return false, err
	}
	next := active
	signIn := choice.native && slices.Contains(a.Providers[choice.id], agents.CredentialSignIn)
	if choice.id == openCodeGo {
		held, _, err = s.heldCredentials(profile, openCodeGoAdapter)
		if err != nil {
			return false, err
		}
		signIn = true
	} else if borrowedSignIn(a, choice.id) != "" {
		// What the provider has, not a's own sign-in's provider.
		key, err := s.providerKey(profile, choice.id)
		if err != nil {
			return false, err
		}
		borrowed, err := s.borrowedSignInHeld(profile, a, choice.id)
		if err != nil {
			return false, err
		}
		held = nil
		if key.Value != "" {
			held = append(held, agents.CredentialKey)
		}
		if borrowed {
			held = append(held, agents.CredentialSignIn)
		}
	}
	switch agents.CredentialKind(credential) {
	case "":
	case agents.CredentialSignIn:
		if from := borrowedSignIn(a, choice.id); from != "" && !slices.Contains(held, agents.CredentialSignIn) {
			return false, rpc.Errorf(rpc.Invalid, "%s's %s sign-in is %s's, which has none in %s: sign in to %s", a.Name, choice.id, from, profile, from)
		}
		if !signIn || !slices.Contains(held, agents.CredentialSignIn) {
			return false, rpc.Errorf(rpc.Invalid, "%s has no %s sign-in in %s", a.Name, choice.id, profile)
		}
		next = agents.CredentialSignIn
	case agents.CredentialKey:
		if signIn {
			if !slices.Contains(held, agents.CredentialKey) {
				return false, rpc.Errorf(rpc.Invalid, "no %s API key in %s", choice.id, profile)
			}
			next = agents.CredentialKey
		}
	default:
		return false, rpc.Errorf(rpc.Invalid, "credential must be sign-in or key")
	}
	if signInProvider(a) == "" && choice.id != openCodeGo {
		next = agents.CredentialKey
	}
	prev, err := s.readSelection(profile, a.Name)
	if err != nil {
		return false, err
	}
	nextSelection := selection{Provider: choice.id, Credential: next, OpenCodeGo: prev.OpenCodeGo}
	if choice.id == openCodeGo {
		nextSelection.Credential = active
		nextSelection.OpenCodeGo = agents.CredentialKind(credential)
		if nextSelection == prev {
			return false, nil
		}
		return true, s.writeSelection(profile, a.Name, nextSelection)
	}
	if nextSelection == prev {
		return false, nil
	}
	err = s.writeSelection(profile, a.Name, nextSelection)
	// Boxes' files only change when the agent moves between its sign-in and its
	// key, or onto or off a sign-in it borrows, whose files are the lender's.
	borrowed := borrowedSignIn(a, prev.Provider) != "" || borrowedSignIn(a, choice.id) != ""
	return signIn && prev.Credential != next || borrowed, err
}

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
		if granted(creds, profLogin(profile, agent)) {
			restart = append(restart, agentThreads(b, agent)...)
		}
	}
	return restart, nil
}
