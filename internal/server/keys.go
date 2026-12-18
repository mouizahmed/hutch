package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// The keys proxy's state lives in the user layer, sealed: the machine's CA, and
// per login its secrets with their placeholders ([keys]).
const keysPrefix = "keyproxy/"

func (s *Server) identitySeed() []byte {
	seed := s.master.Derive("box-identity")
	return seed[:]
}

func (s *Server) keysIdentity(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	return keys.IdentityPublic(s.identitySeed())
}

type caPart struct {
	Cert []byte `json:"cert"`
	Key  []byte `json:"key"`
}

// keyCA returns the machine's CA, made on first use.
func (s *Server) keyCA() (cert, key []byte, err error) {
	p, err := s.store.layerPart(keysPrefix + "ca")
	if err != nil {
		return nil, nil, err
	}
	var c caPart
	if len(p.content) > 0 {
		if err := json.Unmarshal(p.content, &c); err != nil {
			return nil, nil, err
		}
		return c.Cert, c.Key, nil
	}
	if c.Cert, c.Key, err = keys.NewCA(); err != nil {
		return nil, nil, err
	}
	data, _ := json.Marshal(c)
	if _, conflict, err := s.store.putLayerPart(keysPrefix+"ca", 0, data); err != nil {
		return nil, nil, err
	} else if conflict {
		return s.keyCA()
	}
	return c.Cert, c.Key, nil
}

func (s *Server) loginSecrets(profile, adapter string) ([]keys.Secret, error) {
	in, err := s.loadSignIn(profile, adapter, primaryAccount)
	if err != nil {
		return nil, err
	}
	if in != nil {
		return in.secrets, nil
	}
	// Captured secrets can be written before the associated login files.
	p, err := s.store.layerPart(loginKeysPart(profile, adapter))
	if err != nil || p.version == 0 {
		return nil, err
	}
	var out []keys.Secret
	return out, json.Unmarshal(p.content, &out)
}

func (s *Server) putLoginSecrets(profile, adapter string, secrets []keys.Secret) error {
	data, _ := json.Marshal(secrets)
	_, _, err := s.store.putLayerPart(loginKeysPart(profile, adapter), -1, data)
	return err
}

// Scope even older captures to the adapter's current declarations. In
// particular, Claude shares a credentials file between its login and MCP OAuth;
// only the managed login belongs in other boxes. Merge preserves their own MCPs.
func loginFiles(a *agents.Adapter, files []guestproto.File) ([]guestproto.File, error) {
	var out []guestproto.File
	for _, src := range a.Credentials {
		for _, f := range files {
			if f.Path != src.File {
				continue
			}
			if len(src.Keys) > 0 {
				data, err := agents.JSONKeys(f.Data, src.Keys)
				if err != nil {
					return nil, fmt.Errorf("%s's stored login has invalid JSON in %s", a.Name, f.Path)
				}
				if data == nil {
					continue
				}
				f.Data, f.Merge = data, true
			}
			out = append(out, f)
		}
	}
	return out, nil
}

func loginValues(a *agents.Adapter, files []guestproto.File) (map[string]string, error) {
	files, err := loginFiles(a, files)
	if err != nil {
		return nil, err
	}
	found := map[string]string{}
	for _, src := range a.Credentials {
		for _, f := range files {
			if f.Path == src.File && len(src.Secrets) > 0 {
				maps.Copy(found, keys.Find(f.Path, f.Data, src.Secrets))
			}
		}
	}
	return found, nil
}

// syncSecrets finds a login's secrets in its captured files. A secret that
// changed (a new login) keeps its placeholders, so the copies boxes have stay
// valid; a JWT gets a new first one, carrying its new claims.
func (s *Server) syncSecrets(profile string, a *agents.Adapter, files []guestproto.File) error {
	s.loginWorks(profLogin(profile, a.Name))
	secrets, err := s.secretsForLogin(profile, a, files)
	if err != nil {
		return err
	}
	return s.putLoginSecrets(profile, a.Name, secrets)
}

