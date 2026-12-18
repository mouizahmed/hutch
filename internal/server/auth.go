package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/userlayer"
)

const (
	authExpiringLead        = 15 * time.Minute
	proactiveRefreshLead    = 10 * time.Minute
	proactiveRefreshCadence = 2 * time.Minute
	maxOAuthSessions        = 32
)

type authRecord struct {
	ID       string `json:"id"` // "<adapter>", "<adapter>:<slot>", or "provider/<name>"
	Kind     string `json:"kind"`
	Provider string `json:"provider,omitempty"`
	Adapter  string `json:"adapter,omitempty"`
	// Profile is the credential profile the record is in.
	Profile string `json:"profile"`
	// Slot marks a declared multi-provider key slot (from adapter.APIKeys, e.g.
	// opencode:openai), granted with the adapter.
	Slot       bool      `json:"slot,omitempty"`
	Protocol   string    `json:"protocol,omitempty"`
	Env        string    `json:"env,omitempty"`
	BaseURL    string    `json:"base_url,omitempty"`
	BaseURLEnv string    `json:"base_url_env,omitempty"`
	Header     string    `json:"header,omitempty"`
	Hosts      []string  `json:"hosts,omitempty"`
	ExpiresAt  time.Time `json:"expires_at,omitempty"`
	Created    time.Time `json:"created"`
	Updated    time.Time `json:"updated"`
}

func (r authRecord) grantKey() string {
	if r.Slot && r.Adapter != "" {
		return r.Adapter
	}
	return r.ID
}

// grantLogin is the login a box is granted to get the record: its grant key
// in its profile.
func (r authRecord) grantLogin() string { return profLogin(r.Profile, r.grantKey()) }

type authMeta struct {
	ExpiresAt    time.Time        `json:"expires_at,omitempty"`
	ClientID     string           `json:"client_id,omitempty"`
	ClientSecret string           `json:"client_secret,omitempty"`
	Flow         agents.OAuthFlow `json:"flow,omitempty"`
	// Account is who the login is for (an email or username), when the login
	// keeps no files that say so.
	Account string    `json:"account,omitempty"`
	Updated time.Time `json:"updated,omitempty"`
}

type oauthSession struct {
	id         string
	adapter    string
	profile    string // the credential profile the login goes in
	flow       agents.OAuthFlow
	deviceCfg  auth.DeviceConfig
	deviceSess *auth.DeviceSession
	pkceCfg    auth.PKCEConfig
	pkceSess   *auth.PKCESession
	expiresAt  time.Time

	// A Device Flow started from the web console has a background poller
	// (cancel stops it); its outcome waits here until the page asks for it.
	cancel context.CancelFunc
	done   bool
	entry  api.AuthEntry
	err    error
}

// oauthInputError is an OAuth request hutchd refuses before asking the
// provider anything: a bad adapter, profile or flow.
type oauthInputError struct{ error }

func validAuthToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || (i > 0 && (c == '-' || c == '_' || c == '.'))
		if !ok {
			return false
		}
	}
	return true
}

func validateAPIKeyValue(k string) error {
	if len(k) < 8 {
		return errors.New("api_key is too short (minimum 8 characters)")
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if c < 0x21 || c == 0x7f {
			return errors.New("api_key must not contain whitespace or control characters")
		}
	}
	return nil
}

func validEnvVarName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		letter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		digit := c >= '0' && c <= '9'
		if (i == 0 && !letter) || (i > 0 && !letter && !digit) {
			return false
		}
	}
	return true
}

// parseAuthTarget reads a login's name: an adapter, one of its declared key
// slots ("opencode:openai"), or a provider. A credential profile is never part
// of the name; it's chosen with --profile.
func parseAuthTarget(raw, kind string) (id, adapter, slot string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == githubAdapter && kind != "provider" {
		return "", "", "", rpc.Errorf(rpc.Invalid, "GitHub isn't in credential profiles: sign in to an account with hutch login gh, and sign out with hutch github rm")
	}
	if kind == "provider" || strings.HasPrefix(raw, "provider/") {
		name := strings.TrimPrefix(raw, "provider/")
		if !validAuthToken(name) {
			return "", "", "", fmt.Errorf("invalid provider name %q", raw)
		}
		return "provider/" + name, "", "", nil
	}
	a, sl, hasSlot := strings.Cut(raw, ":")
	if !validAuthToken(a) {
		return "", "", "", fmt.Errorf("invalid adapter name %q", a)
	}
	if hasSlot && sl != "" && sl != "default" {
		if !validAuthToken(sl) {
			return "", "", "", fmt.Errorf("invalid key slot %q", sl)
		}
		return a + ":" + sl, a, sl, nil
	}
	return a, a, "", nil
}

func hostTargetFromHTTPS(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", fmt.Errorf("base_url %q must be an https:// URL", raw)
	}
	if p := u.Port(); p != "" && p != "443" {
		return strings.ToLower(u.Hostname()) + ":" + p, nil
	}
	return strings.ToLower(u.Hostname()), nil
}

