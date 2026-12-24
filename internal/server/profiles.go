package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Credential profiles. Each holds a whole set of agent logins, API keys and
// custom providers, kept as profile → login (an agent, "provider/<name>", or an
// agent's key slot) → account. The account in use is primaryAccount; an agent's
// other sign-ins are kept beside it (accountSlot, auth_accounts.go). GitHub is
// apart (github.go).
//
// A box takes exactly one profile: its grants are qualified with it
// ("work:*", "work:claude"), and so are the logins in the keys proxy's table
// ("work:claude"), so a box never mixes two profiles' logins.
const (
	profilesPart   = "profiles"
	profilePrefix  = "profile/"
	defaultProfile = "default"
	primaryAccount = "primary"
)

type profileCatalog struct {
	Default  string                  `json:"default"`
	Profiles []api.CredentialProfile `json:"profiles"`
}

func (c profileCatalog) find(name string) int {
	return slices.IndexFunc(c.Profiles, func(p api.CredentialProfile) bool { return p.Name == name })
}

// Where a profile's parts are kept in the user layer.
func profileParts(p string) string { return profilePrefix + p + "/" }

// loginFilesPart is an OAuth login's files, as the agent's own login leaves them.
func loginFilesPart(p, adapter string) string { return loginPart(p, adapter, primaryAccount, "files") }

// loginPart is one of an account's login parts: its files or keys.
func loginPart(p, adapter, account, leaf string) string {
	return loginPrefix(p, adapter) + account + "/" + leaf
}

// authRecordPart is an API key's, provider's or file-less OAuth login's record.
func authRecordPart(p, id string) string {
	return profileParts(p) + "auth/" + id + "/" + primaryAccount + "/record"
}

func authKeysPart(p, id string) string {
	return profileParts(p) + "auth/" + id + "/" + primaryAccount + "/keys"
}

// accountMetaPart is what hutchd knows about a sign-in besides its secrets: its
// OAuth client, expiry and account.
func accountMetaPart(p, id, account string) string {
	return profileParts(p) + "meta/" + id + "/" + account
}

// profLogin is a login's name in the keys proxy's table and in grants.
func profLogin(profile, name string) string { return profile + ":" + name }

// splitProfLogin undoes profLogin; a login from the user layer has no profile.
func splitProfLogin(name string) (profile, login string) {
	if p, l, ok := strings.Cut(name, ":"); ok {
		return p, l
	}
	return "", name
}

// qualifyGrants puts unqualified grants in profile. A grant that already names
// a profile keeps it; grants in two profiles are refused.
func qualifyGrants(creds []string, profile string) ([]string, error) {
	if creds == nil {
		return nil, nil
	}
	out := make([]string, 0, len(creds))
	for _, g := range creds {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		p, _, ok := strings.Cut(g, ":")
		if !ok {
			g = profLogin(profile, g)
		} else if p != profile {
			return nil, rpc.Errorf(rpc.Invalid, "credentials: %q is in profile %s, not %s; a box takes one profile's logins", g, p, profile)
		}
		if !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	return out, nil
}

// unqualifiedGrants is grants without their profile.
func unqualifiedGrants(creds []string) []string {
	if creds == nil {
		return nil
	}
	out := make([]string, 0, len(creds))
	for _, g := range creds {
		_, l := splitProfLogin(g)
		out = append(out, l)
	}
	return out
}

func (s *Server) profileCatalog() (profileCatalog, error) {
	var c profileCatalog
	p, err := s.store.layerPart(profilesPart)
	if err != nil {
		return c, err
	}
	if len(p.content) > 0 {
		if err := json.Unmarshal(p.content, &c); err != nil {
			return c, err
		}
	}
	if c.find(defaultProfile) < 0 && len(c.Profiles) == 0 {
		c.Profiles = []api.CredentialProfile{{Name: defaultProfile}}
	}
	if c.Default == "" || c.find(c.Default) < 0 {
		c.Default = c.Profiles[0].Name
	}
	return c, nil
}

func (s *Server) putProfileCatalog(c profileCatalog) error {
	_, _, err := s.store.putLayerPart(profilesPart, -1, c.encode())
	return err
}

func (c profileCatalog) encode() []byte {
	slices.SortFunc(c.Profiles, func(a, b api.CredentialProfile) int { return strings.Compare(a.Name, b.Name) })
	data, _ := json.Marshal(c)
	return data
}

// currentProfile is the name a profile goes by now. A sign-in or a token
// refresh that was under way when its profile was renamed ends with the old
// name, and must not lose what it brings back.
func (s *Server) currentProfile(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for range s.renamedProfiles {
		to, ok := s.renamedProfiles[name]
		if !ok {
			break
		}
		name = to
	}
	return name
}

// reuseProfileName forgets that name was renamed, for a new profile to take it.
func (s *Server) reuseProfileName(name string) {
	s.mu.Lock()
	delete(s.renamedProfiles, name)
	s.mu.Unlock()
}

// resolveProfile is the profile name means: "" is the default profile. One
// that doesn't exist is an error.
func (s *Server) resolveProfile(name string) (string, error) {
	c, err := s.profileCatalog()
	if err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return c.Default, nil
	}
	if c.find(name) < 0 {
		return "", rpc.Errorf(rpc.NotFound, "no credential profile %q (hutch auth profile list)", name)
	}
	return name, nil
}