func (s *Server) secretsForLogin(profile string, a *agents.Adapter, files []guestproto.File) ([]keys.Secret, error) {
	old, err := s.loginSecrets(profile, a.Name)
	if err != nil {
		return nil, err
	}
	return sealLoginSecrets(a, files, old)
}

func sealLoginSecrets(a *agents.Adapter, files []guestproto.File, old []keys.Secret) ([]keys.Secret, error) {
	found, err := loginValues(a, files)
	if err != nil {
		return nil, err
	}
	reals := slices.SortedFunc(maps.Keys(found), func(x, y string) int { return cmp.Or(cmp.Compare(found[x], found[y]), cmp.Compare(x, y)) })
	taken := map[int]bool{}
	var out []keys.Secret
	for _, real := range reals {
		sec := keys.Secret{Key: found[real], Real: real}
		norm := func(key string) string {
			if isChatGPT(a) {
				return chatGPTTokenKey(key)
			}
			return key
		}
		i := slices.IndexFunc(old, func(o keys.Secret) bool { return o.Real == real })
		if i < 0 {
			i = slices.IndexFunc(old, func(o keys.Secret) bool { return norm(o.Key) == norm(sec.Key) && o.Real != real })
		}
		changed := false
		if i >= 0 && !taken[i] {
			taken[i] = true
			sec.Placeholders, changed = old[i].Placeholders, old[i].Real != real
		}
		if len(sec.Placeholders) == 0 || changed && keys.IsJWT(real) {
			sec.Placeholders = append([]string{keys.Placeholder(real)}, sec.Placeholders...)
		}
		out = append(out, sec)
	}
	return out, nil
}

// placeholdered is a login's files as boxes get them: each secret replaced by its
// newest placeholder.
func placeholdered(files []guestproto.File, secrets []keys.Secret) ([]guestproto.File, error) {
	swaps := map[string]string{}
	for _, sec := range secrets {
		swaps[sec.Real] = sec.Placeholders[0]
	}
	return placeholderedBy(files, swaps)
}

// placeholderedBy is files with each real value in swaps replaced by its placeholder.
func placeholderedBy(files []guestproto.File, swaps map[string]string) ([]guestproto.File, error) {
	out := make([]guestproto.File, len(files))
	for i, f := range files {
		var err error
		f.Data, err = keys.ReplaceFile(f.Path, f.Data, swaps)
		if err != nil {
			return nil, fmt.Errorf("invalid credential format in %s", f.Path)
		}
		out[i] = f
	}
	return out, nil
}

// proxied reports whether a box can use its keys proxy: its hutch-guest gives
// every process the machine's environment. The answer comes from the box, so it
// only decides whether placeholders are written; a box never gets real logins.
func (s *Server) proxied(ctx context.Context, w *workerConn, box string) bool {
	var v int
	if err := rpc.Call(ctx, w.sess, api.BoxGuestVersion, api.IDParams{ID: box}, &v); err != nil || v < 3 {
		log.Printf("keys: %s's hutch-guest predates the keys proxy, so it gets no logins; a new box, or this one after a cold boot, runs the machine's guest", box)
		return false
	}
	return true
}

// boxFiles returns the stored credential files a box granted creds gets, with
// logins and MCP keys as placeholders.
func (s *Server) boxFiles(creds []string) ([]guestproto.File, error) {
	files, changed, err := s.storedBoxFiles(creds)
	if err != nil {
		return nil, err
	}
	if changed {
		s.pushKeys(context.Background(), nil)
	}
	return files, nil
}