// authRecords is every record in a profile.
func (s *Server) authRecords(profile string) ([]authRecord, error) {
	parts, err := s.store.layerParts(profileParts(profile) + "auth/")
	if err != nil {
		return nil, err
	}
	var out []authRecord
	for name, p := range parts {
		if !strings.HasSuffix(name, "/record") {
			continue
		}
		var r authRecord
		if err := json.Unmarshal(p.content, &r); err != nil {
			return nil, err
		}
		r.Profile = profile
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b authRecord) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// allAuthRecords is every profile's records.
func (s *Server) allAuthRecords() ([]authRecord, error) {
	names, err := s.profileNames()
	if err != nil {
		return nil, err
	}
	var out []authRecord
	for _, p := range names {
		recs, err := s.authRecords(p)
		if err != nil {
			return nil, err
		}
		out = append(out, recs...)
	}
	return out, nil
}

func (s *Server) authRecord(profile, id string) (*authRecord, error) {
	p, err := s.store.layerPart(authRecordPart(profile, id))
	if err != nil || len(p.content) == 0 {
		return nil, err
	}
	var r authRecord
	if err := json.Unmarshal(p.content, &r); err != nil {
		return nil, err
	}
	r.Profile = profile
	return &r, nil
}

func (s *Server) authSecrets(profile, id string) ([]keys.Secret, error) {
	p, err := s.store.layerPart(authKeysPart(profile, id))
	if err != nil || len(p.content) == 0 {
		return nil, err
	}
	var out []keys.Secret
	if err := json.Unmarshal(p.content, &out); err != nil {
		return nil, err
	}
	rec, err := s.authRecord(profile, id)
	if err != nil || rec == nil || rec.Provider == "" {
		return out, err
	}
	key, err := s.providerKey(profile, rec.Provider)
	if err != nil || key.Value == "" {
		return nil, err
	}
	for i := range out {
		out[i].Real = key.Value
	}
	return out, nil
}

func (s *Server) authMeta(profile, name string) (authMeta, error) {
	return s.accountMeta(profile, name, primaryAccount)
}

func (s *Server) accountMeta(profile, name, account string) (authMeta, error) {
	p, err := s.store.layerPart(accountMetaPart(profile, name, account))
	if err != nil || len(p.content) == 0 {
		return authMeta{}, err
	}
	var m authMeta
	return m, json.Unmarshal(p.content, &m)
}

func (s *Server) putAuthMeta(profile, name string, m authMeta) error {
	m.Updated = time.Now().UTC()
	data, _ := json.Marshal(m)
	_, _, err := s.store.putLayerPart(authMetaPart(profile, name), -1, data)
	return err
}

func (s *Server) authSet(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.AuthSetParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	rec, err := s.authRecordFor(&p)
	if err != nil {
		return nil, err
	}
	if rec.Profile, err = s.resolveProfile(p.Profile); err != nil {
		return nil, err
	}
	return s.storeAuth(ctx, rec, p.APIKey)
}

// authRecordFor checks what to seal and says how: every error it returns is
// the caller's to fix.
func (s *Server) authRecordFor(p *api.AuthSetParams) (authRecord, error) {
	p.APIKey = strings.TrimSpace(p.APIKey)
	if err := validateAPIKeyValue(p.APIKey); err != nil {
		return authRecord{}, err
	}
	kind := p.Kind
	if kind == "" {
		if strings.HasPrefix(p.Name, "provider/") {
			kind = "provider"
		} else {
			kind = "api_key"
		}
	}
	if kind != "api_key" && kind != "provider" {
		return authRecord{}, fmt.Errorf("unsupported auth kind %q (want api_key or provider)", kind)
	}
	id, adapterName, slot, err := parseAuthTarget(p.Name, kind)
	if err != nil {
		return authRecord{}, err
	}
	set, err := s.adapters()
	if err != nil {
		return authRecord{}, err
	}

	now := time.Now().UTC()
	rec := authRecord{
		ID:         id,
		Kind:       kind,
		Adapter:    adapterName,
		Protocol:   strings.ToLower(strings.TrimSpace(p.Protocol)),
		Env:        strings.TrimSpace(p.Env),
		BaseURL:    strings.TrimSpace(p.BaseURL),
		BaseURLEnv: strings.TrimSpace(p.BaseURLEnv),
		Header:     strings.TrimSpace(p.Header),
		Created:    now,
		Updated:    now,
	}

	var hosts []string
	for _, h := range p.Hosts {
		h = strings.TrimSpace(strings.ToLower(h))
		if h != "" {
			hosts = append(hosts, h)
		}
	}
	if rec.BaseURL != "" {
		bh, err := hostTargetFromHTTPS(rec.BaseURL)
		if err != nil {
			return authRecord{}, err
		}
		if !slices.Contains(hosts, bh) {
			hosts = append(hosts, bh)
		}
	}

	if kind == "provider" {
		if rec.BaseURL == "" {
			return authRecord{}, errors.New("provider requires --base-url (https://...)")
		}
		if rec.Protocol != "anthropic" && rec.Protocol != "openai" {
			return authRecord{}, fmt.Errorf("provider requires --protocol anthropic or openai, got %q", rec.Protocol)
		}
		if rec.Env == "" {
			if rec.Protocol == "anthropic" {
				rec.Env = "ANTHROPIC_API_KEY"
				rec.BaseURLEnv = cmp.Or(rec.BaseURLEnv, "ANTHROPIC_BASE_URL")
				rec.Header = cmp.Or(rec.Header, "X-Api-Key")
			} else {
				rec.Env = "OPENAI_API_KEY"
				rec.BaseURLEnv = cmp.Or(rec.BaseURLEnv, "OPENAI_BASE_URL")
			}
		}
	} else {
		a := set[adapterName]
		if a == nil {
			return authRecord{}, fmt.Errorf("unknown adapter %q", adapterName)
		}
		var spec *agents.APIKeySpec
		if slot != "" {
			s, ok := a.APIKeys[slot]
			if !ok {
				return authRecord{}, fmt.Errorf("%s has no key slot %q; credential profiles are chosen with --profile", adapterName, slot)
			}
			rec.Slot = true
			spec = &s
		}
		if spec == nil {
			spec = a.APIKey
		}
		if spec != nil {
			rec.Env = cmp.Or(rec.Env, spec.Env)
			rec.BaseURLEnv = cmp.Or(rec.BaseURLEnv, spec.BaseURLEnv)
			rec.Header = cmp.Or(rec.Header, spec.Header)
		}
		if len(hosts) == 0 {
			if spec != nil && len(spec.Hosts) > 0 {
				hosts = append(hosts, spec.Hosts...)
			} else {
				hosts = append(hosts, a.Hosts...)
			}
		}
		if rec.Env == "" {
			return authRecord{}, fmt.Errorf("adapter %q does not declare [api_key].env; pass --env", adapterName)
		}
	}
	if !validEnvVarName(rec.Env) {
		return authRecord{}, fmt.Errorf("invalid env variable name %q", rec.Env)
	}
	if rec.BaseURLEnv != "" && !validEnvVarName(rec.BaseURLEnv) {
		return authRecord{}, fmt.Errorf("invalid base_url_env variable name %q", rec.BaseURLEnv)
	}
	if len(hosts) == 0 {
		return authRecord{}, rpc.Errorf(rpc.Invalid, "at least one allowed HTTPS host is required")
	}
	rec.Hosts = hosts
	return rec, nil
}

// storeAuth seals the key for rec, in its profile, and pushes it to the
// proxies and boxes.
func (s *Server) storeAuth(ctx context.Context, rec authRecord, apiKey string) (api.AuthEntry, error) {
	id := rec.ID
	set, err := s.adapters()
	if err != nil {
		return api.AuthEntry{}, err
	}
	selects := rec.Kind == "api_key" && !rec.Slot && selectsAuthMethod(set[rec.Adapter])
	s.keysMu.Lock()
	prof, err := s.resolveProfile(s.currentProfile(rec.Profile))
	if err != nil {
		s.keysMu.Unlock()
		return api.AuthEntry{}, err
	}
	rec.Profile = prof
	if rec.Kind == "api_key" {
		rec.Provider = providerForKey(set[cmp.Or(rec.Adapter, id)], id)
	}
	if prev, _ := s.authRecord(prof, id); prev != nil && !prev.Created.IsZero() {
		rec.Created = prev.Created
	}
	oldSecrets, err := s.authSecrets(prof, id)
	if err != nil {
		s.keysMu.Unlock()
		return api.AuthEntry{}, err
	}
	sec := keys.Secret{Key: keys.Norm(rec.Env), Real: apiKey}
	if len(oldSecrets) > 0 && len(oldSecrets[0].Placeholders) > 0 {
		sec.Placeholders = slices.Clone(oldSecrets[0].Placeholders)
		if oldSecrets[0].Real != apiKey && keys.IsJWT(apiKey) {
			sec.Placeholders = append([]string{keys.Placeholder(apiKey)}, sec.Placeholders...)
		}
	} else {
		sec.Placeholders = []string{keys.Placeholder(apiKey)}
	}
	updates := map[string][]byte{}
	if rec.Provider != "" {
		key, err := s.providerKey(prof, rec.Provider)
		if err != nil {
			s.keysMu.Unlock()
			return api.AuthEntry{}, err
		}
		hosts := slices.Clone(rec.Hosts)
		if key.Value == apiKey {
			for _, host := range key.Hosts {
				if !slices.Contains(hosts, host) {
					hosts = append(hosts, host)
				}
			}
		}
		updates[providerKeyPart(prof, rec.Provider)], _ = json.Marshal(providerKey{apiKey, hosts})
		sec.Real = ""
	}
	updates[authRecordPart(prof, id)], _ = json.Marshal(rec)
	updates[authKeysPart(prof, id)], _ = json.Marshal([]keys.Secret{sec})
	if selects {
		updates[activeAuthPart(prof, id)] = encodeAuthSelection(set[rec.Adapter], apiKeyMethod)
	}
	err = s.store.putLayerParts(updates)
	s.keysMu.Unlock()
	if err != nil {
		return api.AuthEntry{}, err
	}
	if !selects {
		s.loginWorks(profLogin(prof, id))
	}
	s.pushKeys(ctx, nil)
	if selects {
		s.pushSelectedAuth(ctx, prof, id)
	} else {
		s.pushAuthEnv(ctx, rec.grantLogin())
	}
	return api.AuthEntry{
		Name:     rec.ID,
		Adapter:  rec.Adapter,
		Profile:  prof,
		Kind:     rec.Kind,
		Active:   selects,
		Health:   auth.HealthAPIKey,
		Protocol: rec.Protocol,
		Env:      rec.Env,
		BaseURL:  rec.BaseURL,
		Hosts:    rec.Hosts,
		Updated:  rec.Updated,
	}, nil
}

func (s *Server) authRm(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.AuthRmParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	id, _, _, err := parseAuthTarget(p.Name, p.Kind)
	if err != nil {
		return nil, err
	}
	set, err := s.adapters()
	if err != nil {
		return nil, err
	}
	selects := selectsAuthMethod(set[id])
	keeps := keepsSignIns(set[id])
	s.keysMu.Lock()
	prof, err := s.resolveProfile(p.Profile)
	if err != nil {
		s.keysMu.Unlock()
		return nil, err
	}
	if p.Account != "" && !keeps {
		s.keysMu.Unlock()
		return nil, rpc.Errorf(rpc.Invalid, "%s keeps one sign-in", id)
	}
	if keeps && (p.Account != "" || p.Kind == "oauth") {
		done, err := s.rmSignIn(prof, id, p.Account)
		if err != nil || done {
			s.keysMu.Unlock()
			if err != nil {
				return nil, err
			}
			s.loginWorks(profLogin(prof, id))
			s.pushKeys(ctx, nil)
			if liveSwitch(id) {
				s.pushLiveSwitch(ctx, prof, id)
			} else {
				s.pushSelectedAuth(ctx, prof, id)
			}
			return nil, nil
		}
		p.Kind = "oauth" // it's the only sign-in
	}
	grant := profLogin(prof, id)
	prev, err := s.authRecord(prof, id)
	if err != nil {
		s.keysMu.Unlock()
		return nil, err
	}
	var keysToDelete []string
	if prev != nil {
		grant = prev.grantLogin()
		if p.Kind == "" || p.Kind == prev.Kind {
			keysToDelete = append(keysToDelete, authRecordPart(prof, id), authKeysPart(prof, id))
			if prev.Provider != "" {
				recs, err := s.authRecords(prof)
				if err != nil {
					s.keysMu.Unlock()
					return nil, err
				}
				if !slices.ContainsFunc(recs, func(r authRecord) bool { return r.ID != id && r.Provider == prev.Provider }) {
					keysToDelete = append(keysToDelete, providerKeyPart(prof, prev.Provider))
				}
			}
		}
	}
	if p.Kind == "" || p.Kind == "oauth" {
		keysToDelete = append(keysToDelete, signInPartNames(prof, id, primaryAccount)...)
	}
	// At most one method remains, so it becomes active by default.
	if selects {
		keysToDelete = append(keysToDelete, activeAuthPart(prof, id))
	}
	if keeps && p.Kind == "" {
		others, err := s.otherSignIns(prof, id)
		if err != nil {
			s.keysMu.Unlock()
			return nil, err
		}
		for _, in := range others {
			keysToDelete = append(keysToDelete, signInPartNames(prof, id, in.slot)...)
		}
	}
	err = s.moveSignIns(prof, nil, keysToDelete)
	s.keysMu.Unlock()
	if err != nil {
		return nil, err
	}
	if p.Kind != "api_key" {
		s.loginWorks(profLogin(prof, id))
	}
	s.pushKeys(ctx, nil)
	if selects {
		s.pushSelectedAuth(ctx, prof, id)
	} else {
		s.pushAuthEnv(ctx, grant)
	}
	return nil, nil
}

// authLogins builds keys.Login entries for every profile's sealed API keys,
// file-less OAuth logins and custom providers.
func (s *Server) authLogins() ([]keys.Login, error) {
	recs, err := s.allAuthRecords()
	if err != nil {
		return nil, err
	}
	recs, err = s.activeAuthRecords(recs)
	if err != nil {
		return nil, err
	}
	var out []keys.Login
	for _, r := range recs {
		secs, err := s.authSecrets(r.Profile, r.ID)
		if err != nil {
			return nil, err
		}
		hosts := r.Hosts
		if r.Provider != "" {
			// A losing alias may have pointed at a private endpoint. It
			// cannot extend the host scope of the winning key.
			key, err := s.providerKey(r.Profile, r.Provider)
			if err != nil {
				return nil, err
			}
			hosts = slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return !slices.Contains(key.Hosts, h) })
		}
		if len(secs) == 0 || len(hosts) == 0 {
			continue
		}
		var headers []string
		if r.Header != "" {
			headers = []string{r.Header}
		}
		name := "auth/" + r.ID
		if r.Kind == "provider" {
			name = r.ID
		}
		out = append(out, keys.Login{
			Name:    profLogin(r.Profile, name),
			Adapter: r.grantLogin(),
			Hosts:   hosts,
			Headers: headers,
			Secrets: secs,
		})
	}
	return out, nil
}

