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
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// MCP server OAuth sign-ins live on hutchd, never in boxes:
//
//	profile/<p>/mcp-oauth/<name>/primary/{record,keys,meta}
//
// Their grant name is "mcp/<name>" (qualified as "<profile>:mcp/<name>").
const (
	mcpOAuthSubdir  = "mcp-oauth/"
	mcpGrantPrefix  = "mcp/"
	defaultMCPRedir = "http://127.0.0.1:49152/callback"
)

type mcpOAuthRecord struct {
	Name          string    `json:"name"`
	Profile       string    `json:"profile"`
	EndpointURL   string    `json:"endpoint_url"`
	ResourceURL   string    `json:"resource_url"`
	Target        string    `json:"target"` // exact host[:port][/path]
	AuthServer    string    `json:"auth_server"`
	TokenURL      string    `json:"token_url"`
	RevocationURL string    `json:"revocation_url,omitempty"`
	ClientID      string    `json:"client_id"`
	ClientSecret  string    `json:"client_secret,omitempty"`
	AuthMethod    string    `json:"auth_method,omitempty"`
	Scope         string    `json:"scope,omitempty"`
	Created       time.Time `json:"created"`
	Updated       time.Time `json:"updated"`
}

func (r mcpOAuthRecord) grantLogin() string { return profLogin(r.Profile, mcpGrantPrefix+r.Name) }

func mcpOAuthPrefix(profile, name string) string {
	return profileParts(profile) + mcpOAuthSubdir + name + "/" + primaryAccount + "/"
}

func mcpOAuthRecordPart(profile, name string) string { return mcpOAuthPrefix(profile, name) + "record" }
func mcpOAuthKeysPart(profile, name string) string   { return mcpOAuthPrefix(profile, name) + "keys" }
func mcpOAuthMetaPart(profile, name string) string   { return mcpOAuthPrefix(profile, name) + "meta" }

func mcpOAuthTarget(resourceURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(resourceURL))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", fmt.Errorf("resource URL %q must be an https:// URL", resourceURL)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if p := u.Port(); p != "" && p != "443" {
		host += ":" + p
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return host + path, nil
}