// storedBoxFiles takes keysMu and reads the files from the stored credentials.
// It also reports whether resyncing MCP keys changed them, for the caller to
// push once the lock is released.
func (s *Server) storedBoxFiles(creds []string) ([]guestproto.File, bool, error) {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	stored, err := s.credentials()
	if err != nil {
		return nil, false, err
	}
	set, err := s.adapters()
	if err != nil {
		return nil, false, err
	}
	changed, err := s.resyncMCP(set)
	if err != nil {
		return nil, false, err
	}
	mcpLogins, real, err := s.mcpLogins(set)
	if err != nil {
		return nil, false, err
	}
	var files []guestproto.File
	for _, c := range stored {
		a, sub, _ := strings.Cut(c.Part, "/")
		if !granted(creds, a) || set[a] == nil {
			continue
		}
		switch sub {
		case "mcp":
			part, err := mcpFiles(a, c.Files, mcpLogins, real)
			if err != nil {
				return nil, false, err
			}
			files = append(files, part...)
		case "gateway":
			gw, err := s.gatewayState(a)
			if err != nil {
				return nil, false, err
			}
			if gw == nil || len(gw.Secrets) == 0 {
				continue
			}
			part, err := placeholdered(c.Files, gw.Secrets)
			if err != nil {
				return nil, false, err
			}
			files = append(files, part...)
		}
	}
	// The logins of the box's profile.
	prof := keys.GrantProfile(creds)
	if prof == "" {
		return files, changed, nil
	}
	logins, err := s.profileLogins(prof)
	if err != nil {
		return nil, false, err
	}
	agyOAuth := false
	for _, a := range slices.Sorted(maps.Keys(logins)) {
		if !granted(creds, profLogin(prof, a)) || set[a] == nil {
			continue
		}
		_, active, err := s.authMethods(prof, set[a])
		if err != nil {
			return nil, false, err
		}
		if active == apiKeyMethod {
			continue
		}
		lf, err := loginFiles(set[a], logins[a].Files)
		if err != nil {
			return nil, false, err
		}
		secrets, err := s.loginSecrets(prof, a)
		if err != nil {
			return nil, false, err
		}
		if len(secrets) == 0 {
			// Placeholders come with the proxy's next table; until then the login
			// isn't written into boxes.
			log.Printf("keys: %s's login in %s has no placeholders yet", a, prof)
			continue
		}
		part, err := placeholdered(lf, secrets)
		if err != nil {
			return nil, false, err
		}
		if a == "agy" && len(part) > 0 {
			agyOAuth = true
		}
		files = append(files, part...)
		if a == "claude" {
			moves, err := s.claudeAccountMoves(prof)
			if err != nil {
				return nil, false, err
			}
			files = append(files, moves...)
		}
	}
	// Antigravity switches between Gemini API key mode and Google OAuth based
	// on modelProvider in settings.json: set it to "gemini" only when an API
	// key is active, and clear it when OAuth is active.
	if granted(creds, profLogin(prof, "agy")) {
		_, active, err := s.authMethods(prof, set["agy"])
		if err != nil {
			return nil, false, err
		}
		if active == apiKeyMethod {
			files = append(files, guestproto.File{Path: "~/.gemini/antigravity-cli/settings.json", Mode: 0o600, Data: []byte(`{"modelProvider":"gemini"}`), Merge: true})
		} else if agyOAuth {
			files = append(files, guestproto.File{Path: "~/.gemini/antigravity-cli/settings.json", Mode: 0o600, Data: []byte(`{"modelProvider":""}`), Merge: true})
		}
	}
	keyFiles, err := s.keyModeFiles(creds, set)
	return append(files, keyFiles...), changed, err
}

// keyModeFiles produces Claude's approval and Codex's key-mode login from the
// same provider placeholders used in the environment. Called with keysMu held.
func (s *Server) keyModeFiles(creds []string, set agents.Set) ([]guestproto.File, error) {
	prof := keys.GrantProfile(creds)
	var files []guestproto.File
	// Claude Code asks before using ANTHROPIC_API_KEY, and Codex asks to sign in
	// unless it has an auth.json: with the key active, approve the box's
	// placeholder for Claude Code and give Codex a key-mode auth.json holding it.
	for _, a := range []string{"claude", "codex"} {
		if !granted(creds, profLogin(prof, a)) {
			continue
		}
		ph, err := s.activeKeyPlaceholder(creds, a)
		if err != nil {
			return nil, err
		}
		if a == "claude" {
			// Claude Code records the last 20 characters of an approved key.
			approved := []string{}
			if ph != "" {
				approved = append(approved, ph[max(len(ph)-20, 0):])
			} else if methods, _, err := s.authMethods(prof, set[a]); err != nil {
				return nil, err
			} else if len(methods) < 2 {
				continue // no key to have approved
			}
			data, _ := json.Marshal(map[string]any{"customApiKeyResponses": map[string]any{"approved": approved}})
			files = append(files, guestproto.File{Path: "~/.claude.json", Mode: 0o600, Data: data, Merge: true})
		} else if ph != "" {
			data, _ := json.Marshal(map[string]string{"auth_mode": "apikey", "OPENAI_API_KEY": ph})
			files = append(files, guestproto.File{Path: "~/.codex/auth.json", Mode: 0o600, Data: data})
		}
	}
	return files, nil
}