// authEnvForBox returns KEY=VALUE lines (with PLACEHOLDERS ONLY, never real keys)
// to append to /etc/hutch/env for every API-key login granted to creds.
func (s *Server) authEnvForBox(creds []string) ([]string, error) {
	recs, err := s.grantedRecords(creds)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, r := range recs {
		if r.Kind != "api_key" || r.Env == "" {
			continue
		}
		secs, err := s.authSecrets(r.Profile, r.ID)
		if err != nil || len(secs) == 0 || len(secs[0].Placeholders) == 0 {
			continue
		}
		lines = append(lines, r.Env+"="+secs[0].Placeholders[0])
		if r.BaseURL != "" && r.BaseURLEnv != "" {
			lines = append(lines, r.BaseURLEnv+"="+r.BaseURL)
		}
	}
	return lines, nil
}

// foreignAuthEnv names the variables /etc/hutch/env sets for creds' API-key
// logins of agents other than agent, which agent's thread mustn't see: OpenCode's
// ANTHROPIC_API_KEY would otherwise stop Claude Code at "use this API key?" and
// take over from its own login. A variable agent's own login sets stays, and so
// do logins of adapters that aren't agents.
func (s *Server) foreignAuthEnv(creds []string, agent string, set agents.Set) ([]string, error) {
	recs, err := s.grantedRecords(creds)
	if err != nil {
		return nil, err
	}
	own, foreign := map[string]bool{}, []string{}
	for _, r := range recs {
		if r.Kind != "api_key" || r.Env == "" {
			continue
		}
		names := []string{r.Env}
		if r.BaseURL != "" && r.BaseURLEnv != "" {
			names = append(names, r.BaseURLEnv)
		}
		for _, n := range names {
			other := set[r.Adapter]
			if r.Adapter == agent {
				own[n] = true
			} else if other != nil && other.Agent() && !slices.Contains(foreign, n) {
				foreign = append(foreign, n)
			}
		}
	}
	return slices.DeleteFunc(foreign, func(n string) bool { return own[n] }), nil
}

