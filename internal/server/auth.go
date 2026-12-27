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

// authRecord is a custom provider, or a key of an agent's provider as a model
// list names it (models.go).
type authRecord struct {
	ID       string    `json:"id"`   // "provider/<name>"
	Kind     string    `json:"kind"` // "provider", or "api_key" in a model list
	Adapter  string    `json:"adapter,omitempty"`
	Profile  string    `json:"profile"`
	Protocol string    `json:"protocol,omitempty"`
	Env      string    `json:"env,omitempty"`
	BaseURL  string    `json:"base_url,omitempty"`
	Header   string    `json:"header,omitempty"`
	Hosts    []string  `json:"hosts,omitempty"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
}

// grantLogin is the login a box is granted to get the record.
func (r authRecord) grantLogin() string { return profLogin(r.Profile, r.ID) }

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
	mcpRec     *mcpOAuthRecord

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

// minAPIKeyLen is the shortest key Hutch seals. Real provider and GitHub
// tokens are far longer, and a hint of the last four characters of anything
// shorter would give away too much of it.
const minAPIKeyLen = 12

func validateAPIKeyValue(k string) error {
	if len(k) < minAPIKeyLen {
		return fmt.Errorf("api_key is too short (minimum %d characters)", minAPIKeyLen)
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if c < 0x21 || c == 0x7f {
			return errors.New("api_key must not contain whitespace or control characters")
		}
	}
	return nil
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
	return out, json.Unmarshal(p.content, &out)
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

func httpProviderEnvPrefix(name string) string {
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(name))
}

// reservedBoxEnv is whether boxKeys or a built-in provider key already sets
// name in /etc/hutch/env, so an HTTP API mustn't.
func reservedBoxEnv(name string) bool {
	name = strings.ToUpper(name)
	if strings.HasPrefix(name, "HUTCH_") || slices.Contains([]string{"HTTPS_PROXY", "NO_PROXY", "NODE_EXTRA_CA_CERTS", "NODE_USE_ENV_PROXY", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE"}, name) {
		return true
	}
	for _, bp := range builtinProviderSpecs {
		if bp.KeyEnv == name {
			return true
		}
	}
	return false
}

// customProviderRecord checks the custom provider to seal and says how: every
// error it returns is the caller's to fix.
func customProviderRecord(p api.ProviderAddParams) (authRecord, error) {
	name := strings.TrimPrefix(strings.TrimSpace(p.Name), "provider/")
	if err := validateAPIKeyValue(strings.TrimSpace(p.APIKey)); err != nil {
		return authRecord{}, err
	}
	if !validAuthToken(name) {
		return authRecord{}, fmt.Errorf("invalid provider name %q", p.Name)
	}
	now := time.Now().UTC()
	rec := authRecord{
		ID:       "provider/" + name,
		Kind:     "provider",
		Protocol: strings.ToLower(strings.TrimSpace(p.Protocol)),
		BaseURL:  strings.TrimSpace(p.BaseURL),
		Header:   strings.TrimSpace(p.Header),
		Created:  now,
		Updated:  now,
	}
	if rec.BaseURL == "" {
		return authRecord{}, errors.New("a provider needs a base URL (https://...)")
	}
	host, err := hostTargetFromHTTPS(rec.BaseURL)
	if err != nil {
		return authRecord{}, err
	}
	rec.Hosts = []string{host}
	switch rec.Protocol {
	case "anthropic":
		if strings.TrimSpace(p.Env) != "" {
			return authRecord{}, errors.New("a variable name for the key applies only to protocol http")
		}
		rec.Env, rec.Header = "ANTHROPIC_API_KEY", cmp.Or(rec.Header, "X-Api-Key")
	case "openai":
		if strings.TrimSpace(p.Env) != "" {
			return authRecord{}, errors.New("a variable name for the key applies only to protocol http")
		}
		rec.Env = "OPENAI_API_KEY"
	case "http":
		prefix := httpProviderEnvPrefix(name)
		baseEnv := prefix + "_BASE_URL"
		if !agents.ValidEnvName(baseEnv) {
			return authRecord{}, fmt.Errorf("provider name %q does not form a valid env var name", name)
		}
		env := cmp.Or(strings.TrimSpace(p.Env), prefix+"_API_KEY")
		if !agents.ValidEnvName(env) {
			return authRecord{}, fmt.Errorf("invalid env name %q", env)
		}
		for _, n := range []string{env, baseEnv} {
			if reservedBoxEnv(n) {
				return authRecord{}, fmt.Errorf("%s is already set in boxes; choose another variable or provider name", n)
			}
		}
		if env == baseEnv {
			return authRecord{}, fmt.Errorf("%s is the provider's base URL variable: choose another for its key", env)
		}
		rec.Env = env
	default:
		return authRecord{}, fmt.Errorf("a provider's protocol is anthropic, openai or http, not %q", rec.Protocol)
	}
	return rec, nil
}

// httpProviderEnv returns KEY=VALUE lines (placeholders and base URLs) for the
// protocol "http" custom providers granted by creds. Caller holds keysMu.
func (s *Server) httpProviderEnv(creds []string) ([]string, error) {
	profile := keys.GrantProfile(creds)
	if profile == "" {
		return nil, nil
	}
	recs, err := s.authRecords(profile)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, r := range recs {
		if r.Kind != "provider" || r.Protocol != "http" || !keys.Granted(creds, r.grantLogin()) {
			continue
		}
		secs, err := s.authSecrets(profile, r.ID)
		if err != nil {
			return nil, err
		}
		if len(secs) == 0 || len(secs[0].Placeholders) == 0 {
			continue
		}
		name := strings.TrimPrefix(r.ID, "provider/")
		lines = append(lines, r.Env+"="+secs[0].Placeholders[0], httpProviderEnvPrefix(name)+"_BASE_URL="+r.BaseURL)
	}
	return lines, nil
}

// storeProvider seals the key for rec, a custom provider, in its profile, and
// pushes it to the proxies and boxes. Sealing again keeps the key's placeholders.
func (s *Server) storeProvider(ctx context.Context, rec authRecord, apiKey string) error {
	id := rec.ID
	s.keysMu.Lock()
	prof, err := s.resolveProfile(s.currentProfile(rec.Profile))
	if err != nil {
		s.keysMu.Unlock()
		return err
	}
	rec.Profile = prof
	if prev, _ := s.authRecord(prof, id); prev != nil && !prev.Created.IsZero() {
		rec.Created = prev.Created
	}
	oldSecrets, err := s.authSecrets(prof, id)
	if err != nil {
		s.keysMu.Unlock()
		return err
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
	updates[authRecordPart(prof, id)], _ = json.Marshal(rec)
	updates[authKeysPart(prof, id)], _ = json.Marshal([]keys.Secret{sec})
	err = s.store.putLayerParts(updates)
	s.keysMu.Unlock()
	if err != nil {
		return err
	}
	s.loginWorks(rec.grantLogin())
	s.pushKeys(ctx, nil)
	s.pushAuthEnv(ctx, rec.grantLogin())
	return nil
}

// removeProvider removes a custom provider and its key.
func (s *Server) removeProvider(ctx context.Context, prof, name string) error {
	id := "provider/" + name
	s.keysMu.Lock()
	err := s.store.deleteLayerParts([]string{authRecordPart(prof, id), authKeysPart(prof, id), providerSparePart(prof, name)})
	s.keysMu.Unlock()
	if err != nil {
		return err
	}
	s.loginWorks(profLogin(prof, id))
	s.pushKeys(ctx, nil)
	s.pushAuthEnv(ctx, profLogin(prof, id))
	return nil
}

// removeSignIn removes agent's sign-in to account, or the active one without an
// account; removing the active one makes another active.
func (s *Server) removeSignIn(ctx context.Context, prof, agent, account string) error {
	set := s.adapters()
	keeps := keepsSignIns(set[agent])
	if account != "" && !keeps {
		return rpc.Errorf(rpc.Invalid, "%s keeps one sign-in", agent)
	}
	s.keysMu.Lock()
	var err error
	done := false
	if keeps {
		done, err = s.rmSignIn(prof, agent, account)
	}
	if err == nil && !done {
		// It's the only sign-in.
		del := signInPartNames(prof, agent, primaryAccount)
		if cur, cerr := s.loadSignIn(prof, agent, primaryAccount); cerr == nil && cur != nil {
			del = append(del, signInModelsPart(prof, agent, cur.label))
		} else {
			del = append(del, signInModelsPart(prof, agent, ""))
		}
		err = s.moveSignIns(prof, nil, del)
	}
	s.keysMu.Unlock()
	if err != nil {
		return err
	}
	s.loginWorks(profLogin(prof, agent))
	s.pushKeys(ctx, nil)
	if !done || !liveSwitch(agent) {
		s.pushSelectedAuth(ctx, prof, agent)
	} else {
		s.pushLiveSwitch(ctx, prof, agent)
	}
	if done {
		s.recordProfileSignInModels(ctx, prof, agent)
	}
	return nil
}

// authLogins builds keys.Login entries for every profile's custom providers and
// built-in provider keys.
func (s *Server) authLogins() ([]keys.Login, error) {
	recs, err := s.allAuthRecords()
	if err != nil {
		return nil, err
	}
	var out []keys.Login
	for _, r := range recs {
		secs, err := s.authSecrets(r.Profile, r.ID)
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
		out = append(out, keys.Login{
			Name:    profLogin(r.Profile, r.ID),
			Adapter: r.grantLogin(),
			Hosts:   r.Hosts,
			Headers: headers,
			Secrets: secs,
		})
	}
	providers, err := s.providerLogins()
	return append(out, providers...), err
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
	set := s.adapters()
	prof := p.Profile
	if prof == "" && p.Box != "" {
		prof = s.boxProfile(p.Box)
	}
	var err error
	if prof, err = s.resolveProfile(prof); err != nil {
		return err
	}
	agent := p.Agent
	if e, err := s.lookupEnvironment(p.Environment); agent == "" && p.Environment != "" && err == nil {
		cfg, err := s.environmentSettings(e)
		if err != nil {
			return err
		}
		agent = cfg.String("default_agent")
	}
	agent = cmp.Or(agent, s.profileDefaultAgent(prof))
	a := set[agent]
	if a == nil {
		return rpc.Errorf(rpc.Invalid, "unknown agent %q", agent)
	}
	_, err = s.resolveProvider(prof, a, p.Provider, p.Model)
	return err
}

type providerLaunch struct {
	env, args             []string
	files                 []guestproto.File
	model                 string
	interactiveModelInEnv bool
	// claudeAgent: OpenCode on Claude Code's sign-in (see borrowedSignIn).
	claudeAgent bool
}

// threadProvider resolves where the thread sends its requests (see
// resolveProvider), grants the box that provider, and prepares the launch
// with the placeholder as its only provider credential.
func (s *Server) threadProvider(ctx context.Context, box, agentName, provider, model string, set agents.Set) (providerLaunch, error) {
	a := set[agentName]
	if a == nil {
		if provider == "" {
			return providerLaunch{model: model}, nil
		}
		return providerLaunch{}, rpc.Errorf(rpc.Invalid, "unknown agent %q", agentName)
	}
	creds, err := s.store.boxCredentials(box)
	if err != nil {
		return providerLaunch{}, err
	}
	prof := keys.GrantProfile(creds)
	if prof == "" {
		if provider == "" {
			return providerLaunch{model: model}, nil
		}
		if prof, err = s.resolveProfile(""); err != nil {
			return providerLaunch{}, err
		}
	} else if prof, err = s.resolveProfile(prof); err != nil {
		return providerLaunch{}, err
	}
	if name := strings.TrimPrefix(strings.TrimSpace(provider), "provider/"); name != "" &&
		!keys.Granted(creds, profLogin(prof, "provider/"+name)) && !keys.Granted(creds, providerGrant(prof, name)) {
		if err := s.allowGrant(ctx, prof); err != nil {
			return providerLaunch{}, err
		}
	}
	choice, err := s.resolveProvider(prof, a, provider, model)
	if err != nil {
		return providerLaunch{}, err
	}
	if choice.id == "" {
		return providerLaunch{model: model}, nil
	}
	if choice.custom {
		if !keys.Granted(creds, profLogin(prof, "provider/"+choice.id)) {
			if err := s.allowGrant(ctx, prof); err != nil {
				return providerLaunch{}, err
			}
		}
		if login := choice.rec.grantLogin(); !keys.Granted(creds, login) {
			if err := s.addGrant(ctx, box, login); err != nil {
				return providerLaunch{}, err
			}
			s.pushKeys(ctx, nil)
		}
	} else {
		if err := s.grantProvider(ctx, box, prof, choice.id, creds, set); err != nil {
			return providerLaunch{}, err
		}
	}
	if choice.native {
		if from := borrowedSignIn(a, choice.id); from != "" {
			borrows, err := s.usesBorrowedSignIn(prof, a, choice.id)
			if err != nil || !borrows {
				return nativeLaunch(a, choice, model)
			}
			if !keys.Granted(creds, profLogin(prof, from)) {
				return providerLaunch{}, rpc.Errorf(rpc.Invalid, "%s on the %s sign-in needs %s's login, which box %s isn't granted", agentName, choice.id, from, box)
			}
			model, err = claudeAgentModel(model)
			return providerLaunch{model: model, claudeAgent: true}, err
		}
		return nativeLaunch(a, choice, model)
	}
	rec, ph, name := choice.rec, choice.ph, choice.id
	model = strings.TrimSpace(strings.TrimPrefix(model, name+"/"))
	if model == "" && a.ProviderNeedsModel {
		return providerLaunch{}, rpc.Errorf(rpc.Invalid, "%s needs a model with an endpoint provider", agentName)
	}
	switch agentName {
	case "pi":
		return piProviderLaunch(name, model, rec, ph)
	case "opencode":
		return openCodeProviderLaunch(name, model, rec, ph), nil
	}
	launch := providerLaunch{model: model, args: a.ProviderFlags(rec.Protocol, name, rec.BaseURL)}
	if tmpl := a.ProviderEnv[rec.Protocol]; tmpl != "" {
		r := strings.NewReplacer("{base_url}", rec.BaseURL, "{key}", ph)
		for _, f := range strings.Fields(tmpl) {
			launch.env = append(launch.env, r.Replace(f))
		}
	} else if rec.Protocol == "anthropic" {
		launch.env = []string{"ANTHROPIC_BASE_URL=" + rec.BaseURL, "ANTHROPIC_API_KEY=" + ph, "ANTHROPIC_AUTH_TOKEN=" + ph}
	} else {
		launch.env = []string{"OPENAI_BASE_URL=" + rec.BaseURL, "OPENAI_API_KEY=" + ph}
	}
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

func (s *Server) githubOAuthStartRPC(ctx context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.AuthOAuthStartParams
	if err := rpc.Decode(raw, &p); err != nil {
		return nil, err
	}
	if p.Adapter != githubAdapter {
		return nil, rpc.Errorf(rpc.Invalid, "start agent sign-ins through their provider")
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
	set := s.adapters()
	a := set[p.Adapter]
	if p.Adapter == githubAdapter {
		if p.Profile != "" {
			return nil, res, oauthInputError{errors.New("GitHub isn't in credential profiles: sign in to it without one")}
		}
		a = agents.Builtin()[githubAdapter]
	}
	if a == nil {
		return nil, res, oauthInputError{fmt.Errorf("unknown adapter %q", p.Adapter)}
	}
	profile, err := s.resolveProfile(p.Profile)
	if err != nil {
		return nil, res, oauthInputError{err}
	}
	spec := a.OAuth
	if spec == nil || spec.Flow == "" {
		return nil, res, oauthInputError{fmt.Errorf("adapter %q does not support host-side OAuth: sign in from a box, or add an API key", p.Adapter)}
	}
	rawID := make([]byte, 16)
	rand.Read(rawID)
	sid := hex.EncodeToString(rawID)

	sess := &oauthSession{
		id:      sid,
		adapter: p.Adapter,
		profile: profile,
		flow:    spec.Flow,
	}
	res.SessionID = sid
	res.Flow = spec.Flow

	switch spec.Flow {
	case agents.OAuthDevice:
		cfg := auth.DeviceConfig{
			ClientID:        spec.ClientID,
			DeviceURL:       spec.DeviceURL,
			TokenURL:        spec.TokenURL,
			Scope:           spec.Scope,
			API:             spec.DeviceAPI,
			PollURL:         spec.PollURL,
			VerificationURI: spec.VerificationURI,
			RedirectURI:     spec.RedirectURI,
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
			ClientID:     spec.ClientID,
			ClientSecret: spec.ClientSecret,
			AuthURL:      spec.AuthURL,
			TokenURL:     spec.TokenURL,
			RedirectURI:  spec.RedirectURI,
			Scope:        spec.Scope,
			ExtraParams:  spec.Params,
			JSONBody:     spec.TokenBody == "json",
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
		return nil, res, oauthInputError{fmt.Errorf("unsupported oauth flow %q (want device or pkce)", spec.Flow)}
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
	set := s.adapters()
	a := set[sess.adapter]
	if a == nil {
		return api.AuthEntry{}, fmt.Errorf("unknown adapter %q", sess.adapter)
	}
	id := a.Name
	now := time.Now().UTC()

	// hutchd writes the login files the tool's own login would leave, so boxes
	// use them like a login the agent made itself.
	var files []guestproto.File
	var err error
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
	default:
		return api.AuthEntry{}, fmt.Errorf("hutchd can't write %s's login files", id)
	}

	s.keysMu.Lock()
	// The profile may have been renamed or deleted during the sign-in.
	prof, err := s.resolveProfile(s.currentProfile(sess.profile))
	if err != nil {
		s.keysMu.Unlock()
		return api.AuthEntry{}, err
	}
	selects := signInProvider(a) != ""
	_, active, err := s.heldCredentials(prof, a)
	if err != nil {
		s.keysMu.Unlock()
		return api.AuthEntry{}, err
	}
	// A first sign-in is the one in use.
	inUse := active == ""
	if !inUse {
		if inUse, err = s.signInInUse(prof, set, a); err != nil {
			s.keysMu.Unlock()
			return api.AuthEntry{}, err
		}
	}
	slot := primaryAccount
	account := loginAccount(files)
	if account == "" {
		account = jwtEmail(tok.IDToken)
	}
	meta := authMeta{ExpiresAt: tok.ExpiresAt, ClientID: sess.clientID(), ClientSecret: sess.clientSecret(), Flow: sess.flow, Account: account, Updated: now}
	current, err := s.loadSignIn(prof, id, primaryAccount)
	if err != nil {
		s.keysMu.Unlock()
		return api.AuthEntry{}, err
	}
	if keepsSignIns(a) && current != nil && current.label != "" && account != "" && current.label != account {
		slot = accountSlot(account)
		current, err = s.loadSignIn(prof, id, slot)
		if err != nil {
			s.keysMu.Unlock()
			return api.AuthEntry{}, err
		}
	}
	var previous []keys.Secret
	if current != nil {
		previous = current.secrets
	}
	secrets, err := sealLoginSecrets(a, files, previous)
	if err != nil {
		s.keysMu.Unlock()
		return api.AuthEntry{}, err
	}
	updates := map[string][]byte{}
	if selects && active == "" {
		sel, err := s.readSelection(prof, id)
		if err != nil {
			s.keysMu.Unlock()
			return api.AuthEntry{}, err
		}
		sel.Credential = agents.CredentialSignIn
		updates[selectionPart(prof, id)], _ = json.Marshal(sel)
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
	maps.Copy(updates, signInParts(prof, id, slot, in))
	if err := s.moveSignIns(prof, updates, nil); err != nil {
		s.keysMu.Unlock()
		return api.AuthEntry{}, err
	}
	s.keysMu.Unlock()

	if slot == primaryAccount {
		s.loginWorks(profLogin(prof, id))
	}
	s.pushKeys(ctx, nil)
	if selects && inUse {
		if slot == primaryAccount {
			s.pushSelectedAuth(ctx, prof, id)
		} else {
			s.pushLiveSwitch(ctx, prof, id)
		}
	} else if !selects {
		s.pushLogin(ctx, prof, a.Name)
		s.pushAuthEnv(ctx, profLogin(prof, a.Name))
	}
	if slot == primaryAccount {
		s.recordProfileSignInModels(ctx, prof, id)
	}
	return api.AuthEntry{
		Name:      id,
		Adapter:   a.Name,
		Profile:   prof,
		Kind:      "oauth",
		Active:    selects && inUse && slot == primaryAccount,
		Account:   account,
		Health:    auth.EvaluateHealth("oauth", tok.ExpiresAt, false, now, authExpiringLead),
		Hosts:     a.EffectiveHosts(),
		ExpiresAt: tok.ExpiresAt,
		Updated:   now,
	}, nil
}

// --- Auth Status, Health & Usage ---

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
	set := s.adapters()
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

	entries := []api.AuthEntry{} // an empty list, not null, for API clients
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

	for _, a := range set.Sorted() {
		inUse, err := s.signInInUse(prof, set, a)
		if err != nil {
			return nil, err
		}
		c, hasFiles := credByPart[a.Name]
		if !hasFiles {
			entries = append(entries, api.AuthEntry{
				Name:    a.Name,
				Adapter: a.Name,
				Profile: prof,
				Kind:    "oauth",
				Health:  auth.HealthMissing,
				Hosts:   a.EffectiveHosts(),
			})
			continue
		}
		entry := fileLogin(a, c)
		// An agent without a choice of credential uses its sign-in.
		entry.Active = inUse && signInProvider(a) != "" || signInProvider(a) == "" && keepsSignIns(a)
		entries = append(entries, entry)
		if keepsSignIns(a) {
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
	}

	// Custom providers.
	for _, r := range recs {
		entries = append(entries, api.AuthEntry{
			Name:     r.ID,
			Profile:  prof,
			Kind:     r.Kind,
			Health:   auth.EvaluateHealth(r.Kind, time.Time{}, false, now, authExpiringLead),
			Protocol: r.Protocol,
			Env:      r.Env,
			BaseURL:  r.BaseURL,
			Hosts:    r.Hosts,
			Updated:  r.Updated,
		})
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
	if err := s.saveMCPRefreshes(ctx); err != nil {
		log.Printf("auth: store refreshed MCP sign-ins: %v", err)
	}
	set := s.adapters()
	profiles, err := s.profileNames()
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for _, prof := range profiles {
		s.checkProactiveMCPRefreshes(ctx, prof, now)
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
			if inUse, err := s.signInInUse(prof, set, a); err != nil || !inUse {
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