// activeKeyPlaceholder is the placeholder of agent's API key in creds' profile
// when the key is the active credential, and "" otherwise.
func (s *Server) activeKeyPlaceholder(creds []string, agent string) (string, error) {
	profile := keys.GrantProfile(creds)
	set, err := s.adapters()
	if err != nil {
		return "", err
	}
	if provider := providerForKey(set[agent], agent); provider != "" {
		_, active, err := s.authMethods(profile, set[agent])
		if err != nil || active != apiKeyMethod {
			return "", err
		}
		key, err := s.providerKey(profile, provider)
		if err != nil || len(key.Placeholders) == 0 {
			return "", err
		}
		return key.Placeholders[0], nil
	}
	recs, err := s.grantedRecords(creds)
	if err != nil {
		return "", err
	}
	for _, r := range recs {
		if r.Kind != "api_key" || r.Adapter != agent {
			continue
		}
		secs, err := s.authSecrets(r.Profile, r.ID)
		if err != nil || len(secs) == 0 || len(secs[0].Placeholders) == 0 {
			return "", err
		}
		return secs[0].Placeholders[0], nil
	}
	return "", nil
}

func (s *Server) keysTable() (keys.Table, error) {
	cert, key, err := s.keyCA()
	if err != nil {
		return keys.Table{}, err
	}
	set, err := s.adapters()
	if err != nil {
		return keys.Table{}, err
	}
	grants, err := s.store.allBoxCredentials()
	if err != nil {
		return keys.Table{}, err
	}
	for box, creds := range grants {
		if grants[box], err = s.withProviderGrants(creds, set); err != nil {
			return keys.Table{}, err
		}
	}
	c, err := s.settings()
	if err != nil {
		return keys.Table{}, err
	}
	t := keys.Table{Grants: grants, CACert: cert, CAKey: key, Reuse: c.Duration("keys.refresh_reuse"),
		RefreshTimeout: c.Duration("keys.refresh_timeout"), IdentityHosts: c.List("keys.identity_hosts")}
	t.IdentitySeed, t.IdentityRenew = s.identitySeed(), c.Duration("keys.identity_renew")
	t.Projects = map[string]string{}
	boxes, err := s.store.boxes()
	if err != nil {
		return t, err
	}
	for _, b := range boxes {
		t.Projects[b.ID] = b.Project
	}
	profiles, err := s.profileNames()
	if err != nil {
		return t, err
	}
	for _, prof := range profiles {
		logins, err := s.profileLogins(prof)
		if err != nil {
			return t, err
		}
		for _, a := range set.Sorted() {
			c, ok := logins[a.Name]
			if !ok {
				continue
			}
			_, active, err := s.authMethods(prof, a)
			if err != nil {
				return t, err
			}
			if active == apiKeyMethod {
				continue
			}
			secrets, err := s.loginSecrets(prof, a.Name)
			if err != nil {
				return t, err
			}
			// Only the secrets the adapter declares in its login's files.
			found, err := loginValues(a, c.Files)
			if err != nil {
				return t, err
			}
			secrets = slices.DeleteFunc(slices.Clone(secrets), func(sec keys.Secret) bool {
				key, ok := found[sec.Real]
				stored := keys.Norm(sec.Key)
				if isChatGPT(a) {
					key, stored = chatGPTTokenKey(key), chatGPTTokenKey(stored)
				}
				return !ok || key != stored
			})
			if len(secrets) > 0 {
				name := profLogin(prof, a.Name)
				login := keys.Login{Name: name, Adapter: name, Hosts: a.Hosts, TokenURL: a.TokenURL, Secrets: secrets, SetHeaders: accountHeaders(a.Name, c.Files)}
				ref, err := s.store.layerPart(loginPart(prof, a.Name, primaryAccount, "account"))
				if err != nil {
					return t, err
				}
				if ref.version != 0 && len(ref.content) > 0 {
					if !isChatGPT(a) {
						continue // The adapter no longer has the ChatGPT login's scope.
					}
					login.RefreshGroup = sharedLoginName(prof, string(ref.content))
				}
				t.Logins = append(t.Logins, login)
			}
		}
	}
	if err := s.githubLogins(&t, boxes); err != nil {
		return t, err
	}
	if _, err := s.resyncMCP(set); err != nil {
		return t, err
	}
	mcp, _, err := s.mcpLogins(set)
	if err != nil {
		return t, err
	}
	t.Logins = append(t.Logins, mcp...)
	authL, err := s.authLogins()
	if err != nil {
		return t, err
	}
	t.Logins = append(t.Logins, authL...)
	gwL, err := s.gatewayLogins(set)
	if err != nil {
		return t, err
	}
	t.Logins = append(t.Logins, gwL...)
	return t, nil
}