// ownAuthEnv is KEY=VALUE lines (placeholders only) for a launch of agent: the
// variables its own API-key logins granted to creds set, where /etc/hutch/env
// would give it another login's value. The file is box-wide and its last line
// wins, and two agents can use the same variable: Codex's OPENAI_API_KEY and
// OpenCode's openai slot, Antigravity's GEMINI_API_KEY and the gemini slots.
// Without this a Codex thread would run on OpenCode's key. Among one agent's
// logins the later ID wins, as in the file, so a declared slot
// (opencode:anthropic) beats the agent's default key.
func (s *Server) ownAuthEnv(creds []string, agent string) ([]string, error) {
	recs, err := s.grantedRecords(creds)
	if err != nil {
		return nil, err
	}
	file, own := map[string]string{}, map[string]string{}
	for _, r := range recs {
		if r.Kind != "api_key" || r.Env == "" {
			continue
		}
		secs, err := s.authSecrets(r.Profile, r.ID)
		if err != nil || len(secs) == 0 || len(secs[0].Placeholders) == 0 {
			continue
		}
		vars := map[string]string{r.Env: secs[0].Placeholders[0]}
		if r.BaseURL != "" && r.BaseURLEnv != "" {
			vars[r.BaseURLEnv] = r.BaseURL
		}
		for k, v := range vars {
			file[k] = v
			if r.Adapter == agent {
				own[k] = v
			}
		}
	}
	var lines []string
	for _, k := range slices.Sorted(maps.Keys(own)) {
		if file[k] != own[k] {
			lines = append(lines, k+"="+own[k])
		}
	}
	return lines, nil
}

// grantedRecords is the records of creds' profile that creds grant.
func (s *Server) grantedRecords(creds []string) ([]authRecord, error) {
	prof := keys.GrantProfile(creds)
	if prof == "" {
		return nil, nil
	}
	recs, err := s.authRecords(prof)
	if err != nil {
		return nil, err
	}
	recs = slices.DeleteFunc(recs, func(r authRecord) bool { return !keys.Granted(creds, r.grantLogin()) })
	return s.activeAuthRecords(recs)
}

// pushAuthEnv updates /etc/hutch/env on running boxes granted authID, a
// login in a profile ("work:claude").
func (s *Server) pushAuthEnv(ctx context.Context, authID string) {
	boxes, err := s.store.boxes()
	if err != nil {
		return
	}
	for _, b := range boxes {
		if b.State != api.BoxRunning {
			continue
		}
		creds, err := s.store.boxCredentials(b.ID)
		if err != nil || !keys.Granted(creds, authID) {
			continue
		}
		w, err := s.worker(b.Worker)
		if err != nil || !s.proxied(ctx, w, b.ID) {
			continue
		}
		if err := s.boxKeys(ctx, w, b.ID); err != nil {
			log.Printf("auth: update env on %s: %v", b.ID, err)
		}
	}
}

func (s *Server) checkThreadProvider(_ context.Context, p api.ThreadParams, _ *rpc.Out) (any, error) {
	return nil, s.validateThreadProvider(p)
}

// validateThreadProvider is the creation preflight, before a box exists.
func (s *Server) validateThreadProvider(p api.ThreadParams) error {
	if p.Provider == "" {
		return nil
	}
	set, err := s.adapters()
	if err != nil {
		return err
	}
	prof := p.Profile
	if prof == "" && p.Box != "" {
		prof = s.boxProfile(p.Box)
	}
	if prof, err = s.resolveProfile(prof); err != nil {
		return err
	}
	_, _, err = s.checkProvider(prof, cmp.Or(p.Agent, s.profileDefaultAgent(prof)), p.Provider, p.Model, set)
	return err
}

// checkProvider finds a custom provider in a profile and checks agentName can use it.
func (s *Server) checkProvider(profile, agentName, provider, model string, set agents.Set) (*authRecord, string, error) {
	a := set[agentName]
	if a == nil {
		return nil, "", rpc.Errorf(rpc.Invalid, "unknown agent %q", agentName)
	}
	if a.NoCustomProviders {
		return nil, "", rpc.Errorf(rpc.Invalid, "agent %s can't use a custom provider", agentName)
	}
	if agentName == "pi" && strings.TrimSpace(model) == "" {
		return nil, "", rpc.Errorf(rpc.Invalid, "pi requires --model with --provider; use a model ID in the provider's format")
	}
	name := strings.TrimPrefix(strings.TrimSpace(provider), "provider/")
	if !validAuthToken(name) {
		return nil, "", rpc.Errorf(rpc.Invalid, "invalid provider name %q", provider)
	}
	id := "provider/" + name
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	rec, err := s.authRecord(profile, id)
	var secs []keys.Secret
	if err == nil && rec != nil {
		secs, err = s.authSecrets(profile, id)
	}
	if err != nil {
		return nil, "", err
	}
	if rec == nil || rec.Kind != "provider" || len(secs) == 0 || len(secs[0].Placeholders) == 0 {
		return nil, "", rpc.Errorf(rpc.Invalid, "no provider %q in credential profile %s: hutch auth provider add %s --profile %s --base-url ... --protocol anthropic|openai", name, profile, name, profile)
	}
	if len(a.Protocols) > 0 && !slices.Contains(a.Protocols, rec.Protocol) {
		return nil, "", rpc.Errorf(rpc.Invalid, "agent %s speaks %s, which is incompatible with provider %s (%s)",
			agentName, strings.Join(a.Protocols, "/"), name, rec.Protocol)
	}
	return rec, secs[0].Placeholders[0], nil
}

type providerLaunch struct {
	env, args []string
	files     []guestproto.File
	model     string
}

// threadProvider validates the selection, grants it to the box, and prepares the
// launch with the placeholder as its only provider credential.
func (s *Server) threadProvider(ctx context.Context, box, agentName, provider, model string, set agents.Set) (providerLaunch, error) {
	if provider == "" {
		return providerLaunch{model: model}, nil
	}
	creds, err := s.store.boxCredentials(box)
	if err != nil {
		return providerLaunch{}, err
	}
	prof, err := s.resolveProfile(keys.GrantProfile(creds))
	if err != nil {
		return providerLaunch{}, err
	}
	if !keys.Granted(creds, profLogin(prof, "provider/"+strings.TrimPrefix(strings.TrimSpace(provider), "provider/"))) {
		if err := s.allowGrant(ctx, prof); err != nil {
			return providerLaunch{}, err
		}
	}
	rec, ph, err := s.checkProvider(prof, agentName, provider, model, set)
	if err != nil {
		return providerLaunch{}, err
	}
	id := rec.ID
	name := strings.TrimPrefix(id, "provider/")
	a := set[agentName]
	// Ensure the box is granted this provider in keys.Table.
	if login := rec.grantLogin(); !keys.Granted(creds, login) {
		if err := s.addGrant(ctx, box, login); err != nil {
			return providerLaunch{}, err
		}
		s.pushKeys(ctx, nil)
	}
	if agentName == "pi" {
		return piProviderLaunch(name, strings.TrimSpace(model), rec, ph)
	}
	launch := providerLaunch{model: model, args: a.ProviderFlags(rec.Protocol, name, rec.BaseURL)}
	var envVars []string
	if tmpl := a.ProviderEnv[rec.Protocol]; tmpl != "" {
		r := strings.NewReplacer("{base_url}", rec.BaseURL, "{key}", ph)
		for _, f := range strings.Fields(tmpl) {
			envVars = append(envVars, r.Replace(f))
		}
		launch.env = envVars
		return launch, nil
	}
	switch rec.Protocol {
	case "anthropic":
		envVars = append(envVars, "ANTHROPIC_BASE_URL="+rec.BaseURL, "ANTHROPIC_API_KEY="+ph, "ANTHROPIC_AUTH_TOKEN="+ph)
	case "openai":
		envVars = append(envVars, "OPENAI_BASE_URL="+rec.BaseURL, "OPENAI_API_KEY="+ph)
	default:
		if rec.BaseURLEnv != "" && rec.BaseURL != "" {
			envVars = append(envVars, rec.BaseURLEnv+"="+rec.BaseURL)
		}
		if rec.Env != "" {
			envVars = append(envVars, rec.Env+"="+ph)
		}
	}
	launch.env = envVars
	return launch, nil
}

