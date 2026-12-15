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
	authRecordPrefix = "auth/record/"
	authMetaPrefix   = "auth/meta/"
	authKeysPrefix   = keysPrefix + "auth/"

	authExpiringLead        = 15 * time.Minute
	proactiveRefreshLead    = 10 * time.Minute
	proactiveRefreshCadence = 2 * time.Minute
	maxOAuthSessions        = 32
)

type authRecord struct {
	ID      string `json:"id"` // "<adapter>", "<adapter>:<profile>", or "provider/<name>"
	Kind    string `json:"kind"`
	Adapter string `json:"adapter,omitempty"`
	Profile string `json:"profile,omitempty"`
	// Slot marks a declared multi-provider key slot (from adapter.APIKeys, e.g.
	// opencode:openai) so boxes granted the adapter (or "*") receive it alongside
	// the adapter's other enabled slots, unlike isolated named profiles.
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
	profile    string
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

func parseAuthTarget(raw, kind string) (id, adapter, profile string, err error) {
	raw = strings.TrimSpace(raw)
	if kind == "provider" {
		name := strings.TrimPrefix(raw, "provider/")
		if !validAuthToken(name) {
			return "", "", "", fmt.Errorf("invalid provider name %q", raw)
		}
		return "provider/" + name, "", "", nil
	}
	if strings.HasPrefix(raw, "provider/") {
		name := strings.TrimPrefix(raw, "provider/")
		if !validAuthToken(name) {
			return "", "", "", fmt.Errorf("invalid provider name %q", raw)
		}
		return "provider/" + name, "", "", nil
	}
	a, prof, hasProf := strings.Cut(raw, ":")
	if !validAuthToken(a) {
		return "", "", "", fmt.Errorf("invalid adapter name %q", a)
	}
	if hasProf {
		if prof == "" || prof == "default" {
			return a, a, "", nil
		}
		if !validAuthToken(prof) {
			return "", "", "", fmt.Errorf("invalid profile name %q", prof)
		}
		return a + ":" + prof, a, prof, nil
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

func (s *Server) authRecords() ([]authRecord, error) {
	parts, err := s.store.layerParts(authRecordPrefix)
	if err != nil {
		return nil, err
	}
	var out []authRecord
	for _, p := range parts {
		var r authRecord
		if err := json.Unmarshal(p.content, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b authRecord) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (s *Server) authRecord(id string) (*authRecord, error) {
	p, err := s.store.layerPart(authRecordPrefix + id)
	if err != nil || len(p.content) == 0 {
		return nil, err
	}
	var r authRecord
	if err := json.Unmarshal(p.content, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Server) authSecrets(id string) ([]keys.Secret, error) {
	p, err := s.store.layerPart(authKeysPrefix + id)
	if err != nil || len(p.content) == 0 {
		return nil, err
	}
	var out []keys.Secret
	if err := json.Unmarshal(p.content, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) authMeta(name string) (authMeta, error) {
	p, err := s.store.layerPart(authMetaPrefix + name)
	if err != nil || len(p.content) == 0 {
		return authMeta{}, err
	}
	var m authMeta
	return m, json.Unmarshal(p.content, &m)
}

func (s *Server) putAuthMeta(name string, m authMeta) error {
	m.Updated = time.Now().UTC()
	data, _ := json.Marshal(m)
	_, _, err := s.store.putLayerPart(authMetaPrefix+name, -1, data)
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
	id, adapterName, profile, err := parseAuthTarget(p.Name, kind)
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
		Profile:    profile,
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
		if profile != "" {
			if s, ok := a.APIKeys[profile]; ok {
				rec.Slot = true
				spec = &s
			}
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

// storeAuth seals the key for rec and pushes it to the proxies and boxes.
func (s *Server) storeAuth(ctx context.Context, rec authRecord, apiKey string) (api.AuthEntry, error) {
	id := rec.ID
	// Asked before taking the lock: GitHub can take a while to answer.
	ghUser := ""
	if id == "gh" {
		ghUser = githubLogin(ctx, apiKey)
	}

	s.keysMu.Lock()
	if prev, _ := s.authRecord(id); prev != nil && !prev.Created.IsZero() {
		rec.Created = prev.Created
	}
	oldSecrets, err := s.authSecrets(id)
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
	recBytes, _ := json.Marshal(rec)
	secBytes, _ := json.Marshal([]keys.Secret{sec})
	updates := map[string][]byte{
		authRecordPrefix + id: recBytes,
		authKeysPrefix + id:   secBytes,
	}
	// If this is GitHub's default login, also synthesize ~/.config/gh/hosts.yml so
	// both `gh` and `git push` work seamlessly using only the placeholder in boxes.
	if id == "gh" {
		ghFiles := synthesizeGHFiles(apiKey, ghUser)
		ghData, _ := json.Marshal(ghFiles)
		ghSecBytes, _ := json.Marshal([]keys.Secret{{Key: keys.Norm("oauth_token"), Real: apiKey, Placeholders: sec.Placeholders}})
		updates[credentialsPrefix+"gh"] = ghData
		updates[keysPrefix+"gh"] = ghSecBytes
	}
	err = s.store.putLayerParts(updates)
	s.keysMu.Unlock()
	if err != nil {
		return api.AuthEntry{}, err
	}
	s.loginWorks(id)
	s.pushKeys(ctx, nil)
	if id == "gh" || id == "agy" {
		s.pushLogin(ctx, id)
	}
	s.pushAuthEnv(ctx, rec.grantKey())
	return api.AuthEntry{
		Name:     rec.ID,
		Adapter:  rec.Adapter,
		Profile:  rec.Profile,
		Kind:     rec.Kind,
		Health:   auth.HealthAPIKey,
		Protocol: rec.Protocol,
		Env:      rec.Env,
		BaseURL:  rec.BaseURL,
		Hosts:    rec.Hosts,
		Updated:  rec.Updated,
	}, nil
}

// synthesizeGHFiles is gh's hosts.yml for a token, naming user when it's known,
// as gh's own login does.
func synthesizeGHFiles(token, user string) []guestproto.File {
	yml := fmt.Sprintf("github.com:\n    oauth_token: %s\n    git_protocol: https\n", token)
	if user != "" {
		yml += fmt.Sprintf("    user: %s\n", user)
	}
	return []guestproto.File{{Path: "~/.config/gh/hosts.yml", Mode: 0o600, Data: []byte(yml)}}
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
	s.keysMu.Lock()
	grant := id
	if prev, _ := s.authRecord(id); prev != nil {
		grant = prev.grantKey()
	}
	keysToDelete := []string{
		authRecordPrefix + id,
		authKeysPrefix + id,
	}
	if p.Kind != "api_key" {
		keysToDelete = append(keysToDelete,
			authMetaPrefix+id,
			credentialsPrefix+id,
			keysPrefix+id,
		)
	}
	for _, key := range keysToDelete {
		_ = s.store.deleteLayerPart(key)
	}
	s.keysMu.Unlock()
	s.loginWorks(id)
	s.pushKeys(ctx, nil)
	if id == "agy" {
		s.pushLogin(ctx, "agy")
	}
	s.pushAuthEnv(ctx, grant)
	return nil, nil
}

// authLogins builds keys.Login entries for all sealed API-key records, named
// profiles, and custom providers.
func (s *Server) authLogins() ([]keys.Login, error) {
	recs, err := s.authRecords()
	if err != nil {
		return nil, err
	}
	var out []keys.Login
	for _, r := range recs {
		secs, err := s.authSecrets(r.ID)
		if err != nil {
			return nil, err
		}
		if len(secs) == 0 || len(r.Hosts) == 0 {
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
			Name:    name,
			Adapter: r.grantKey(),
			Hosts:   r.Hosts,
			Headers: headers,
			Secrets: secs,
		})
	}
	return out, nil
}

// authEnvForBox returns KEY=VALUE lines (with PLACEHOLDERS ONLY, never real keys)
// to append to /etc/hutch/env for every API-key login granted to creds.
func (s *Server) authEnvForBox(creds []string) ([]string, error) {
	recs, err := s.authRecords()
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, r := range recs {
		if r.Kind != "api_key" || r.Env == "" {
			continue
		}
		if !keys.Granted(creds, r.grantKey()) {
			continue
		}
		secs, err := s.authSecrets(r.ID)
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
// do tools' logins, like gh's GH_TOKEN.
func (s *Server) foreignAuthEnv(creds []string, agent string, set agents.Set) ([]string, error) {
	recs, err := s.authRecords()
	if err != nil {
		return nil, err
	}
	own, foreign := map[string]bool{}, []string{}
	for _, r := range recs {
		if r.Kind != "api_key" || r.Env == "" || !keys.Granted(creds, r.grantKey()) {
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
	recs, err := s.authRecords()
	if err != nil {
		return nil, err
	}
	file, own := map[string]string{}, map[string]string{}
	for _, r := range recs {
		if r.Kind != "api_key" || r.Env == "" || !keys.Granted(creds, r.grantKey()) {
			continue
		}
		secs, err := s.authSecrets(r.ID)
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

// pushAuthEnv updates /etc/hutch/env on running boxes granted authID.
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
	_, _, err = s.checkProvider(cmp.Or(p.Agent, "claude"), p.Provider, p.Model, set)
	return err
}

func (s *Server) checkProvider(agentName, provider, model string, set agents.Set) (*authRecord, string, error) {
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
	rec, err := s.authRecord(id)
	var secs []keys.Secret
	if err == nil && rec != nil {
		secs, err = s.authSecrets(id)
	}
	if err != nil {
		return nil, "", err
	}
	if rec == nil || rec.Kind != "provider" || len(secs) == 0 || len(secs[0].Placeholders) == 0 {
		return nil, "", rpc.Errorf(rpc.Invalid, "no provider %q configured: hutch auth provider add %s --base-url ... --protocol anthropic|openai", name, name)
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
	rec, ph, err := s.checkProvider(agentName, provider, model, set)
	if err != nil {
		return providerLaunch{}, err
	}
	id := rec.ID
	name := strings.TrimPrefix(id, "provider/")
	a := set[agentName]
	// Ensure the box is granted this provider in keys.Table.
	creds, err := s.store.boxCredentials(box)
	if err != nil {
		return providerLaunch{}, err
	}
	if !keys.Granted(creds, id) {
		updated := append(slices.Clone(creds), id)
		if err := s.store.setBoxCredentials(box, updated); err != nil {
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
	if a == nil {
		return nil, res, oauthInputError{fmt.Errorf("unknown adapter %q", p.Adapter)}
	}
	profile := strings.TrimSpace(p.Profile)
	if profile == "default" {
		profile = ""
	}
	if profile != "" && !validAuthToken(profile) {
		return nil, res, oauthInputError{fmt.Errorf("invalid profile name %q", profile)}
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
	set, err := s.adapters()
	if err != nil {
		return api.AuthEntry{}, err
	}
	a := set[sess.adapter]
	if a == nil {
		return api.AuthEntry{}, fmt.Errorf("unknown adapter %q", sess.adapter)
	}
	id := a.Name
	if sess.profile != "" && sess.profile != "default" {
		id = a.Name + ":" + sess.profile
	}
	now := time.Now().UTC()

	// For gh, agy, Claude and Codex, hutchd writes the login files the tool's
	// own login would leave, so boxes use them exactly like a captured login.
	var files []guestproto.File
	switch id {
	case "gh":
		files = synthesizeGHFiles(tok.AccessToken, githubLogin(ctx, tok.AccessToken))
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
	if files != nil {
		data, _ := json.Marshal(files)
		if _, _, err := s.store.putLayerPart(credentialsPrefix+a.Name, -1, data); err != nil {
			s.keysMu.Unlock()
			return api.AuthEntry{}, err
		}
		if err := s.syncSecrets(a, files); err != nil {
			s.keysMu.Unlock()
			return api.AuthEntry{}, err
		}
		// A multi-provider agent's login is one more way in: OpenCode's ChatGPT
		// login and its Anthropic key both stay.
		if id != "gh" && len(a.APIKeys) == 0 {
			// As with a captured login, a new login supersedes a sealed API
			// key for the same adapter, so the key doesn't shadow it.
			_ = s.store.deleteLayerPart(authRecordPrefix + a.Name)
			_ = s.store.deleteLayerPart(authKeysPrefix + a.Name)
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
			Profile:   sess.profile,
			Env:       envName,
			Hosts:     a.EffectiveHosts(),
			ExpiresAt: tok.ExpiresAt,
			Created:   now,
			Updated:   now,
		}
		recBytes, _ := json.Marshal(rec)
		secBytes, _ := json.Marshal(secs)
		if err := s.store.putLayerParts(map[string][]byte{
			authRecordPrefix + id: recBytes,
			authKeysPrefix + id:   secBytes,
		}); err != nil {
			s.keysMu.Unlock()
			return api.AuthEntry{}, err
		}
	}
	account := loginAccount(files)
	if account == "" {
		account = jwtEmail(tok.IDToken)
	}
	_ = s.putAuthMeta(id, authMeta{ExpiresAt: tok.ExpiresAt, ClientID: sess.clientID(), ClientSecret: sess.clientSecret(), Flow: sess.flow, Account: account})
	s.keysMu.Unlock()

	s.loginWorks(id)
	s.pushKeys(ctx, nil)
	if files != nil {
		s.pushLogin(ctx, a.Name)
		if id != "gh" {
			s.pushAuthEnv(ctx, a.Name)
		}
	}
	return api.AuthEntry{
		Name:      id,
		Adapter:   a.Name,
		Profile:   sess.profile,
		Kind:      "oauth",
		Health:    auth.EvaluateHealth("oauth", tok.ExpiresAt, false, now, authExpiringLead),
		Hosts:     a.EffectiveHosts(),
		ExpiresAt: tok.ExpiresAt,
		Updated:   now,
	}, nil
}

// --- Auth Status, Health & Usage ---

func (s *Server) authStatus(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	entries, err := s.collectAuthStatus()
	if err != nil {
		return nil, err
	}
	return api.AuthStatusResult{Entries: entries}, nil
}

// recordAccount is who a login with an auth record is for: an OAuth login's
// account as signed in, or for gh's API key the user its hosts.yml names.
// API keys and providers have none.
func (s *Server) recordAccount(r authRecord, credByPart map[string]api.Credentials) string {
	if r.ID == "gh" {
		if c, ok := credByPart["gh"]; ok {
			return s.filesAccount("gh", c.Files)
		}
	}
	if r.Kind != "oauth" {
		return ""
	}
	m, _ := s.authMeta(r.ID)
	return m.Account
}

// filesAccount is who a login kept as files is for: what its files say, or for
// a gh login from before hutchd recorded users, the user it looked up since.
func (s *Server) filesAccount(name string, files []guestproto.File) string {
	if account := loginAccount(files); account != "" {
		return account
	}
	if name == "gh" {
		s.backfillGHAccount()
	}
	m, _ := s.authMeta(name)
	return m.Account
}

func (s *Server) collectAuthStatus() ([]api.AuthEntry, error) {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	set, err := s.adapters()
	if err != nil {
		return nil, err
	}
	stored, err := s.credentials()
	if err != nil {
		return nil, err
	}
	recs, err := s.authRecords()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()

	s.mu.Lock()
	revoked := maps.Clone(s.revoked)
	s.mu.Unlock()

	recByID := map[string]authRecord{}
	for _, r := range recs {
		recByID[r.ID] = r
	}
	credByPart := map[string]api.Credentials{}
	for _, c := range stored {
		credByPart[c.Part] = c
	}

	entries := []api.AuthEntry{} // an empty list, not null, for API clients
	seen := map[string]bool{}

	for _, a := range set.Sorted() {
		seen[a.Name] = true
		if rec, ok := recByID[a.Name]; ok {
			exp := rec.ExpiresAt
			if exp.IsZero() {
				if m, _ := s.authMeta(a.Name); !m.ExpiresAt.IsZero() {
					exp = m.ExpiresAt
				}
			}
			entries = append(entries, api.AuthEntry{
				Name:      rec.ID,
				Adapter:   a.Name,
				Kind:      rec.Kind,
				Health:    auth.EvaluateHealth(rec.Kind, exp, revoked[a.Name], now, authExpiringLead),
				Protocol:  rec.Protocol,
				Env:       rec.Env,
				BaseURL:   rec.BaseURL,
				Hosts:     rec.Hosts,
				ExpiresAt: exp,
				Updated:   rec.Updated,
				Account:   s.recordAccount(rec, credByPart),
			})
			// A multi-provider agent can have a login beside its key, like
			// OpenCode's ChatGPT login and its Anthropic key: both show.
			if c, ok := credByPart[a.Name]; ok && rec.Kind != "oauth" && len(a.APIKeys) > 0 {
				secs, _ := s.loginSecrets(a.Name)
				exp := s.inferExpiry(a.Name, secs)
				entries = append(entries, api.AuthEntry{
					Name:      a.Name,
					Adapter:   a.Name,
					Kind:      "oauth",
					Health:    auth.EvaluateHealth("oauth", exp, revoked[a.Name], now, authExpiringLead),
					Hosts:     a.Hosts,
					ExpiresAt: exp,
					Updated:   c.Updated,
					Account:   s.filesAccount(a.Name, c.Files),
				})
			}
			continue
		}
		if c, ok := credByPart[a.Name]; ok {
			secs, _ := s.loginSecrets(a.Name)
			exp := s.inferExpiry(a.Name, secs)
			entries = append(entries, api.AuthEntry{
				Name:      a.Name,
				Adapter:   a.Name,
				Kind:      "oauth",
				Health:    auth.EvaluateHealth("oauth", exp, revoked[a.Name], now, authExpiringLead),
				Hosts:     a.Hosts, // where the proxy swaps the login in, not its keys' hosts
				ExpiresAt: exp,
				Updated:   c.Updated,
				Account:   s.filesAccount(a.Name, c.Files),
			})
			continue
		}
		entries = append(entries, api.AuthEntry{
			Name:    a.Name,
			Adapter: a.Name,
			Kind:    "oauth",
			Health:  auth.HealthMissing,
			Hosts:   a.EffectiveHosts(),
		})
	}

	// Named profiles & custom providers.
	for _, r := range recs {
		if seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		exp := r.ExpiresAt
		if exp.IsZero() {
			if m, _ := s.authMeta(r.ID); !m.ExpiresAt.IsZero() {
				exp = m.ExpiresAt
			}
		}
		entries = append(entries, api.AuthEntry{
			Name:      r.ID,
			Adapter:   r.Adapter,
			Profile:   r.Profile,
			Kind:      r.Kind,
			Health:    auth.EvaluateHealth(r.Kind, exp, revoked[r.ID], now, authExpiringLead),
			Protocol:  r.Protocol,
			Env:       r.Env,
			BaseURL:   r.BaseURL,
			Hosts:     r.Hosts,
			ExpiresAt: exp,
			Updated:   r.Updated,
			Account:   s.recordAccount(r, credByPart),
		})
	}

	// Synced remote gateway logins.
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

func (s *Server) inferExpiry(name string, secs []keys.Secret) time.Time {
	if m, err := s.authMeta(name); err == nil && !m.ExpiresAt.IsZero() {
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
	now := time.Now().UTC()
	for _, a := range set.Sorted() {
		if a.TokenURL == "" {
			continue
		}
		s.mu.Lock()
		isRevoked := s.revoked[a.Name]
		s.mu.Unlock()
		if isRevoked {
			continue
		}
		s.keysMu.Lock()
		secs, err := s.loginSecrets(a.Name)
		exp := s.inferExpiry(a.Name, secs)
		meta, _ := s.authMeta(a.Name)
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
		newExp, err := s.keyProxy.ProactiveRefresh(ctx, a.Name, clientID, clientSecret, nil)
		if err != nil {
			log.Printf("auth: proactive refresh %s: %v", a.Name, err)
			continue
		}
		if !newExp.IsZero() {
			s.keysMu.Lock()
			meta.ExpiresAt = newExp
			_ = s.putAuthMeta(a.Name, meta)
			s.keysMu.Unlock()
		}
	}
}