// pushKeys sends each worker, or with only just that one, its part of the keys
// table, and keeps the whole table in the lead's own proxy, which signs and
// refreshes for theirs. Table builds are serialized under keysMu; RPCs fan out
// concurrently so one slow worker never stalls the rest.
func (s *Server) pushKeys(ctx context.Context, only *workerConn) {
	s.keysMu.Lock()
	t, err := s.keysTable()
	if err == nil {
		err = s.keyProxy.Set(t)
	}
	if err != nil {
		s.keysMu.Unlock()
		log.Printf("keys: %v", err)
		return
	}
	boxes, err := s.store.boxes()
	if err != nil {
		s.keysMu.Unlock()
		log.Printf("keys: %v", err)
		return
	}
	s.mu.Lock()
	var workers []*workerConn
	tables := map[*workerConn]keys.Table{}
	for _, w := range s.workers {
		tables[w] = workerTable(t, boxes, w)
		w.keys = tables[w]
		if only == nil || w == only {
			workers = append(workers, w)
		}
	}
	s.mu.Unlock()
	s.keysMu.Unlock()

	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		sem <- struct{}{}
		go func(w *workerConn, tbl keys.Table) {
			defer wg.Done()
			defer func() { <-sem }()
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := rpc.Call(wctx, w.sess, api.WorkerKeys, tbl, nil); err != nil {
				log.Printf("worker %s: keys: %v", w.id, err)
			}
			s.rewriteProviderBoxes(wctx, w, boxes)
		}(w, tables[w])
	}
	wg.Wait()
}

// workerTable is the part of t a worker gets: the boxes it has or hosts the
// projects of, and the logins they're granted, without the CA's key or the
// identity seed. Called with mu held.
func workerTable(t keys.Table, boxes []api.Box, w *workerConn) keys.Table {
	out := keys.Table{CACert: t.CACert, Reuse: t.Reuse, RefreshTimeout: t.RefreshTimeout, IdentityHosts: t.IdentityHosts,
		IdentityRenew: t.IdentityRenew, Grants: map[string][]string{}, Projects: map[string]string{}}
	for _, b := range boxes {
		if b.Worker == w.id || w.projects[b.Project] {
			out.Projects[b.ID] = t.Projects[b.ID]
			if g, ok := t.Grants[b.ID]; ok {
				out.Grants[b.ID] = g
			}
		}
	}
	for _, l := range t.Logins {
		for _, g := range out.Grants {
			if keys.Granted(g, l.Adapter) {
				out.Logins = append(out.Logins, l)
				break
			}
		}
	}
	return out
}