// --- Zero-leak remote gateway secret sealing ---

type gatewayState struct {
	Hosts   []string      `json:"hosts"`
	Headers []string      `json:"headers,omitempty"`
	Secrets []keys.Secret `json:"secrets"`
}

func (s *Server) gatewayState(adapter string) (*gatewayState, error) {
	p, err := s.store.layerPart(keysPrefix + adapter + "/gateway")
	if err != nil || len(p.content) == 0 {
		return nil, err
	}
	var st gatewayState
	if err := json.Unmarshal(p.content, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// syncGateway seals remote gateway secrets split out of an adapter's config
// (such as Claude's ANTHROPIC_AUTH_TOKEN / ANTHROPIC_API_KEY / custom headers),
// preserving existing placeholders across rotations and scoping them strictly to
// the gateway URL's HTTPS host.
func (s *Server) syncGateway(a *agents.Adapter, layer api.UserLayer, secretFiles []guestproto.File) error {
	old, err := s.gatewayState(a.Name)
	if err != nil {
		return err
	}
	var oldSecs []keys.Secret
	if old != nil {
		oldSecs = old.Secrets
	}
	hosts := gatewayHostsFromLayer(a, layer)
	var foundKeys []string
	found := map[string]string{}
	headerSet := map[string]bool{}

	for _, f := range secretFiles {
		var doc map[string]any
		if err := json.Unmarshal(f.Data, &doc); err != nil {
			continue
		}
		for _, src := range a.Config {
			if src.File != f.Path || len(src.Gateway) == 0 {
				continue
			}
			for _, field := range src.Gateway {
				v, ok := agents.MCPField(doc, field)
				if !ok {
					continue
				}
				str, ok := v.(string)
				if !ok || strings.TrimSpace(str) == "" {
					continue
				}
				if strings.HasSuffix(strings.ToUpper(field), "CUSTOM_HEADERS") {
					for hdr, val := range userlayer.CustomHeaders(str) {
						if userlayer.GatewaySecret(hdr, val) {
							headerSet[hdr] = true
							k := keys.Norm(field + "." + hdr)
							if _, dup := found[val]; !dup {
								found[val] = k
								foundKeys = append(foundKeys, val)
							}
						}
					}
					continue
				}
				if userlayer.GatewaySecret(field, str) {
					if _, dup := found[str]; !dup {
						found[str] = keys.Norm(field)
						foundKeys = append(foundKeys, str)
					}
				}
			}
		}
	}
	slices.Sort(foundKeys)
	var outSecs []keys.Secret
	taken := map[int]bool{}
	for _, real := range foundKeys {
		sec := keys.Secret{Key: found[real], Real: real}
		i := slices.IndexFunc(oldSecs, func(o keys.Secret) bool { return o.Real == real })
		if i < 0 {
			for idx, o := range oldSecs {
				if o.Key == sec.Key && !taken[idx] {
					i = idx
					break
				}
			}
		}
		if i >= 0 && !taken[i] {
			taken[i] = true
			sec.Placeholders = slices.Clone(oldSecs[i].Placeholders)
			if oldSecs[i].Real != real && keys.IsJWT(real) {
				sec.Placeholders = append([]string{keys.Placeholder(real)}, sec.Placeholders...)
			}
		}
		if len(sec.Placeholders) == 0 {
			sec.Placeholders = []string{keys.Placeholder(real)}
		}
		outSecs = append(outSecs, sec)
	}
	headers := slices.Sorted(maps.Keys(headerSet))
	st := gatewayState{Hosts: hosts, Headers: headers, Secrets: outSecs}
	data, _ := json.Marshal(st)
	_, _, err = s.store.putLayerPart(keysPrefix+a.Name+"/gateway", -1, data)
	return err
}

func gatewayHostsFromLayer(a *agents.Adapter, layer api.UserLayer) []string {
	var hosts []string
	seen := map[string]bool{}
	for _, src := range a.Config {
		if len(src.Gateway) == 0 {
			continue
		}
		for _, f := range layer.Files[a.Name] {
			if f.Path != src.File {
				continue
			}
			var doc map[string]any
			if json.Unmarshal(f.Data, &doc) != nil {
				continue
			}
			for _, field := range src.Gateway {
				v, ok := agents.MCPField(doc, field)
				s, _ := v.(string)
				if !ok || !strings.HasPrefix(strings.ToLower(s), "https://") {
					continue
				}
				if h, err := hostTargetFromHTTPS(s); err == nil && !seen[h] {
					seen[h] = true
					hosts = append(hosts, h)
				}
			}
		}
	}
	if len(hosts) == 0 {
		return a.EffectiveHosts()
	}
	return hosts
}

func (s *Server) gatewayLogins(set agents.Set) ([]keys.Login, error) {
	var out []keys.Login
	for _, a := range set.Sorted() {
		st, err := s.gatewayState(a.Name)
		if err != nil {
			return nil, err
		}
		if st == nil || len(st.Secrets) == 0 || len(st.Hosts) == 0 {
			continue
		}
		out = append(out, keys.Login{
			Name:    a.Name + "/gateway",
			Adapter: a.Name,
			Hosts:   st.Hosts,
			Headers: st.Headers,
			Secrets: st.Secrets,
		})
	}
	return out, nil
}

// expiringLead is how long before its expiry a's sign-in is reported
// expiring: never for one hutchd refreshes itself, which holds a refresh token
// and the URL to use it at, since its expiry asks nothing of the user. Such a
// sign-in shows expired only once a refresh failed to renew it in time.
func expiringLead(a *agents.Adapter, secs []keys.Secret) time.Duration {
	if a != nil && a.TokenURL != "" && slices.ContainsFunc(secs, func(s keys.Secret) bool { return keys.Norm(s.Key) == keys.Norm("refresh_token") }) {
		return 0
	}
	return authExpiringLead
}

// --- Native Host-Side OAuth Broker (Device Flow + PKCE) ---

func (s *Server) authOAuthStart(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.AuthOAuthStartParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	sess, res, err := s.startOAuth(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := s.addOAuthSession(sess); err != nil {
		return nil, err
	}
	return res, nil
}

// startOAuth checks an OAuth request and starts it with the provider. The
// caller registers the session.
func (s *Server) startOAuth(ctx context.Context, p api.AuthOAuthStartParams) (*oauthSession, api.AuthOAuthStartResult, error) {
	var res api.AuthOAuthStartResult
	set, err := s.adapters()
	if err != nil {
		return nil, res, err
	}
	a := set[p.Adapter]
	if p.Adapter == githubAdapter {
		if p.Profile != "" {
			return nil, res, oauthInputError{errors.New("GitHub isn't in credential profiles: sign in to it without one")}
		}
		if a, err = s.githubOAuth(); err != nil {
			return nil, res, err
		}
	}
	if a == nil {
		return nil, res, oauthInputError{fmt.Errorf("unknown adapter %q", p.Adapter)}
	}
	profile, err := s.resolveProfile(p.Profile)
	if err != nil {
		return nil, res, oauthInputError{err}
	}
	flow := agents.OAuthFlow(strings.ToLower(strings.TrimSpace(string(p.Flow))))
	clientID := strings.TrimSpace(p.ClientID)
	clientSecret := ""
	deviceURL := strings.TrimSpace(p.DeviceURL)
	authURL := strings.TrimSpace(p.AuthURL)
	tokenURL := strings.TrimSpace(p.TokenURL)
	scope := strings.TrimSpace(p.Scope)
	redirectURI := strings.TrimSpace(p.RedirectURI)
	var params map[string]string
	var device agents.OAuthSpec
	jsonBody := false
	if a.OAuth != nil {
		device = *a.OAuth
		flow = cmp.Or(flow, a.OAuth.Flow)
		clientID = cmp.Or(clientID, a.OAuth.ClientID)
		clientSecret = a.OAuth.ClientSecret
		deviceURL = cmp.Or(deviceURL, a.OAuth.DeviceURL)
		authURL = cmp.Or(authURL, a.OAuth.AuthURL)
		tokenURL = cmp.Or(tokenURL, a.OAuth.TokenURL)
		scope = cmp.Or(scope, a.OAuth.Scope)
		redirectURI = cmp.Or(redirectURI, a.OAuth.RedirectURI)
		params = a.OAuth.Params
		jsonBody = a.OAuth.TokenBody == "json"
	}
	if flow == "" {
		return nil, res, oauthInputError{fmt.Errorf("adapter %q does not support host-side OAuth; use hutch login %s or hutch auth set %s", p.Adapter, p.Adapter, p.Adapter)}
	}
	rawID := make([]byte, 16)
	rand.Read(rawID)
	sid := hex.EncodeToString(rawID)

	sess := &oauthSession{
		id:      sid,
		adapter: p.Adapter,
		profile: profile,
		flow:    flow,
	}
	res.SessionID = sid
	res.Flow = flow

	switch flow {
	case agents.OAuthDevice:
		cfg := auth.DeviceConfig{
			ClientID:        clientID,
			DeviceURL:       deviceURL,
			TokenURL:        tokenURL,
			Scope:           scope,
			API:             device.DeviceAPI,
			PollURL:         device.PollURL,
			VerificationURI: device.VerificationURI,
			RedirectURI:     redirectURI,
			HTTPClient:      s.authHTTPClient,
		}
		if cfg.ClientID == "" || cfg.DeviceURL == "" || cfg.TokenURL == "" {
			return nil, res, oauthInputError{errors.New("device flow requires client_id, device_url, and token_url")}
		}
		ds, err := auth.StartDevice(ctx, cfg)
		if err != nil {
			return nil, res, err
		}
		sess.deviceCfg, sess.deviceSess, sess.expiresAt = cfg, ds, ds.ExpiresAt
		res.UserCode = ds.UserCode
		res.VerificationURI = ds.VerificationURI
		res.VerificationURIComplete = ds.VerificationURIComplete
		res.ExpiresAt = ds.ExpiresAt
	case agents.OAuthPKCE:
		cfg := auth.PKCEConfig{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			AuthURL:      authURL,
			TokenURL:     tokenURL,
			RedirectURI:  redirectURI,
			Scope:        scope,
			ExtraParams:  params,
			JSONBody:     jsonBody,
			HTTPClient:   s.authHTTPClient,
		}
		ps, err := auth.StartPKCE(cfg)
		if err != nil {
			return nil, res, oauthInputError{err}
		}
		sess.pkceCfg, sess.pkceSess, sess.expiresAt = cfg, ps, ps.ExpiresAt
		res.AuthorizeURL = ps.AuthorizeURL
		res.ExpiresAt = ps.ExpiresAt
	default:
		return nil, res, oauthInputError{fmt.Errorf("unsupported oauth flow %q (want device or pkce)", flow)}
	}
	return sess, res, nil
}

func (sess *oauthSession) clientID() string {
	return cmp.Or(sess.deviceCfg.ClientID, sess.pkceCfg.ClientID)
}

func (sess *oauthSession) clientSecret() string {
	return sess.pkceCfg.ClientSecret
}

var errTooManyOAuth = errors.New("too many in-flight OAuth sessions; try again shortly")

// addOAuthSession registers sess after dropping expired sessions.
func (s *Server) addOAuthSession(sess *oauthSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.oauthSessions == nil {
		s.oauthSessions = map[string]*oauthSession{}
	}
	now := time.Now().UTC()
	for k, v := range s.oauthSessions {
		if now.After(v.expiresAt) {
			if v.cancel != nil {
				v.cancel()
			}
			delete(s.oauthSessions, k)
		}
	}
	if len(s.oauthSessions) >= maxOAuthSessions {
		return errTooManyOAuth
	}
	s.oauthSessions[sess.id] = sess
	return nil
}

func (s *Server) authOAuthComplete(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.AuthOAuthCompleteParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	sess := s.oauthSessions[p.SessionID]
	if sess != nil && sess.cancel != nil {
		sess = nil // the web console's poller owns it
	} else {
		delete(s.oauthSessions, p.SessionID)
	}
	s.mu.Unlock()
	if sess == nil {
		return nil, errors.New("OAuth session not found or already completed")
	}
	var (
		tok *auth.Token
		err error
	)
	switch sess.flow {
	case agents.OAuthDevice:
		tok, err = auth.PollDevice(ctx, sess.deviceCfg, sess.deviceSess)
	case agents.OAuthPKCE:
		code, perr := auth.ParseCallbackURL(p.CallbackURL, sess.pkceSess.State)
		if perr != nil {
			return nil, perr
		}
		tok, err = auth.ExchangePKCE(ctx, sess.pkceCfg, sess.pkceSess, code)
	default:
		return nil, fmt.Errorf("unknown oauth flow %q", sess.flow)
	}
	if err != nil {
		return nil, err
	}
	return s.storeHostOAuthToken(ctx, sess, tok)
}

func (s *Server) storeHostOAuthToken(ctx context.Context, sess *oauthSession, tok *auth.Token) (api.AuthEntry, error) {
	if sess.adapter == githubAdapter {
		in, err := s.addGitHubAccount(ctx, tok.AccessToken)
		if err != nil {
			return api.AuthEntry{}, err
		}
		return api.AuthEntry{Name: githubAdapter, Adapter: githubAdapter, Kind: "oauth", Health: auth.HealthValid,
			Updated: in.Updated, Account: in.Login, Linked: in.Linked}, nil
	}
	set, err := s.adapters()
	if err != nil {
		return api.AuthEntry{}, err
	}
	a := set[sess.adapter]
	if a == nil {
		return api.AuthEntry{}, fmt.Errorf("unknown adapter %q", sess.adapter)
	}
	id := a.Name
	now := time.Now().UTC()

	// For agy, Claude and Codex, hutchd writes the login files the tool's
	// own login would leave, so boxes use them exactly like a captured login.
	var files []guestproto.File
	switch id {
	case "agy":
		if files, err = agyLoginFiles(tok); err != nil {
			return api.AuthEntry{}, err
		}
	case "claude":
		if files, err = s.claudeLoginFiles(ctx, tok); err != nil {
			return api.AuthEntry{}, err
		}
	case "codex":
		if files, err = codexLoginFiles(tok, sess.clientID()); err != nil {
			return api.AuthEntry{}, err
		}
	case "opencode":
		if files, err = openCodeLoginFiles(tok); err != nil {
			return api.AuthEntry{}, err
		}
	}

	s.keysMu.Lock()
	// The profile may have been renamed or deleted during the sign-in.
	prof, err := s.resolveProfile(s.currentProfile(sess.profile))
	if err != nil {
		s.keysMu.Unlock()
		return api.AuthEntry{}, err
	}
	selects := files != nil && selectsAuthMethod(a)
	// Whether the sign-in is to another account than the active one's, which
	// it takes over from as a switch between sign-ins does.
	otherAccount := false
	account := loginAccount(files)
	if account == "" {
		account = jwtEmail(tok.IDToken)
	}
	meta := authMeta{ExpiresAt: tok.ExpiresAt, ClientID: sess.clientID(), ClientSecret: sess.clientSecret(), Flow: sess.flow, Account: account, Updated: now}
	if files != nil {
		secrets, err := s.secretsForLogin(prof, a, files)
		if err != nil {
			s.keysMu.Unlock()
			return api.AuthEntry{}, err
		}
		updates := map[string][]byte{}
		var del []string
		if keepsSignIns(a) {
			// A sign-in to another account is kept beside this one.
			if updates, del, err = s.keepOtherSignIn(prof, id, account); err != nil {
				s.keysMu.Unlock()
				return api.AuthEntry{}, err
			}
			otherAccount = len(updates) > 0
		}
		if selects {
			updates[activeAuthPart(prof, id)] = encodeAuthSelection(a, signInMethod)
		}
		in := &storedLogin{files: files, secrets: secrets, meta: meta, updated: now}
		if isChatGPT(a) && sess.clientID() == a.OAuth.ClientID && sess.clientSecret() == "" {
			in.accountID = accountHeaders(id, files)["chatgpt-account-id"]
		}
		if in.accountID != "" {
			credential, err := s.chatGPTCredential(prof, in.accountID)
			if err == nil {
				credential, err = shareChatGPTSignIn(in, credential)
			}
			if err != nil {
				s.keysMu.Unlock()
				return api.AuthEntry{}, err
			}
			updates[chatGPTPart(prof, in.accountID)], _ = json.Marshal(credential)
		}
		maps.Copy(updates, signInParts(prof, id, primaryAccount, in))
		if err := s.moveSignIns(prof, updates, del); err != nil {
			s.keysMu.Unlock()
			return api.AuthEntry{}, err
		}
	} else {
		var secs []keys.Secret
		secs = append(secs, keys.Secret{Key: keys.Norm("access_token"), Real: tok.AccessToken, Placeholders: []string{keys.Placeholder(tok.AccessToken)}})
		if tok.RefreshToken != "" {
			secs = append(secs, keys.Secret{Key: keys.Norm("refresh_token"), Real: tok.RefreshToken, Placeholders: []string{keys.Placeholder(tok.RefreshToken)}})
		}
		if tok.IDToken != "" {
			secs = append(secs, keys.Secret{Key: keys.Norm("id_token"), Real: tok.IDToken, Placeholders: []string{keys.Placeholder(tok.IDToken)}})
		}
		envName := ""
		if a.APIKey != nil {
			envName = a.APIKey.Env
		}
		rec := authRecord{
			ID:        id,
			Kind:      "oauth",
			Adapter:   a.Name,
			Profile:   prof,
			Env:       envName,
			Hosts:     a.EffectiveHosts(),
			ExpiresAt: tok.ExpiresAt,
			Created:   now,
			Updated:   now,
		}
		recBytes, _ := json.Marshal(rec)
		secBytes, _ := json.Marshal(secs)
		if err := s.store.putLayerParts(map[string][]byte{
			authRecordPart(prof, id): recBytes,
			authKeysPart(prof, id):   secBytes,
		}); err != nil {
			s.keysMu.Unlock()
			return api.AuthEntry{}, err
		}
		_ = s.putAuthMeta(prof, id, meta)
	}
	s.keysMu.Unlock()

	s.loginWorks(profLogin(prof, id))
	s.pushKeys(ctx, nil)
	if files != nil && otherAccount && liveSwitch(id) {
		s.pushLiveSwitch(ctx, prof, id)
	} else if selects {
		s.pushSelectedAuth(ctx, prof, id)
	} else if files != nil {
		s.pushLogin(ctx, prof, a.Name)
		s.pushAuthEnv(ctx, profLogin(prof, a.Name))
	}
	return api.AuthEntry{
		Name:      id,
		Adapter:   a.Name,
		Profile:   prof,
		Kind:      "oauth",
		Active:    selects,
		Account:   account,
		Health:    auth.EvaluateHealth("oauth", tok.ExpiresAt, false, now, authExpiringLead),
		Hosts:     a.EffectiveHosts(),
		ExpiresAt: tok.ExpiresAt,
		Updated:   now,
	}, nil
}

// --- Auth Status, Health & Usage ---

func (s *Server) authStatus(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.AuthStatusParams
	if len(params) > 0 && string(params) != "null" {
		if err := rpc.Decode(params, &p); err != nil {
			return nil, err
		}
	}
	prof, err := s.resolveProfile(p.Profile)
	if err != nil {
		return nil, err
	}
	entries, err := s.collectAuthStatus(prof)
	if err != nil {
		return nil, err
	}
	return api.AuthStatusResult{Profile: prof, Entries: entries}, nil
}

// recordAccount is who a login with an auth record is for: an OAuth login's
// account as signed in. API keys and providers have none.
func (s *Server) recordAccount(r authRecord) string {
	if r.Kind != "oauth" {
		return ""
	}
	m, _ := s.authMeta(r.Profile, r.ID)
	return m.Account
}

// filesAccount is who a login kept as files is for: what its files say, or
// what hutchd looked up when it signed in.
func (s *Server) filesAccount(profile, name string, files []guestproto.File) string {
	if account := loginAccount(files); account != "" {
		return account
	}
	m, _ := s.authMeta(profile, name)
	return m.Account
}

// profileLogins is a profile's OAuth logins kept as files, by adapter.
func (s *Server) profileLogins(profile string) (map[string]api.Credentials, error) {
	prefix := profileParts(profile)
	parts, err := s.store.layerParts(prefix)
	if err != nil {
		return nil, err
	}
	out := map[string]api.Credentials{}
	for name, p := range parts {
		base, ok := strings.CutSuffix(name, "/"+primaryAccount+"/files")
		if !ok {
			continue
		}
		_, agent, ok := strings.Cut(base, "/login/")
		if !ok || base+"/" != loginPrefix(profile, agent) {
			continue
		}
		in, err := s.loadSignIn(profile, agent, primaryAccount)
		if err != nil {
			return nil, err
		}
		if in != nil {
			out[agent] = api.Credentials{Part: agent, Version: p.version, Updated: p.updated, Files: in.files}
		}
	}
	return out, nil
}

func (s *Server) collectAuthStatus(prof string) ([]api.AuthEntry, error) {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	set, err := s.adapters()
	if err != nil {
		return nil, err
	}
	credByPart, err := s.profileLogins(prof)
	if err != nil {
		return nil, err
	}
	recs, err := s.authRecords(prof)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()

	s.mu.Lock()
	revoked := maps.Clone(s.revoked)
	s.mu.Unlock()
	isRevoked := func(name string) bool { return revoked[profLogin(prof, name)] }

	recByID := map[string]authRecord{}
	for _, r := range recs {
		recByID[r.ID] = r
	}

	entries := []api.AuthEntry{} // an empty list, not null, for API clients
	seen := map[string]bool{}
	expiry := func(r authRecord) time.Time {
		if r.Kind != "oauth" || !r.ExpiresAt.IsZero() {
			return r.ExpiresAt
		}
		m, _ := s.authMeta(prof, r.ID)
		return m.ExpiresAt
	}
	fileLogin := func(a *agents.Adapter, c api.Credentials) api.AuthEntry {
		secs, _ := s.loginSecrets(prof, a.Name)
		exp := s.inferExpiry(prof, a.Name, secs)
		return api.AuthEntry{
			Name:      a.Name,
			Adapter:   a.Name,
			Profile:   prof,
			Kind:      "oauth",
			Health:    auth.EvaluateHealth("oauth", exp, isRevoked(a.Name), now, expiringLead(a, secs)),
			Hosts:     a.Hosts, // where the proxy swaps the login in, not its keys' hosts
			ExpiresAt: exp,
			Updated:   c.Updated,
			Account:   s.filesAccount(prof, a.Name, c.Files),
		}
	}
	recordEntry := func(r authRecord) api.AuthEntry {
		exp := expiry(r)
		account := s.recordAccount(r)
		if r.Kind == "api_key" && !r.Slot && selectsAuthMethod(set[r.Adapter]) {
			if secs, err := s.authSecrets(prof, r.ID); err == nil && len(secs) > 0 {
				key := []rune(secs[0].Real)
				if len(key) >= 8 {
					account = "…" + string(key[len(key)-4:])
				}
			}
		}
		return api.AuthEntry{
			Name:      r.ID,
			Adapter:   r.Adapter,
			Profile:   prof,
			Kind:      r.Kind,
			Health:    auth.EvaluateHealth(r.Kind, exp, r.Kind == "oauth" && isRevoked(r.ID), now, authExpiringLead),
			Protocol:  r.Protocol,
			Env:       r.Env,
			BaseURL:   r.BaseURL,
			Hosts:     r.Hosts,
			ExpiresAt: exp,
			Updated:   r.Updated,
			Account:   account,
		}
	}

	for _, a := range set.Sorted() {
		seen[a.Name] = true
		_, active, err := s.authMethods(prof, a)
		if err != nil {
			return nil, err
		}
		rec, hasRecord := recByID[a.Name]
		c, hasFiles := credByPart[a.Name]
		if hasRecord {
			entry := recordEntry(rec)
			entry.Active = active == apiKeyMethod && rec.Kind == "api_key"
			entries = append(entries, entry)
		}
		if hasFiles && (!hasRecord || rec.Kind != "oauth" && (active != "" || len(a.APIKeys) > 0)) {
			entry := fileLogin(a, c)
			// An agent without a choice of method uses its sign-in beside its keys.
			entry.Active = active == signInMethod || !selectsAuthMethod(a) && keepsSignIns(a)
			entries = append(entries, entry)
		}
		if hasFiles && keepsSignIns(a) {
			others, err := s.otherSignIns(prof, a.Name)
			if err != nil {
				return nil, err
			}
			for _, in := range others {
				// One not in use isn't refreshed until it is again, which renews
				// it then: its expiry asks nothing of the user.
				health := auth.HealthValid
				if expiringLead(a, in.secrets) == authExpiringLead {
					health = auth.EvaluateHealth("oauth", in.meta.ExpiresAt, false, now, authExpiringLead)
				}
				entries = append(entries, api.AuthEntry{Name: a.Name, Adapter: a.Name, Profile: prof, Kind: "oauth",
					Health: health, Hosts: a.Hosts, ExpiresAt: in.meta.ExpiresAt, Updated: in.updated, Account: in.label})
			}
		}
		if hasRecord || hasFiles {
			continue
		}
		entries = append(entries, api.AuthEntry{
			Name:    a.Name,
			Adapter: a.Name,
			Profile: prof,
			Kind:    "oauth",
			Health:  auth.HealthMissing,
			Hosts:   a.EffectiveHosts(),
		})
	}

	// Key slots & custom providers.
	for _, r := range recs {
		if seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		entries = append(entries, recordEntry(r))
	}

	// Synced remote gateway logins, from the user layer: every profile has them.
	for _, a := range set.Sorted() {
		gw, _ := s.gatewayState(a.Name)
		if gw != nil && len(gw.Secrets) > 0 {
			entries = append(entries, api.AuthEntry{
				Name:    a.Name + "/gateway",
				Adapter: a.Name,
				Kind:    "gateway",
				Health:  auth.HealthAPIKey,
				Hosts:   gw.Hosts,
				Detail:  fmt.Sprintf("%d sealed gateway secret(s)", len(gw.Secrets)),
			})
		}
	}
	return entries, nil
}

func (s *Server) inferExpiry(profile, name string, secs []keys.Secret) time.Time {
	if in, err := s.loadSignIn(profile, name, primaryAccount); err == nil && in != nil && !in.meta.ExpiresAt.IsZero() {
		return in.meta.ExpiresAt
	}
	if m, err := s.authMeta(profile, name); err == nil && !m.ExpiresAt.IsZero() {
		return m.ExpiresAt
	}
	for _, sec := range secs {
		if sec.Key == keys.Norm("access_token") {
			if exp, ok := auth.JWTExpiry(sec.Real); ok {
				return exp
			}
		}
	}
	return time.Time{}
}

// authUsage is what every keys proxy counted: the lead's own, and each
// connected worker's, which proxies its boxes' requests.
func (s *Server) authUsage(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	return api.AuthUsageResult{Usage: s.usage()}, nil
}

func (s *Server) usage() []keys.Usage {
	all := s.keyProxy.Usage()
	s.mu.Lock()
	for _, w := range s.workers {
		all = append(all, w.usage...)
	}
	s.mu.Unlock()
	type key struct{ box, login string }
	at := map[key]int{}
	out := []keys.Usage{} // [] in JSON, not null
	for _, u := range all {
		k := key{u.Box, u.Login}
		i, ok := at[k]
		if !ok {
			at[k] = len(out)
			out = append(out, u)
			continue
		}
		m := &out[i]
		m.Requests += u.Requests
		m.Errors += u.Errors
		m.InputTokens += u.InputTokens
		m.OutputTokens += u.OutputTokens
		if u.LastUsed.After(m.LastUsed) {
			m.LastUsed = u.LastUsed
		}
	}
	return out
}

// --- Proactive Background OAuth Refresh ---

func (s *Server) authRefreshLoop(ctx context.Context) {
	t := time.NewTicker(proactiveRefreshCadence)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.checkProactiveRefreshes(ctx)
		}
	}
}

func (s *Server) checkProactiveRefreshes(ctx context.Context) {
	set, err := s.adapters()
	if err != nil {
		return
	}
	profiles, err := s.profileNames()
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for _, prof := range profiles {
		for _, a := range set.Sorted() {
			if a.TokenURL == "" {
				continue
			}
			login := profLogin(prof, a.Name)
			s.mu.Lock()
			isRevoked := s.revoked[login]
			s.mu.Unlock()
			if isRevoked {
				continue
			}
			s.keysMu.Lock()
			_, active, err := s.authMethods(prof, a)
			if err != nil || active == apiKeyMethod {
				s.keysMu.Unlock()
				continue
			}
			secs, err := s.loginSecrets(prof, a.Name)
			exp := s.inferExpiry(prof, a.Name, secs)
			meta, _ := s.authMeta(prof, a.Name)
			s.keysMu.Unlock()
			if err != nil || len(secs) == 0 || exp.IsZero() {
				continue
			}
			if exp.Sub(now) > proactiveRefreshLead {
				continue
			}
			clientID := meta.ClientID
			clientSecret := meta.ClientSecret
			if a.OAuth != nil {
				clientID = cmp.Or(clientID, a.OAuth.ClientID)
				clientSecret = cmp.Or(clientSecret, a.OAuth.ClientSecret)
			}
			if _, err := s.keyProxy.ProactiveRefresh(ctx, login, clientID, clientSecret, nil); err != nil {
				log.Printf("auth: proactive refresh %s: %v", login, err)
				continue
			}
		}
	}
}