// profileNames is every profile's name.
func (s *Server) profileNames() ([]string, error) {
	c, err := s.profileCatalog()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range c.Profiles {
		out = append(out, p.Name)
	}
	return out, nil
}

// boxProfile is the profile a box's grants are in, or "" for a box with none.
func (s *Server) boxProfile(box string) string {
	creds, err := s.store.boxCredentials(box)
	if err != nil {
		return ""
	}
	prof := keys.GrantProfile(creds)
	if c, err := s.profileCatalog(); err != nil || c.find(prof) < 0 {
		return ""
	}
	return prof
}

// environmentBoxProfile is the profile an environment's boxes take and where it comes
// from: the environment's own, else its GitHub account's, else the default one. A
// box without an environment ("") goes by the main account.
func (s *Server) environmentBoxProfile(environment string) (string, api.ProfileSource, error) {
	if environment != "" {
		// An environment that isn't there is refused where the box is made.
		if p, err := s.store.environment(environment); err == nil && p.Isolated {
			return "", "", nil
		} else if err == nil && p.Profile != "" {
			return p.Profile, api.ProfileFromEnvironment, nil
		}
	}
	a, err := s.environmentAccount(environment)
	if err != nil {
		return "", "", err
	}
	if a != nil && a.Profile != "" {
		return a.Profile, api.ProfileFromGitHub, nil
	}
	def, err := s.resolveProfile("")
	return def, api.ProfileFromDefault, err
}

// pickProfile is the profile a box takes: the one it asks for, else its fork
// source's, else its environment's, else its GitHub account's, else the default.
func (s *Server) pickProfile(asked, source, environment string) (string, api.ProfileSource, error) {
	if asked = strings.TrimSpace(asked); asked != "" {
		p, err := s.resolveProfile(asked)
		return p, "", err
	}
	if source != "" {
		if p := s.boxProfile(source); p != "" {
			return p, "", nil
		}
		if b, err := s.store.box(source); err == nil && environment == "" {
			environment = b.Environment
		}
	}
	return s.environmentBoxProfile(environment)
}

// grantsFor qualifies requested grants with the profile a box takes
// (pickProfile), and refuses what the request's token may not grant.
func (s *Server) grantsFor(ctx context.Context, creds []string, profile, source, environment string) ([]string, error) {
	if environment == "" && source != "" {
		if b, err := s.store.box(source); err == nil {
			environment = b.Environment
		}
	}
	if s.isolatedEnvironment(environment) {
		// "*" is what asking for nothing comes to.
		if slices.ContainsFunc(creds, func(g string) bool { return unqualified(g) != "*" }) {
			return nil, rpc.Errorf(rpc.Invalid, "isolated environments take no logins")
		}
		return []string{}, nil
	}
	if creds == nil {
		return nil, nil
	}
	p, from, err := s.pickProfile(profile, source, environment)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(profile) != "" {
		// A profile asked for by name takes the grants, whichever profile a
		// fork source's were in.
		creds = unqualifiedGrants(creds)
	} else if named := keys.GrantProfile(creds); named != "" && (from == api.ProfileFromGitHub || from == api.ProfileFromDefault) {
		// Grants that already name a profile keep it.
		if p, err = s.resolveProfile(named); err != nil {
			return nil, err
		}
	}
	if creds, err = qualifyGrants(creds, p); err != nil || len(creds) == 0 {
		return creds, err
	}
	return creds, s.allowGrant(ctx, p)
}

// noLoginsKey marks a request whose API token lacks the logins scope.
type noLoginsKey struct{}