// keysRefreshed stores a login's new real values after the lead's proxy
// refreshed it.
func (s *Server) keysRefreshed(ctx context.Context, p api.KeysRefreshedParams) error {
	if prof, _ := splitProfLogin(p.Adapter); prof == "" || strings.Contains(p.Adapter, "/") {
		return fmt.Errorf("%s doesn't refresh", p.Adapter)
	}
	if err := s.storeRefresh(&p); err != nil {
		return err
	}
	profile, name := splitProfLogin(p.Adapter)
	if _, agent, shared := sharedLoginAccount(name); shared {
		s.loginWorks(profLogin(profile, agent))
	} else {
		s.loginWorks(p.Adapter)
	}
	// The rotated token must reach every worker even if the call that brought it
	// is cancelled. Boxes' placeholders still stand for the login, so their files
	// aren't rewritten.
	s.pushKeys(context.WithoutCancel(ctx), nil)
	return nil
}

// storeRefresh stores a refresh, under the name its login goes by now.
func (s *Server) storeRefresh(p *api.KeysRefreshedParams) error {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	prof, adapter := splitProfLogin(p.Adapter)
	// The profile may have been renamed or deleted during the refresh.
	prof, err := s.resolveProfile(s.currentProfile(prof))
	if err != nil {
		if rpc.KindOf(err) == rpc.NotFound {
			return nil
		}
		return err
	}
	p.Adapter = profLogin(prof, adapter)
	if account, agent, ok := sharedLoginAccount(adapter); ok {
		return s.refreshSharedSignIn(prof, account, agent, p.Changes, p.ExpiresAt)
	}
	secrets, err := s.loginSecrets(prof, adapter)
	if err != nil {
		return err
	}
	// A refresh that started before a switch to another of the agent's
	// sign-ins is the one it was for: its refresh token may have rotated.
	account := primaryAccount
	if !refreshes(secrets, p.Changes) {
		others, err := s.otherSignIns(prof, adapter)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(others, func(in *storedLogin) bool { return refreshes(in.secrets, p.Changes) }); i >= 0 {
			account, secrets = others[i].slot, others[i].secrets
		}
	}
	swaps := map[string]string{}
	for _, c := range p.Changes {
		if c.Old != "" {
			swaps[c.Old] = c.New
		}
	}
	keep := 20
	if cfg, err := s.settings(); err == nil {
		keep = int(cfg.Int("keys.placeholders_kept"))
	}
	// Each refresh of a JWT adds a placeholder carrying its claims. Boxes are
	// written the newest on waking, so only recent ones are still in use.
	secrets = keys.ApplyChanges(secrets, p.Changes)
	for i := range secrets {
		secrets[i].Placeholders = secrets[i].Placeholders[:min(len(secrets[i].Placeholders), keep)]
	}
	part := loginPart(prof, adapter, account, "files")
	cur, err := s.store.layerPart(part)
	if err != nil {
		return err
	}
	if len(cur.content) == 0 {
		// The login was removed during the refresh; don't recreate it.
		return nil
	}
	var files []guestproto.File
	if err := json.Unmarshal(cur.content, &files); err != nil {
		return fmt.Errorf("%s's stored login: %w", p.Adapter, err)
	}
	meta, err := s.accountMeta(prof, adapter, account)
	if err != nil {
		return err
	}
	// Someone who signed in again during the refresh has a newer login, whose
	// tokens ApplyChanges kept: it keeps its own expiry too. A change with no old
	// value, such as Google's id_token that the proxy's copy of the login leaves
	// out, says nothing about that.
	superseded := slices.ContainsFunc(p.Changes, func(c keys.Change) bool {
		return c.Old != "" && !slices.ContainsFunc(secrets, func(x keys.Secret) bool { return x.Key == c.Key && x.Real == c.New })
	})
	for i := range files {
		f := &files[i]
		f.Data, err = keys.ReplaceFile(f.Path, f.Data, swaps)
		if err == nil && !superseded && adapter == "agy" && f.Path == agyTokenPath {
			f.Data, err = refreshAgyLoginExpiry(f.Data, p.ExpiresAt)
		}
		if err != nil {
			return fmt.Errorf("invalid stored credential format in %s", f.Path)
		}
	}
	if !superseded {
		meta.ExpiresAt = p.ExpiresAt
		meta.Updated = time.Now().UTC()
	}
	data, _ := json.Marshal(files)
	secretData, _ := json.Marshal(secrets)
	metaData, _ := json.Marshal(meta)
	return s.store.putLayerParts(map[string][]byte{
		part: data,
		loginPart(prof, adapter, account, "keys"): secretData,
		accountMetaPart(prof, adapter, account):   metaData,
	})
}