func defaultMCPServerName(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	var b strings.Builder
	for i := 0; i < len(host); i++ {
		c := host[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-_.")
	if len(name) > 64 {
		name = name[:64]
	}
	return name
}

func isMCPGrantLogin(login string) bool {
	_, name := splitProfLogin(login)
	return strings.HasPrefix(name, mcpGrantPrefix) && len(name) > len(mcpGrantPrefix) && !strings.Contains(name[len(mcpGrantPrefix):], "/")
}

func (s *Server) mcpOAuthRecords(profile string) ([]mcpOAuthRecord, error) {
	out, err := listLayerJSON(s, profileParts(profile)+mcpOAuthSubdir, "/"+primaryAccount+"/record", func(r *mcpOAuthRecord) {
		r.Profile = profile
	})
	slices.SortFunc(out, func(a, b mcpOAuthRecord) int { return strings.Compare(a.Name, b.Name) })
	return out, err
}

func (s *Server) mcpOAuthRecord(profile, name string) (*mcpOAuthRecord, error) {
	var r mcpOAuthRecord
	ok, err := s.readLayerJSON(mcpOAuthRecordPart(profile, name), &r)
	if err != nil || !ok {
		return nil, err
	}
	r.Profile = profile
	return &r, nil
}

func (s *Server) mcpOAuthSecrets(profile, name string) ([]keys.Secret, error) {
	var out []keys.Secret
	_, err := s.readLayerJSON(mcpOAuthKeysPart(profile, name), &out)
	return out, err
}

func (s *Server) mcpOAuthMeta(profile, name string) (authMeta, error) {
	var m authMeta
	_, err := s.readLayerJSON(mcpOAuthMetaPart(profile, name), &m)
	return m, err
}

func (s *Server) mcpOAuthView(r mcpOAuthRecord, exp, updated time.Time, revoked bool, now time.Time) api.MCPOAuthSignIn {
	return api.MCPOAuthSignIn{
		Name:        r.Name,
		Profile:     r.Profile,
		EndpointURL: r.EndpointURL,
		ResourceURL: r.ResourceURL,
		Hosts:       []string{r.Target},
		Health:      auth.EvaluateHealth("oauth", exp, revoked, now, s.mcpOAuthRefreshLead(exp, updated)),
		ExpiresAt:   exp,
		Updated:     updated,
		Scope:       r.Scope,
	}
}

func (s *Server) mcpOAuthRefreshLead(exp, updated time.Time) time.Duration {
	if !exp.IsZero() && !updated.IsZero() && exp.After(updated) {
		if half := exp.Sub(updated) / 2; half < proactiveRefreshLead {
			return half
		}
	}
	return proactiveRefreshLead
}

func (s *Server) mcpOAuthSignIns(profile string) ([]api.MCPOAuthSignIn, error) {
	prof, err := s.resolveProfile(profile)
	if err != nil {
		return nil, err
	}
	s.keysMu.Lock()
	recs, err := s.mcpOAuthRecords(prof)
	if err != nil {
		s.keysMu.Unlock()
		return nil, err
	}
	now := time.Now().UTC()
	s.mu.Lock()
	revoked := maps.Clone(s.revoked)
	s.mu.Unlock()
	out := make([]api.MCPOAuthSignIn, 0, len(recs))
	for _, r := range recs {
		meta, _ := s.mcpOAuthMeta(prof, r.Name)
		out = append(out, s.mcpOAuthView(r, meta.ExpiresAt, meta.Updated, revoked[r.grantLogin()], now))
	}
	s.keysMu.Unlock()
	return out, nil
}

// mcpOAuthLogins builds keys.Login entries for every non-revoked MCP OAuth
// sign-in across all profiles. Caller holds keysMu.
func (s *Server) mcpOAuthLogins() ([]keys.Login, error) {
	names, err := s.profileNames()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	revoked := maps.Clone(s.revoked)
	s.mu.Unlock()
	var out []keys.Login
	for _, prof := range names {
		recs, err := s.mcpOAuthRecords(prof)
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if revoked[r.grantLogin()] {
				continue
			}
			secs, err := s.mcpOAuthSecrets(prof, r.Name)
			if err != nil {
				return nil, err
			}
			// Only the access token: hutchd refreshes, never the proxy.
			secs = slices.DeleteFunc(secs, func(sec keys.Secret) bool { return sec.Key != keys.Norm("access_token") })
			if len(secs) == 0 {
				continue
			}
			out = append(out, keys.Login{
				Name:      r.grantLogin(),
				Adapter:   r.grantLogin(),
				Hosts:     []string{r.Target},
				Secrets:   secs,
				ExactHost: true,
				Inject:    true,
			})
		}
	}
	return out, nil
}

func (s *Server) startMCPOAuth(ctx context.Context, p api.MCPOAuthStartParams) (api.MCPOAuthStartResult, error) {
	var res api.MCPOAuthStartResult
	prof, err := s.resolveProfile(p.Profile)
	if err != nil {
		return res, oauthInputError{err}
	}
	endpoint := strings.TrimSpace(p.URL)
	if endpoint == "" {
		return res, oauthInputError{errors.New("url is required")}
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = defaultMCPServerName(endpoint)
	}
	if !validAuthToken(name) {
		return res, oauthInputError{fmt.Errorf("invalid MCP server name %q: use lower-case letters, digits, '-', '_' or '.'", name)}
	}
	redirectURI := strings.TrimSpace(p.RedirectURI)
	if redirectURI == "" {
		redirectURI = defaultMCPRedir
	}
	prm, asm, err := auth.DiscoverMCPMetadata(ctx, s.authHTTPClient, endpoint)
	if err != nil {
		return res, err
	}
	target, err := mcpOAuthTarget(prm.Resource)
	if err != nil {
		return res, oauthInputError{err}
	}
	clientID := strings.TrimSpace(p.ClientID)
	clientSecret := strings.TrimSpace(p.ClientSecret)
	authMethod := "none"
	if clientID == "" {
		reg, err := auth.RegisterOAuthClient(ctx, s.authHTTPClient, asm.RegistrationEndpoint, redirectURI)
		// Some servers allow only loopback redirects: fall back to one, and the
		// console finishes by paste-back since the redirect differs from its own.
		if errors.Is(err, auth.ErrInvalidRedirectURI) && redirectURI != defaultMCPRedir {
			redirectURI = defaultMCPRedir
			reg, err = auth.RegisterOAuthClient(ctx, s.authHTTPClient, asm.RegistrationEndpoint, redirectURI)
		}
		if err != nil {
			return res, err
		}
		clientID, clientSecret, authMethod = reg.ClientID, reg.ClientSecret, reg.AuthMethod
	} else if clientSecret != "" {
		authMethod = "client_secret_post"
		if slices.Contains(asm.TokenEndpointAuthMethods, "client_secret_basic") && !slices.Contains(asm.TokenEndpointAuthMethods, "client_secret_post") {
			authMethod = "client_secret_basic"
		}
	}
	scope := strings.TrimSpace(p.Scope)
	if scope == "" && len(prm.ScopesSupported) > 0 {
		scope = strings.Join(prm.ScopesSupported, " ")
	}
	// Servers often leave offline_access out of the resource's scopes, and
	// without it there's no refresh token: the sign-in would end within the hour.
	if slices.Contains(asm.ScopesSupported, "offline_access") && !slices.Contains(strings.Fields(scope), "offline_access") {
		scope = strings.TrimSpace(scope + " offline_access")
	}
	cfg := auth.PKCEConfig{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		AuthMethod:   authMethod,
		AuthURL:      asm.AuthorizationEndpoint,
		TokenURL:     asm.TokenEndpoint,
		RedirectURI:  redirectURI,
		Scope:        scope,
		Resource:     prm.Resource,
		HTTPClient:   s.authHTTPClient,
	}
	ps, err := auth.StartPKCE(cfg)
	if err != nil {
		return res, oauthInputError{err}
	}
	rawID := make([]byte, 16)
	_, _ = rand.Read(rawID)
	sid := hex.EncodeToString(rawID)
	rec := mcpOAuthRecord{
		Name:          name,
		Profile:       prof,
		EndpointURL:   endpoint,
		ResourceURL:   prm.Resource,
		Target:        target,
		AuthServer:    prm.AuthorizationServers[0],
		TokenURL:      asm.TokenEndpoint,
		RevocationURL: asm.RevocationEndpoint,
		ClientID:      clientID,
		ClientSecret:  clientSecret,
		AuthMethod:    authMethod,
		Scope:         scope,
	}
	sess := &oauthSession{
		id:        sid,
		adapter:   mcpGrantPrefix + name,
		profile:   prof,
		flow:      agents.OAuthPKCE,
		pkceCfg:   cfg,
		pkceSess:  ps,
		expiresAt: ps.ExpiresAt,
		mcpRec:    &rec,
	}
	if err := s.addOAuthSession(sess); err != nil {
		return res, err
	}
	return api.MCPOAuthStartResult{
		SessionID:    sid,
		Name:         name,
		Profile:      prof,
		ResourceURL:  prm.Resource,
		AuthorizeURL: ps.AuthorizeURL,
		RedirectURI:  redirectURI,
		ExpiresAt:    ps.ExpiresAt,
	}, nil
}

func (s *Server) storeMCPOAuthToken(ctx context.Context, sess *oauthSession, tok *auth.Token) (api.MCPOAuthSignIn, error) {
	now := time.Now().UTC()
	rec := *sess.mcpRec
	s.keysMu.Lock()
	prof, err := s.resolveProfile(s.currentProfile(sess.profile))
	if err != nil {
		s.keysMu.Unlock()
		return api.MCPOAuthSignIn{}, err
	}
	rec.Profile = prof
	if prev, _ := s.mcpOAuthRecord(prof, rec.Name); prev != nil && !prev.Created.IsZero() {
		rec.Created = prev.Created
	} else {
		rec.Created = now
	}
	rec.Updated = now
	if tok.Scope != "" {
		rec.Scope = tok.Scope
	}
	secs := []keys.Secret{{Key: keys.Norm("access_token"), Real: tok.AccessToken}}
	if tok.RefreshToken != "" {
		secs = append(secs, keys.Secret{Key: keys.Norm("refresh_token"), Real: tok.RefreshToken})
	}
	meta := authMeta{ExpiresAt: tok.ExpiresAt, Updated: now}
	recData, _ := json.Marshal(rec)
	secData, _ := json.Marshal(secs)
	metaData, _ := json.Marshal(meta)
	err = s.store.putLayerParts(map[string][]byte{
		mcpOAuthRecordPart(prof, rec.Name): recData,
		mcpOAuthKeysPart(prof, rec.Name):   secData,
		mcpOAuthMetaPart(prof, rec.Name):   metaData,
	})
	if err == nil {
		delete(s.mcpUnsaved, rec.grantKey(secs))
	}
	s.keysMu.Unlock()
	if err != nil {
		return api.MCPOAuthSignIn{}, err
	}
	s.loginWorks(rec.grantLogin())
	// A sign-in alone gives agents nothing to call: list the server for every
	// agent unless it's already shared. mcpSharedPut pushes the keys too.
	s.keysMu.Lock()
	shared, err := s.sharedMCPRecord(prof, rec.Name)
	s.keysMu.Unlock()
	if err == nil && shared == nil {
		_, err = s.mcpSharedPut(ctx, api.MCPPutParams{Profile: prof, Name: rec.Name, URL: rec.EndpointURL})
	}
	if err != nil {
		log.Printf("mcp oauth: share %s: %v", rec.Name, err)
	}
	s.pushKeys(ctx, nil)
	return s.mcpOAuthView(rec, tok.ExpiresAt, now, false, now), nil
}

func (s *Server) logoutMCPOAuth(ctx context.Context, profile, name string) error {
	prof, err := s.resolveProfile(profile)
	if err != nil {
		return err
	}
	name = strings.TrimPrefix(strings.TrimSpace(name), mcpGrantPrefix)
	s.keysMu.Lock()
	rec, err := s.mcpOAuthRecord(prof, name)
	if err != nil {
		s.keysMu.Unlock()
		return err
	}
	if rec == nil {
		s.keysMu.Unlock()
		return rpc.Errorf(rpc.NotFound, "no MCP sign-in %q in profile %s", name, prof)
	}
	secs, _ := s.mcpOAuthSecrets(prof, name)
	key := rec.grantKey(secs)
	if r := s.mcpUnsaved[key]; r != nil {
		secs = append(secs, r.secrets...)
	}
	err = s.store.deleteLayerParts([]string{
		mcpOAuthRecordPart(prof, name),
		mcpOAuthKeysPart(prof, name),
		mcpOAuthMetaPart(prof, name),
	})
	if err == nil {
		delete(s.mcpUnsaved, key)
	}
	s.keysMu.Unlock()
	if err != nil {
		return err
	}
	s.revokeMCPTokens(ctx, *rec, secs)
	s.loginWorks(rec.grantLogin())
	s.pushKeys(ctx, nil)
	return nil
}

// revokeMCPTokens ends tokens at the authorization server, as best it can.
func (s *Server) revokeMCPTokens(ctx context.Context, rec mcpOAuthRecord, secs []keys.Secret) {
	if rec.RevocationURL == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for _, sec := range secs {
		hint := "access_token"
		if sec.Key == keys.Norm("refresh_token") {
			hint = "refresh_token"
		}
		if err := auth.RevokeOAuthToken(ctx, s.authHTTPClient, rec.RevocationURL, sec.Real, hint, rec.ClientID, rec.ClientSecret, rec.AuthMethod); err != nil {
			log.Printf("mcp oauth: revoke %s (%s): %v", rec.Name, hint, err)
		}
	}
}

// grantKey tells a sign-in by the refresh token it holds and who that is for. Its
// name changes with its profile's, and may pass to another.
func (r mcpOAuthRecord) grantKey(secs []keys.Secret) string {
	return strings.Join([]string{secretReal(secs, "refresh_token"), r.TokenURL, r.ClientID, r.ResourceURL}, "\n")
}

// mcpRefresh is a refreshed MCP sign-in.
type mcpRefresh struct {
	rec         mcpOAuthRecord
	secrets     []keys.Secret
	access      string
	expires, at time.Time
}

// expired is true of one without an expiry: it's asked for again because it was
// refused.
func (r *mcpRefresh) expired() bool { return !time.Now().Before(r.expires) }

// refreshMCPOAuth refreshes an MCP OAuth sign-in on the lead.
func (s *Server) refreshMCPOAuth(ctx context.Context, login string) (string, error) {
	done, err := s.keyProxy.Refreshing()
	if err != nil {
		return "", err
	}
	defer done()
	cfg, err := s.settings()
	if err != nil {
		return "", err
	}
	rec, secs, err := s.mcpSignIn(login)
	if err != nil {
		return "", err
	}
	send := secretReal(secs, "refresh_token")
	if send == "" {
		return "", fmt.Errorf("MCP sign-in %q has no refresh token", login)
	}
	key := rec.grantKey(secs)
	unlock, err := s.mcpRefreshLocks.lockContext(ctx, key)
	if err != nil {
		return "", err
	}
	defer unlock()
	s.keysMu.Lock()
	held, err := s.mcpHolding(key)
	r := s.mcpUnsaved[key]
	s.keysMu.Unlock()
	if err != nil {
		return "", err
	}
	if len(held) == 0 {
		// Refreshed, or signed in again, while this waited.
		_, secs, err := s.mcpSignIn(login)
		return secretReal(secs, "access_token"), err
	}
	if r == nil || r.expired() {
		if r != nil {
			send = secretReal(r.secrets, "refresh_token")
		}
		// The provider ends the old token whether or not the caller waits.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.Duration("keys.refresh_timeout"))
		tok, err := auth.RefreshMCPToken(rctx, s.authHTTPClient, rec.TokenURL, send, rec.ClientID, rec.ClientSecret, rec.AuthMethod, rec.ResourceURL)
		cancel()
		if err != nil {
			if errors.Is(err, auth.ErrInvalidGrant) {
				s.mcpRefused(ctx, key)
			}
			return "", err
		}
		r = &mcpRefresh{rec: rec, access: tok.AccessToken, expires: tok.ExpiresAt, at: time.Now().UTC(), secrets: []keys.Secret{
			{Key: keys.Norm("access_token"), Real: tok.AccessToken},
			{Key: keys.Norm("refresh_token"), Real: cmp.Or(tok.RefreshToken, send)}}}
	}
	if err := s.saveMCPRefresh(ctx, key, r); err != nil {
		log.Printf("mcp oauth: store %s's refresh: %v", rec.Name, err)
	}
	return r.access, nil
}

// mcpSignIn is the MCP sign-in that login names now, and its secrets.
func (s *Server) mcpSignIn(login string) (mcpOAuthRecord, []keys.Secret, error) {
	prof, name := splitProfLogin(login)
	name = strings.TrimPrefix(name, mcpGrantPrefix)
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	prof, err := s.resolveProfile(s.currentProfile(prof))
	if err != nil {
		return mcpOAuthRecord{}, nil, err
	}
	rec, err := s.mcpOAuthRecord(prof, name)
	if err != nil || rec == nil {
		return mcpOAuthRecord{}, nil, cmp.Or(err, fmt.Errorf("MCP sign-in %q not found", name))
	}
	secs, err := s.mcpOAuthSecrets(prof, name)
	return *rec, secs, err
}

// mcpHolding are the sign-ins stored with grant key. Called with keysMu.
func (s *Server) mcpHolding(key string) (held []mcpOAuthRecord, err error) {
	return s.mcpSignInsWhere(func(rec mcpOAuthRecord, secs []keys.Secret) bool { return rec.grantKey(secs) == key })
}

func (s *Server) mcpSignInsWhere(match func(mcpOAuthRecord, []keys.Secret) bool) (out []mcpOAuthRecord, err error) {
	profs, err := s.profileNames()
	if err != nil {
		return nil, err
	}
	for _, prof := range profs {
		recs, err := s.mcpOAuthRecords(prof)
		if err != nil {
			return nil, err
		}
		for _, rec := range recs {
			secs, err := s.mcpOAuthSecrets(prof, rec.Name)
			if err != nil {
				return nil, err
			}
			if match(rec, secs) {
				out = append(out, rec)
			}
		}
	}
	return out, nil
}

// saveMCPRefresh stores r in the sign-ins that hold key, if any still does. It
// keeps one it can't store for the next try: the provider has ended the token in
// key. Called with key's lock.
func (s *Server) saveMCPRefresh(ctx context.Context, key string, r *mcpRefresh) error {
	s.keysMu.Lock()
	held, err := s.mcpHolding(key)
	parts := map[string][]byte{}
	for _, rec := range held {
		meta, _ := s.mcpOAuthMeta(rec.Profile, rec.Name)
		meta.ExpiresAt, meta.Updated = r.expires, r.at
		parts[mcpOAuthKeysPart(rec.Profile, rec.Name)], _ = json.Marshal(r.secrets)
		parts[mcpOAuthMetaPart(rec.Profile, rec.Name)], _ = json.Marshal(meta)
	}
	if err == nil && len(held) > 0 {
		err = s.store.putLayerParts(parts)
	}
	if err != nil {
		if s.mcpUnsaved == nil {
			s.mcpUnsaved = map[string]*mcpRefresh{}
		}
		s.mcpUnsaved[key] = r
		s.keysMu.Unlock()
		return err
	}
	delete(s.mcpUnsaved, key)
	for _, rec := range held {
		s.loginWorks(rec.grantLogin())
	}
	// To revoke a token may end its client's other sign-ins too.
	client, err := s.mcpSignInsWhere(func(rec mcpOAuthRecord, _ []keys.Secret) bool {
		return rec.TokenURL == r.rec.TokenURL && rec.ClientID == r.rec.ClientID
	})
	s.keysMu.Unlock()
	if len(held) > 0 {
		s.pushKeys(context.WithoutCancel(ctx), nil)
	} else if err == nil && len(client) == 0 {
		s.revokeMCPTokens(ctx, r.rec, r.secrets)
	}
	return nil
}

// mcpRefused marks the sign-ins that hold key, if any still does, as ended by
// their provider, and takes them from the boxes.
func (s *Server) mcpRefused(ctx context.Context, key string) {
	s.keysMu.Lock()
	held, _ := s.mcpHolding(key)
	for _, rec := range held {
		s.loginRevoked(rec.grantLogin())
	}
	delete(s.mcpUnsaved, key)
	s.keysMu.Unlock()
	s.pushKeys(context.WithoutCancel(ctx), nil)
}

// saveMCPRefreshes stores the refreshes that couldn't be before.
func (s *Server) saveMCPRefreshes(ctx context.Context) error {
	s.keysMu.Lock()
	waiting := slices.Collect(maps.Keys(s.mcpUnsaved))
	s.keysMu.Unlock()
	errs := make([]error, len(waiting))
	var wg sync.WaitGroup
	for i, key := range waiting {
		wg.Go(func() {
			unlock, err := s.mcpRefreshLocks.lockContext(ctx, key)
			if err != nil {
				errs[i] = err
				return
			}
			defer unlock()
			s.keysMu.Lock()
			r := s.mcpUnsaved[key]
			s.keysMu.Unlock()
			if r != nil {
				errs[i] = s.saveMCPRefresh(ctx, key, r)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func secretReal(secs []keys.Secret, key string) string {
	for _, sec := range secs {
		if sec.Key == keys.Norm(key) {
			return sec.Real
		}
	}
	return ""
}

func (s *Server) checkProactiveMCPRefreshes(ctx context.Context, prof string, now time.Time) {
	s.keysMu.Lock()
	recs, err := s.mcpOAuthRecords(prof)
	s.keysMu.Unlock()
	if err != nil {
		return
	}
	for _, r := range recs {
		login := r.grantLogin()
		s.mu.Lock()
		revoked := s.revoked[login]
		s.mu.Unlock()
		if revoked {
			continue
		}
		s.keysMu.Lock()
		meta, _ := s.mcpOAuthMeta(prof, r.Name)
		s.keysMu.Unlock()
		if meta.ExpiresAt.IsZero() {
			continue
		}
		lead := s.mcpOAuthRefreshLead(meta.ExpiresAt, meta.Updated)
		if meta.ExpiresAt.Sub(now) > lead {
			continue
		}
		if _, err := s.refreshMCPOAuth(ctx, login); err != nil {
			log.Printf("auth: proactive MCP refresh %s: %v", login, err)
		}
	}
}

// RPC handlers.
func (s *Server) mcpOAuthListRPC(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	p, err := decodeOptional[api.MCPOAuthListParams](raw)
	if err != nil {
		return nil, err
	}
	prof, err := s.resolveProfile(p.Profile)
	if err != nil {
		return nil, err
	}
	signIns, err := s.mcpOAuthSignIns(prof)
	if err != nil {
		return nil, err
	}
	return api.MCPOAuthListResult{Profile: prof, SignIns: signIns}, nil
}

func (s *Server) mcpOAuthStartRPC(ctx context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	p, err := decodeOptional[api.MCPOAuthStartParams](raw)
	if err != nil {
		return nil, err
	}
	return s.startMCPOAuth(ctx, p)
}

func (s *Server) mcpOAuthCompleteRPC(ctx context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	p, err := decodeOptional[api.AuthOAuthCompleteParams](raw)
	if err != nil {
		return nil, err
	}
	var out api.MCPOAuthSignIn
	if err := s.completeMCPOAuthByID(ctx, p.SessionID, p.CallbackURL, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) completeMCPOAuthByID(ctx context.Context, sessionID, callbackURL string, out *api.MCPOAuthSignIn) error {
	s.mu.Lock()
	sess := s.oauthSessions[sessionID]
	if sess != nil && sess.mcpRec != nil {
		delete(s.oauthSessions, sessionID)
	} else {
		sess = nil
	}
	s.mu.Unlock()
	if sess == nil {
		return errors.New("MCP OAuth session not found or already completed")
	}
	code, err := auth.ParseCallbackURL(callbackURL, sess.pkceSess.State)
	if err != nil {
		return err
	}
	tok, err := auth.ExchangePKCE(ctx, sess.pkceCfg, sess.pkceSess, code)
	if err != nil {
		return err
	}
	res, err := s.storeMCPOAuthToken(ctx, sess, tok)
	if err != nil {
		return err
	}
	*out = res
	return nil
}

func (s *Server) mcpOAuthLogoutRPC(ctx context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	p, err := decodeOptional[api.MCPOAuthLogoutParams](raw)
	if err != nil {
		return nil, err
	}
	return nil, s.logoutMCPOAuth(ctx, p.Profile, p.Name)
}