// profileLimitKey holds the ID of the API token a request came with, when the
// token is limited to certain credential profiles.
type profileLimitKey struct{}

// limitLogins makes what's done with ctx keep to the logins tok may grant: none
// without the logins scope, and only its credential profiles' with it.
func limitLogins(ctx context.Context, tok *api.APIToken) context.Context {
	if !tok.HasScope("logins") {
		ctx = context.WithValue(ctx, noLoginsKey{}, true)
	}
	if tok.Profiles == nil {
		return ctx
	}
	return context.WithValue(ctx, profileLimitKey{}, tok.ID)
}

// keepLoginLimit gives an operation's ctx the limits of the request it's for.
func keepLoginLimit(ctx, request context.Context) context.Context {
	ctx = context.WithValue(ctx, noLoginsKey{}, request.Value(noLoginsKey{}))
	return context.WithValue(ctx, profileLimitKey{}, request.Value(profileLimitKey{}))
}

// needLogins refuses a request whose token lacks the logins scope.
func needLogins(ctx context.Context) error {
	if lacks, _ := ctx.Value(noLoginsKey{}).(bool); lacks {
		return errNoLoginsScope
	}
	return nil
}

var errNoLoginsScope = rpc.Errorf(rpc.Forbidden, "forbidden: token lacks logins scope")

// allowGrant refuses to give a box a login in profile that ctx's token may not
// grant. Every grant to a box goes through it.
func (s *Server) allowGrant(ctx context.Context, profile string) error {
	if err := needLogins(ctx); err != nil {
		return err
	}
	return s.allowProfile(ctx, profile)
}

// allowProfile refuses a credential profile ctx's token may not use. The list
// is read again each time, since renaming or deleting a profile changes it. A
// token deleted meanwhile may use none.
func (s *Server) allowProfile(ctx context.Context, profile string) error {
	id, limited := ctx.Value(profileLimitKey{}).(string)
	if !limited {
		return nil
	}
	allowed, err := s.store.tokenAllowsProfile(id, profile)
	if err == nil && !allowed {
		err = rpc.Errorf(rpc.Forbidden, "forbidden: this token can't use credential profile %q", profile)
	}
	return err
}

func (s *Server) profileList(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	return s.credentialProfiles()
}

func (s *Server) credentialProfiles() (api.CredentialProfilesResult, error) {
	c, err := s.profileCatalog()
	if err != nil {
		return api.CredentialProfilesResult{}, err
	}
	out := api.CredentialProfilesResult{Default: c.Default, Profiles: []api.CredentialProfile{}}
	for _, p := range c.Profiles {
		p.Default = p.Name == c.Default
		out.Profiles = append(out.Profiles, p)
	}
	return out, nil
}

// applyProfileFields sets what p changes of prof: its default agent and models.
func (s *Server) applyProfileFields(prof *api.CredentialProfile, p api.ProfileParams) error {
	if p.DefaultAgent == nil && len(p.Models) == 0 {
		return nil
	}
	set := s.adapters()
	if p.DefaultAgent != nil {
		a := strings.TrimSpace(*p.DefaultAgent)
		if a != "" && (set[a] == nil || !set[a].Agent()) {
			return rpc.Errorf(rpc.Invalid, "default agent %q isn't an agent (hutch agents lists them)", a)
		}
		prof.DefaultAgent = a
	}
	for agent, model := range p.Models {
		agent, model = strings.TrimSpace(agent), strings.TrimSpace(model)
		if model == "" {
			delete(prof.Models, agent)
			continue
		}
		a := set[agent]
		if a == nil || !a.Agent() {
			return rpc.Errorf(rpc.Invalid, "models: %q isn't an agent", agent)
		}
		if a.Model == "" {
			return rpc.Errorf(rpc.Invalid, "models: %s can't be given a model", agent)
		}
		if strings.ContainsAny(model, " \t\n") {
			return rpc.Errorf(rpc.Invalid, "models: %q isn't a model ID", model)
		}
		if prof.Models == nil {
			prof.Models = map[string]string{}
		}
		prof.Models[agent] = model
	}
	if len(prof.Models) == 0 {
		prof.Models = nil
	}
	return nil
}

// profileDefaultAgent is the agent a profile's boxes run when none is named.
func (s *Server) profileDefaultAgent(profile string) string {
	if c, err := s.profileCatalog(); err == nil {
		if i := c.find(profile); i >= 0 && c.Profiles[i].DefaultAgent != "" {
			return c.Profiles[i].DefaultAgent
		}
	}
	return "claude"
}