// boxKeys points a box at its keys proxy: the machine's CA in its trust store,
// and the proxy in every process's environment (guestproto.EnvPath).
func (s *Server) boxKeys(ctx context.Context, w *workerConn, box string) error {
	defer s.envWrites.lock(box)()
	cert, _, err := s.keyCA()
	if err != nil {
		return err
	}
	proxy := fmt.Sprintf("http://%s:%d", keys.Gateway, keys.Port)
	local := "localhost,127.0.0.1,::1"
	envLines := []string{"HTTPS_PROXY=" + proxy, "https_proxy=" + proxy, "NO_PROXY=" + local, "no_proxy=" + local,
		"NODE_EXTRA_CA_CERTS=" + keys.CAPath, "NODE_USE_ENV_PROXY=1",
		"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt", "REQUESTS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt"}
	if creds, err := s.store.boxCredentials(box); err == nil && len(creds) > 0 {
		s.keysMu.Lock()
		extra, err := s.authEnvForBox(creds)
		set, adapterErr := s.adapters()
		_, codex, methodErr := s.authMethods(keys.GrantProfile(creds), set["codex"])
		marker, markerErr := s.codexAuthMarker(keys.GrantProfile(creds), codex)
		s.keysMu.Unlock()
		if err := errors.Join(err, adapterErr, methodErr, markerErr); err != nil {
			return err
		}
		envLines = append(append(envLines, s.profileIDEnv(creds)), extra...)
		if granted(creds, profLogin(keys.GrantProfile(creds), "codex")) && marker != "" {
			envLines = append(envLines, "HUTCH_CODEX_AUTH="+marker)
		}
	}
	env := strings.Join(envLines, "\n") + "\n"
	script := `set -e
mkdir -p "$(dirname "$3")" "$(dirname "$4")" /etc/ssl/certs
if [ "$(cat "$3" 2>/dev/null)" != "$1" ]; then
  printf '%s\n' "$1" > "$3"; chmod 644 "$3"
  if command -v update-ca-certificates >/dev/null; then update-ca-certificates >/dev/null 2>&1 || true; fi
  b=/etc/ssl/certs/ca-certificates.crt
  grep -qF "$(sed -n 2p "$3")" "$b" 2>/dev/null || cat "$3" >> "$b"
fi
printf '%s' "$2" > "$4"; chmod 644 "$4"`
	return s.run(ctx, w, box, api.ExecParams{User: "root", Argv: []string{"sh", "-c", script, "sh", strings.TrimSpace(string(cert)), env, keys.CAPath, guestproto.EnvPath}}, io.Discard, io.Discard)
}

// loginRevoked tells you, once until it works again, that a login's provider
// refused its refresh: a lead restored from a backup taken before a rotation
// has a dead refresh token, and so does a login revoked elsewhere.
func (s *Server) loginRevoked(login string) {
	prof, name := splitProfLogin(login)
	prof = s.currentProfile(prof)
	login = profLogin(prof, name)
	s.mu.Lock()
	if s.revoked == nil {
		s.revoked = map[string]bool{}
	}
	told := s.revoked[login]
	s.revoked[login] = true
	s.mu.Unlock()
	if told {
		return
	}
	msg := fmt.Sprintf("%s's provider refused to refresh its login in profile %s (invalid_grant): sign in again with hutch login %s --profile %s", name, prof, name, prof)
	s.store.event("", "login", msg)
	s.notify("login", "", "Login needs signing in again", msg)
}

// loginWorks forgets that a login was refused, once it's refreshed or captured.
func (s *Server) loginWorks(login string) {
	s.mu.Lock()
	delete(s.revoked, login)
	s.mu.Unlock()
}