// profileModel is the model a profile gives agent when none is named, or "".
func (s *Server) profileModel(profile, agent string) string {
	if c, err := s.profileCatalog(); err == nil {
		if i := c.find(profile); i >= 0 {
			return c.Profiles[i].Models[agent]
		}
	}
	return ""
}

func validGitIdentity(name, email *string) error {
	for _, v := range []*string{name, email} {
		if v != nil && strings.ContainsAny(*v, "\n\r\x00") {
			return rpc.Errorf(rpc.Invalid, "git name and email are one line each")
		}
	}
	if email != nil && *email != "" && !strings.Contains(*email, "@") {
		return rpc.Errorf(rpc.Invalid, "git email %q has no @", *email)
	}
	return nil
}

func (s *Server) profileCreate(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ProfileParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.createProfile(ctx, p)
}

func (s *Server) createProfile(ctx context.Context, p api.ProfileParams) (api.CredentialProfile, error) {
	name := strings.TrimSpace(p.Name)
	if !validAuthToken(name) {
		return api.CredentialProfile{}, rpc.Errorf(rpc.Invalid, "invalid profile name %q: lower-case letters, digits, - _ and .", p.Name)
	}
	s.keysMu.Lock()
	c, err := s.profileCatalog()
	if err != nil {
		s.keysMu.Unlock()
		return api.CredentialProfile{}, err
	}
	if c.find(name) >= 0 {
		s.keysMu.Unlock()
		return api.CredentialProfile{}, rpc.Errorf(rpc.Conflict, "credential profile %q already exists", name)
	}
	from := strings.TrimSpace(p.CopyFrom)
	if from != "" && c.find(from) < 0 {
		s.keysMu.Unlock()
		return api.CredentialProfile{}, rpc.Errorf(rpc.NotFound, "no credential profile %q to copy from", from)
	}
	prof := api.CredentialProfile{Name: name, Created: time.Now().UTC()}
	if from != "" {
		src := c.Profiles[c.find(from)]
		prof.DefaultAgent, prof.Models = src.DefaultAgent, maps.Clone(src.Models)
	}
	if err := s.applyProfileFields(&prof, p); err != nil {
		s.keysMu.Unlock()
		return api.CredentialProfile{}, err
	}
	c.Profiles = append(c.Profiles, prof)
	if err = s.putProfileCatalog(c); err == nil {
		s.reuseProfileName(name)
	}
	// API keys and custom providers are copied; OAuth logins aren't, so two
	// profiles never share, and race to rotate, one refresh token.
	var copies []authRecord
	var reals []string
	providerKeys := map[string]providerKey{}
	if err == nil && from != "" {
		for id := range builtinProviderSpecs {
			key, kerr := s.providerKey(from, id)
			if kerr != nil && err == nil {
				err = kerr
			}
			if key.Value != "" {
				providerKeys[id] = key
			}
		}
		recs, rerr := s.authRecords(from)
		for _, r := range recs {
			secs, serr := s.authSecrets(from, r.ID)
			if serr != nil || len(secs) == 0 {
				continue
			}
			copies, reals = append(copies, r), append(reals, secs[0].Real)
		}
		err = cmp.Or(err, rerr)
	}
	s.keysMu.Unlock()
	if err != nil {
		return api.CredentialProfile{}, err
	}
	for _, id := range slices.Sorted(maps.Keys(providerKeys)) {
		if err := s.storeProviderKey(ctx, name, id, providerKeys[id].Value, providerKeys[id].Hosts); err != nil {
			if rerr := s.removeProfile(context.WithoutCancel(ctx), name); rerr != nil {
				log.Printf("profiles: remove %s after a failed copy: %v", name, rerr)
			}
			return api.CredentialProfile{}, fmt.Errorf("copy %s key from %s: %w", id, from, err)
		}
	}
	for i, r := range copies {
		r.Profile = name
		if err := s.storeProvider(ctx, r, reals[i]); err != nil {
			// Not half a profile: the next try starts over.
			if rerr := s.removeProfile(context.WithoutCancel(ctx), name); rerr != nil {
				log.Printf("profiles: remove %s after a failed copy: %v", name, rerr)
			}
			return api.CredentialProfile{}, fmt.Errorf("copy %s from %s: %w", r.ID, from, err)
		}
	}
	return prof, nil
}

func (s *Server) profileUpdate(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ProfileParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.updateProfile(ctx, p)
}

// updateProfile renames a profile, moving its logins, the boxes, environments and
// GitHub accounts that take it and the API tokens limited to it, and sets its
// defaults.
func (s *Server) updateProfile(ctx context.Context, p api.ProfileParams) (api.CredentialProfile, error) {
	name := strings.TrimSpace(p.Name)
	to := strings.TrimSpace(p.Rename)
	if to != "" && !validAuthToken(to) {
		return api.CredentialProfile{}, rpc.Errorf(rpc.Invalid, "invalid profile name %q: lower-case letters, digits, - _ and .", p.Rename)
	}
	s.keysMu.Lock()
	c, err := s.profileCatalog()
	if err != nil {
		s.keysMu.Unlock()
		return api.CredentialProfile{}, err
	}
	i := c.find(name)
	if i < 0 {
		s.keysMu.Unlock()
		return api.CredentialProfile{}, rpc.Errorf(rpc.NotFound, "no credential profile %q", name)
	}
	prof := c.Profiles[i]
	prof.Models = maps.Clone(prof.Models)
	if err := s.applyProfileFields(&prof, p); err != nil {
		s.keysMu.Unlock()
		return api.CredentialProfile{}, err
	}
	renamed := to != "" && to != name
	if renamed {
		if c.find(to) >= 0 {
			s.keysMu.Unlock()
			return api.CredentialProfile{}, rpc.Errorf(rpc.Conflict, "credential profile %q already exists", to)
		}
		if c.Default == name {
			c.Default = to
		}
		prof.Name = to
	}
	c.Profiles[i] = prof
	if !renamed {
		err = s.putProfileCatalog(c)
	} else if err = s.moveProfile(c, name, to); err == nil {
		s.mu.Lock()
		for k := range s.revoked {
			if p, l := splitProfLogin(k); p == name {
				delete(s.revoked, k)
				s.revoked[profLogin(to, l)] = true
			}
		}
		if s.renamedProfiles == nil {
			s.renamedProfiles = map[string]string{}
		}
		delete(s.renamedProfiles, to)
		s.renamedProfiles[name] = to
		s.mu.Unlock()
	}
	s.keysMu.Unlock()
	if err != nil {
		return api.CredentialProfile{}, err
	}
	if renamed {
		s.pushKeys(ctx, nil)
	}
	s.followModelProviders(prof.Name, p.Models)
	prof.Default = c.Default == prof.Name
	return prof, nil
}

// followModelProviders makes an agent's default provider the one its new
// default model names (pi's and OpenCode's anthropic/…, openai/…), so the two
// never disagree: the model's prefix would win at launch anyway.
func (s *Server) followModelProviders(profile string, models map[string]string) {
	set := s.adapters()
	for agent, model := range models {
		a := set[strings.TrimSpace(agent)]
		if a == nil {
			continue
		}
		mp := modelProvider(a, strings.TrimSpace(model))
		if mp == "" || s.defaultProvider(profile, a.Name) == mp {
			continue
		}
		choice, err := s.resolveNamedProvider(profile, a, mp, model, true)
		if err != nil {
			continue // no credential for it: launches will say so
		}
		s.keysMu.Lock()
		_, err = s.saveProviderSelection(profile, a, choice, "")
		s.keysMu.Unlock()
		if err != nil {
			log.Printf("profiles: default provider for %s in %s: %v", a.Name, profile, err)
		}
	}
}

// moveProfile renames profile from to to, with the catalog c that says so: its
// logins, the grants of the boxes and template versions that take it, and its
// environments and GitHub accounts move together or not at all. Called with keysMu.
func (s *Server) moveProfile(c profileCatalog, from, to string) error {
	parts, err := s.store.layerParts(profileParts(from))
	if err != nil {
		return err
	}
	put := map[string][]byte{profilesPart: c.encode()}
	gh, err := s.githubAccounts()
	if err != nil {
		return err
	}
	for i := range gh.Accounts {
		if gh.Accounts[i].Profile == from {
			gh.Accounts[i].Profile = to
			put[githubPart] = gh.encode()
		}
	}
	var del []string
	for name, p := range parts {
		content := p.content
		if strings.HasSuffix(name, "/record") {
			var r authRecord
			if err := json.Unmarshal(content, &r); err != nil {
				return err
			}
			r.Profile = to
			content, _ = json.Marshal(r)
		}
		put[profileParts(to)+strings.TrimPrefix(name, profileParts(from))] = content
		del = append(del, name)
	}
	all, err := s.store.allBoxCredentials()
	if err != nil {
		return err
	}
	grants := map[string][]string{}
	for box, creds := range all {
		if keys.GrantProfile(creds) != from {
			continue
		}
		out := make([]string, len(creds))
		for i, g := range creds {
			if p, l := splitProfLogin(g); p == from {
				g = profLogin(to, l)
			}
			out[i] = g
		}
		grants[box] = out
	}
	return s.store.renameProfile(from, to, put, del, grants)
}

func (s *Server) profileRm(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ProfileParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return nil, s.removeProfile(ctx, p.Name)
}

// removeProfile deletes a profile and every login in it. The default profile,
// and one boxes, environments or GitHub accounts still take, stay.
func (s *Server) removeProfile(ctx context.Context, name string) error {
	name = strings.TrimSpace(name)
	s.keysMu.Lock()
	c, err := s.profileCatalog()
	if err != nil {
		s.keysMu.Unlock()
		return err
	}
	i := c.find(name)
	if i < 0 {
		s.keysMu.Unlock()
		return rpc.Errorf(rpc.NotFound, "no credential profile %q", name)
	}
	if c.Default == name {
		s.keysMu.Unlock()
		return rpc.Errorf(rpc.Conflict, "%s is the default profile; make another the default first (hutch auth profile default <name>)", name)
	}
	if users := s.profileUsers(name); len(users) > 0 {
		s.keysMu.Unlock()
		return rpc.Errorf(rpc.Conflict, "credential profile %s is in use by %s; move those boxes (hutch profile) or remove them, and give those environments (hutch env profile) and GitHub accounts (hutch github set --profile) another profile, first", name, strings.Join(users, ", "))
	}
	parts, err := s.store.layerParts(profileParts(name))
	if err != nil {
		s.keysMu.Unlock()
		return err
	}
	var del []string
	for part := range parts {
		del = append(del, part)
	}
	c.Profiles = slices.Delete(c.Profiles, i, i+1)
	err = s.store.removeProfile(name, c.encode(), del)
	s.keysMu.Unlock()
	if err != nil {
		return err
	}
	s.pushKeys(ctx, nil)
	return nil
}

// profileUsers names the boxes, environments and GitHub accounts that take a
// profile, at most a few. A template version built in one doesn't count: its
// boxes take their environment's profile, and it couldn't be moved to another.
func (s *Server) profileUsers(name string) []string {
	var users []string
	if all, err := s.store.allBoxCredentials(); err == nil {
		for _, box := range slices.Sorted(maps.Keys(all)) {
			if b, err := s.store.box(box); err == nil && b.Kind == api.BoxVersion {
				continue
			}
			if keys.GrantProfile(all[box]) == name {
				users = append(users, "box "+box)
			}
		}
	}
	if environments, err := s.store.environmentsWithProfile(name); err == nil {
		for _, p := range s.environmentSlugs(environments) {
			users = append(users, "environment "+p)
		}
	}
	if c, err := s.githubAccounts(); err == nil {
		for _, a := range c.Accounts {
			if a.Profile == name {
				users = append(users, "GitHub account "+a.Login)
			}
		}
	}
	if len(users) > 5 {
		users = append(users[:5], fmt.Sprintf("%d more", len(users)-5))
	}
	return users
}

func (s *Server) profileDefault(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ProfileParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.setDefaultProfile(p.Name)
}

func (s *Server) setDefaultProfile(name string) (api.CredentialProfilesResult, error) {
	name = strings.TrimSpace(name)
	s.keysMu.Lock()
	c, err := s.profileCatalog()
	if err == nil {
		if c.find(name) < 0 {
			err = rpc.Errorf(rpc.NotFound, "no credential profile %q", name)
		} else {
			c.Default = name
			err = s.putProfileCatalog(c)
		}
	}
	s.keysMu.Unlock()
	if err != nil {
		return api.CredentialProfilesResult{}, err
	}
	return s.credentialProfiles()
}

// unqualified is a grant without its profile.
func unqualified(g string) string {
	_, l := splitProfLogin(g)
	return l
}

// requestProfile is the profile a box asked for would take, for checks made
// before it exists.
func (s *Server) requestProfile(req createBoxHTTPRequest) string {
	environment := req.Environment
	if environment != "" {
		environment, _ = s.resolveEnvironmentRef(environment)
	}
	p, _, err := s.pickProfile(req.Profile, cmp.Or(req.FromBox, req.From), environment)
	if err != nil {
		return req.Profile // refused where it's used, with its name
	}
	return p
}
