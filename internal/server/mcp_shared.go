package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/userlayer"
)

// Shared MCP servers live per profile on hutchd:
//
//	profile/<p>/mcp-servers/<name>/record
//	profile/<p>/mcp-servers/<name>/secrets
//
// Their grant name is "mcp/<name>", matching HUTCH-284's OAuth sign-in name.
const mcpServersSubdir = "mcp-servers/"

type sharedMCPRecord struct {
	Name        string    `json:"name"`
	Profile     string    `json:"profile"`
	Transport   string    `json:"transport"` // http, sse, or stdio
	URL         string    `json:"url,omitempty"`
	Command     string    `json:"command,omitempty"`
	Args        []string  `json:"args,omitempty"`
	HeaderNames []string  `json:"header_names,omitempty"`
	EnvNames    []string  `json:"env_names,omitempty"`
	KeyHosts    []string  `json:"key_hosts,omitempty"`
	KeyHeaders  []string  `json:"key_headers,omitempty"`
	Environment string    `json:"environment,omitempty"`
	Created     time.Time `json:"created"`
	Updated     time.Time `json:"updated"`
}

func (r sharedMCPRecord) grantLogin() string { return profLogin(r.Profile, mcpGrantPrefix+r.Name) }
func (r sharedMCPRecord) remote() bool       { return r.Transport == "http" || r.Transport == "sse" }

func mcpServerPrefix(profile, name string) string {
	return profileParts(profile) + mcpServersSubdir + name + "/"
}

func mcpServerRecordPart(profile, name string) string {
	return mcpServerPrefix(profile, name) + "record"
}
func mcpServerSecretsPart(profile, name string) string {
	return mcpServerPrefix(profile, name) + "secrets"
}

func validMCPServerName(name string) error {
	if name == "" || len(name) > 64 {
		return errors.New("MCP server name must be 1-64 characters")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok {
			return fmt.Errorf("MCP server name %q may contain only letters, digits, '-', '_', and '.'", name)
		}
	}
	return nil
}

func (s *Server) readLayerJSON(part string, dst any) (bool, error) {
	p, err := s.store.layerPart(part)
	if err != nil || len(p.content) == 0 {
		return false, err
	}
	return true, json.Unmarshal(p.content, dst)
}

func listLayerJSON[T any](s *Server, prefix, suffix string, set func(*T)) ([]T, error) {
	parts, err := s.store.layerParts(prefix)
	if err != nil {
		return nil, err
	}
	var out []T
	for name, p := range parts {
		if !strings.HasSuffix(name, suffix) {
			continue
		}
		var v T
		if err := json.Unmarshal(p.content, &v); err != nil {
			return nil, err
		}
		if set != nil {
			set(&v)
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) sharedMCPRecords(profile string) ([]sharedMCPRecord, error) {
	out, err := listLayerJSON(s, profileParts(profile)+mcpServersSubdir, "/record", func(r *sharedMCPRecord) {
		r.Profile = profile
	})
	slices.SortFunc(out, func(a, b sharedMCPRecord) int { return strings.Compare(a.Name, b.Name) })
	return out, err
}

func (s *Server) sharedMCPRecord(profile, name string) (*sharedMCPRecord, error) {
	var r sharedMCPRecord
	ok, err := s.readLayerJSON(mcpServerRecordPart(profile, name), &r)
	if err != nil || !ok {
		return nil, err
	}
	r.Profile = profile
	return &r, nil
}

func (s *Server) sharedMCPSecrets(profile, name string) ([]keys.Secret, error) {
	var out []keys.Secret
	_, err := s.readLayerJSON(mcpServerSecretsPart(profile, name), &out)
	return out, err
}

func secretNames(secs []keys.Secret, prefix string) []string {
	var out []string
	for _, sec := range secs {
		if k, ok := strings.CutPrefix(sec.Key, prefix+"."); ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func sharedMCPView(r sharedMCPRecord, signIn *api.MCPOAuthSignIn) api.MCPServer {
	return api.MCPServer{
		Name:        r.Name,
		Profile:     r.Profile,
		Grant:       mcpGrantPrefix + r.Name,
		Transport:   r.Transport,
		URL:         r.URL,
		Command:     r.Command,
		Args:        r.Args,
		HeaderNames: r.HeaderNames,
		EnvNames:    r.EnvNames,
		KeyHosts:    r.KeyHosts,
		KeyHeaders:  r.KeyHeaders,
		Environment: r.Environment,
		SignIn:      signIn,
		Created:     r.Created,
		Updated:     r.Updated,
	}
}

func (s *Server) mcpSharedList(profile, environment string) (api.MCPListResult, error) {
	prof, err := s.resolveProfile(profile)
	if err != nil {
		return api.MCPListResult{}, err
	}
	recs, err := s.sharedMCPRecords(prof)
	if err != nil {
		return api.MCPListResult{}, err
	}
	signIns, _ := s.mcpOAuthSignIns(prof)
	byName := make(map[string]api.MCPOAuthSignIn, len(signIns))
	for _, si := range signIns {
		byName[si.Name] = si
	}
	out := api.MCPListResult{Profile: prof, Servers: []api.MCPServer{}}
	environment, _ = s.resolveEnvironmentRef(environment)
	for _, r := range recs {
		if environment != "" && r.Environment != "" && s.environmentRefOr(r.Environment) != environment {
			continue
		}
		var si *api.MCPOAuthSignIn
		if m, ok := byName[r.Name]; ok {
			si = &m
		}
		out.Servers = append(out.Servers, sharedMCPView(r, si))
	}
	return out, nil
}

func validateMCPPut(p api.MCPPutParams) (transport, rawURL, command string, err error) {
	if err := validMCPServerName(strings.TrimSpace(p.Name)); err != nil {
		return "", "", "", oauthInputError{err}
	}
	rawURL = strings.TrimSpace(p.URL)
	command = strings.TrimSpace(p.Command)
	transport = strings.ToLower(strings.TrimSpace(p.Transport))
	if rawURL != "" && command != "" {
		return "", "", "", oauthInputError{errors.New("set either url (remote) or command (stdio), not both")}
	}
	if rawURL != "" {
		if transport == "" {
			transport = "http"
		}
		if transport != "http" && transport != "sse" {
			return "", "", "", oauthInputError{fmt.Errorf("remote transport must be http or sse, not %q", transport)}
		}
		u, uerr := url.Parse(rawURL)
		if uerr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return "", "", "", oauthInputError{fmt.Errorf("url %q must be an http:// or https:// URL", rawURL)}
		}
		return transport, rawURL, "", nil
	}
	if command != "" {
		if transport == "" {
			transport = "stdio"
		}
		if transport != "stdio" {
			return "", "", "", oauthInputError{fmt.Errorf("local transport must be stdio, not %q", transport)}
		}
		return transport, "", command, nil
	}
	return "", "", "", oauthInputError{errors.New("url (for remote) or command (for stdio) is required")}
}

func (s *Server) mcpSharedPut(ctx context.Context, p api.MCPPutParams) (api.MCPServer, error) {
	prof, err := s.resolveProfile(p.Profile)
	if err != nil {
		return api.MCPServer{}, oauthInputError{err}
	}
	name := strings.TrimSpace(p.Name)
	p.Name = name
	transport, rawURL, command, err := validateMCPPut(p)
	if err != nil {
		return api.MCPServer{}, err
	}
	environment, err := s.resolveEnvironmentRef(p.Environment) // boxes carry the environment ID, not the slug
	if err != nil {
		return api.MCPServer{}, err
	}
	now := time.Now().UTC()
	s.keysMu.Lock()
	prev, err := s.sharedMCPRecord(prof, name)
	if err != nil {
		s.keysMu.Unlock()
		return api.MCPServer{}, err
	}
	oldSecs, err := s.sharedMCPSecrets(prof, name)
	if err != nil {
		s.keysMu.Unlock()
		return api.MCPServer{}, err
	}
	prefix, incoming := "headers", p.Headers
	if transport == "stdio" {
		prefix, incoming = "env", p.Env
	}
	var newSecs []keys.Secret
	if incoming == nil {
		for _, sec := range oldSecs {
			if strings.HasPrefix(sec.Key, prefix+".") {
				newSecs = append(newSecs, sec)
			}
		}
	} else {
		for k, v := range incoming {
			if k == "" {
				continue
			}
			key := prefix + "." + k
			if v != "" {
				newSecs = append(newSecs, upsertSecret(oldSecs, key, v))
			} else if i := slices.IndexFunc(oldSecs, func(o keys.Secret) bool { return o.Key == key }); i >= 0 {
				newSecs = append(newSecs, oldSecs[i]) // a blank value keeps the saved secret
			}
		}
	}
	slices.SortFunc(newSecs, func(a, b keys.Secret) int { return strings.Compare(a.Key, b.Key) })
	var keyHosts, keyHeaders []string
	if transport == "stdio" {
		if p.KeyHosts != nil {
			keyHosts = mergeUniqueStrings(p.KeyHosts)
		} else if prev != nil {
			keyHosts = prev.KeyHosts
		}
		if p.KeyHeaders != nil {
			keyHeaders = mergeUniqueStrings(p.KeyHeaders)
		} else if prev != nil {
			keyHeaders = prev.KeyHeaders
		}
	}
	rec := sharedMCPRecord{
		Name:        name,
		Profile:     prof,
		Transport:   transport,
		URL:         rawURL,
		Command:     command,
		Args:        p.Args,
		HeaderNames: secretNames(newSecs, "headers"),
		EnvNames:    secretNames(newSecs, "env"),
		KeyHosts:    keyHosts,
		KeyHeaders:  keyHeaders,
		Environment: environment,
		Created:     now,
		Updated:     now,
	}
	if prev != nil && !prev.Created.IsZero() {
		rec.Created = prev.Created
	}
	recData, _ := json.Marshal(rec)
	secData, _ := json.Marshal(newSecs)
	err = s.store.putLayerParts(map[string][]byte{
		mcpServerRecordPart(prof, name):  recData,
		mcpServerSecretsPart(prof, name): secData,
	})
	s.keysMu.Unlock()
	if err != nil {
		return api.MCPServer{}, err
	}
	var removed []string
	if prev != nil && prev.Environment != rec.Environment {
		removed = []string{name}
	}
	s.pushKeys(ctx, nil)
	s.pushSharedMCP(ctx, removed...)
	var si *api.MCPOAuthSignIn
	if signIns, err := s.mcpOAuthSignIns(prof); err == nil {
		for i := range signIns {
			if signIns[i].Name == name {
				si = &signIns[i]
				break
			}
		}
	}
	return sharedMCPView(rec, si), nil
}

func (s *Server) mcpSharedRm(ctx context.Context, profile, name string) error {
	prof, err := s.resolveProfile(profile)
	if err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("MCP server name is required")
	}
	s.keysMu.Lock()
	s.store.deleteLayerPart(mcpServerRecordPart(prof, name))
	s.store.deleteLayerPart(mcpServerSecretsPart(prof, name))
	s.keysMu.Unlock()
	s.pushKeys(ctx, nil)
	s.pushSharedMCP(ctx, name)
	return nil
}

// sharedMCPLogins builds keys.Login entries for shared MCP servers across all
// profiles. Servers signed in under HUTCH-284 are skipped because 284's proxy
// entry owns their token and grant. Caller holds keysMu.
func (s *Server) sharedMCPLogins() ([]keys.Login, error) {
	names, err := s.profileNames()
	if err != nil {
		return nil, err
	}
	named := s.mcpHostOverrides()
	namedHeaders := s.mcpNamedList("mcp_headers.*")
	var out []keys.Login
	for _, prof := range names {
		recs, err := s.sharedMCPRecords(prof)
		if err != nil {
			return nil, err
		}
		if len(recs) == 0 {
			continue
		}
		oauthRecs, _ := s.mcpOAuthRecords(prof)
		signedIn := map[string]bool{}
		for _, o := range oauthRecs {
			signedIn[o.Name] = true
		}
		for _, r := range recs {
			if signedIn[r.Name] {
				continue
			}
			secs, err := s.sharedMCPSecrets(prof, r.Name)
			if err != nil || len(secs) == 0 {
				continue
			}
			hosts := keys.MCPHosts(r.URL, mergeUniqueStrings(r.KeyHosts, named[r.Name]))
			if len(hosts) == 0 {
				continue
			}
			var headers []string
			for _, sec := range secs {
				if _, h, ok := strings.Cut(sec.Key, "."); ok && strings.HasPrefix(sec.Key, "headers.") {
					headers = append(headers, h)
				}
			}
			headers = mergeUniqueStrings(headers, r.KeyHeaders, namedHeaders[r.Name])
			out = append(out, keys.Login{
				Name:    r.grantLogin(),
				Adapter: r.grantLogin(),
				Hosts:   hosts,
				Headers: headers,
				Secrets: secs,
			})
		}
	}
	return out, nil
}

// renderSharedMCPEntry builds one agent's config map for a shared MCP server,
// driven purely by the adapter's MCPFields.
func renderSharedMCPEntry(fields agents.MCPFields, r sharedMCPRecord, secs []keys.Secret, hasHosts, signedIn bool) map[string]any {
	urlKey := cmp.Or(fields.URL, "url")
	headersKey := cmp.Or(fields.Headers, "headers")
	envKey := cmp.Or(fields.Env, "env")
	typeKey := fields.Type

	val := func(sec keys.Secret) string {
		if hasHosts && len(sec.Placeholders) > 0 {
			return sec.Placeholders[0]
		}
		return sec.Real
	}

	entry := map[string]any{}
	if r.remote() {
		entry[urlKey] = r.URL
		if typeKey != "" {
			if fields.CommandArray {
				entry[typeKey] = "remote"
			} else {
				entry[typeKey] = r.Transport
			}
		}
		if !signedIn {
			headers := map[string]any{}
			for _, sec := range secs {
				if k, ok := strings.CutPrefix(sec.Key, "headers."); ok {
					headers[k] = val(sec)
				}
			}
			if len(headers) > 0 {
				entry[headersKey] = headers
			}
		}
		return entry
	}
	// stdio
	if fields.CommandArray {
		cmd := make([]string, 0, 1+len(r.Args))
		cmd = append(cmd, r.Command)
		cmd = append(cmd, r.Args...)
		entry["command"] = cmd
		if typeKey != "" {
			entry[typeKey] = "local"
		}
	} else {
		entry["command"] = r.Command
		if len(r.Args) > 0 {
			entry["args"] = r.Args
		}
		if typeKey != "" {
			entry[typeKey] = "stdio"
		}
	}
	env := map[string]any{}
	for _, sec := range secs {
		if k, ok := strings.CutPrefix(sec.Key, "env."); ok {
			env[k] = val(sec)
		}
	}
	if len(env) > 0 {
		entry[envKey] = env
	}
	return entry
}

func encodeMCPDoc(filePath string, doc map[string]any) ([]byte, error) {
	if strings.HasSuffix(filePath, ".toml") {
		var b bytes.Buffer
		err := toml.NewEncoder(&b).Encode(doc)
		return b.Bytes(), err
	}
	return json.MarshalIndent(doc, "", "  ")
}

// mcpDoc decodes an adapter's MCP config file and returns its document and
// server map (nil if the file cannot be decoded or has no server map).
func mcpDoc(a *agents.Adapter, f guestproto.File) (doc, col map[string]any) {
	if a.MCP == nil || !a.MCP.Matches(f.Path) {
		return nil, nil
	}
	doc, err := agents.DecodeConfig(f.Path, f.Data)
	if err != nil || doc == nil {
		return nil, nil
	}
	raw, _ := agents.MCPField(doc, agents.MCPServerKey(doc, a.MCP.Key))
	col, _ = raw.(map[string]any)
	return doc, col
}

// stripMCPServers removes named servers from an adapter's synced MCP config
// file so shared servers fully replace duplicates (no leftover auth fields).
func stripMCPServers(a *agents.Adapter, f guestproto.File, names map[string]bool) guestproto.File {
	if len(names) == 0 {
		return f
	}
	doc, col := mcpDoc(a, f)
	if col == nil {
		return f
	}
	changed := false
	for name := range names {
		if _, exists := col[name]; exists {
			delete(col, name)
			changed = true
		}
	}
	if !changed {
		return f
	}
	if data, err := encodeMCPDoc(f.Path, doc); err == nil {
		f.Data = data
	}
	return f
}

// syncedMCPEntry returns a named server merged across sets of config files
// (later sets override earlier ones, including nested maps like headers/env).
func syncedMCPEntry(a *agents.Adapter, name string, sets ...[]guestproto.File) map[string]any {
	var merge func(dst, src map[string]any)
	merge = func(dst, src map[string]any) {
		for k, v := range src {
			if sm, ok := v.(map[string]any); ok {
				if dm, ok := dst[k].(map[string]any); ok {
					merge(dm, sm)
					continue
				}
			}
			dst[k] = v
		}
	}
	var out map[string]any
	for _, files := range sets {
		for _, f := range files {
			if f.Path != a.MCP.File {
				continue
			}
			_, col := mcpDoc(a, f)
			entry, ok := col[name].(map[string]any)
			if !ok {
				continue
			}
			if out == nil {
				out = maps.Clone(entry)
			} else {
				merge(out, entry)
			}
		}
	}
	return out
}

// sharedMCPFiles returns the Merge:true config files carrying all applicable
// shared MCP servers for a box's profile and environment, plus the set of server
// names for stripping duplicates from synced agent configs.
func (s *Server) sharedMCPFiles(prof, environment string, set agents.Set) ([]guestproto.File, map[string]bool, error) {
	if prof == "" {
		return nil, nil, nil
	}
	s.keysMu.Lock()
	recs, err := s.sharedMCPRecords(prof)
	if err != nil {
		s.keysMu.Unlock()
		return nil, nil, err
	}
	oauthRecs, _ := s.mcpOAuthRecords(prof)
	signedIn := map[string]bool{}
	for _, o := range oauthRecs {
		signedIn[o.Name] = true
	}
	secsByName := map[string][]keys.Secret{}
	var active []sharedMCPRecord
	names := map[string]bool{}
	for _, r := range recs {
		// Servers saved before environments were resolved may hold a slug.
		if environment != "" && r.Environment != "" && s.environmentRefOr(r.Environment) != environment {
			continue
		}
		if r.Environment != "" && environment == "" {
			continue
		}
		secs, _ := s.sharedMCPSecrets(prof, r.Name)
		secsByName[r.Name] = secs
		active = append(active, r)
		names[r.Name] = true
	}
	s.keysMu.Unlock()
	if len(active) == 0 {
		return nil, nil, nil
	}
	named := s.mcpHostOverrides()
	var files []guestproto.File
	for _, a := range set.Sorted() {
		if a.MCP == nil {
			continue
		}
		col := map[string]any{}
		for _, r := range active {
			hasHosts := len(keys.MCPHosts(r.URL, mergeUniqueStrings(r.KeyHosts, named[r.Name]))) > 0
			col[r.Name] = renderSharedMCPEntry(a.MCP.Fields, r, secsByName[r.Name], hasHosts, signedIn[r.Name])
		}
		doc := map[string]any{}
		agents.SetMCPField(doc, a.MCP.Key, col)
		data, err := encodeMCPDoc(a.MCP.File, doc)
		if err != nil {
			return nil, nil, fmt.Errorf("adapter %s: encode shared MCP: %w", a.Name, err)
		}
		files = append(files, guestproto.File{Path: a.MCP.File, Mode: 0o600, Data: data, Merge: true})
	}
	return files, names, nil
}

// pushSharedMCP live-syncs shared MCP servers to all running boxes. Each name
// in removed is deleted before merging, and its synced user-layer entry
// (placeholdered as at box start) is restored when no shared server replaces it.
func (s *Server) pushSharedMCP(ctx context.Context, removed ...string) {
	boxes, err := s.store.boxes()
	if err != nil {
		return
	}
	var userMCP map[string][]guestproto.File
	if len(removed) > 0 {
		if userMCP, err = s.userMCPFiles(); err != nil {
			log.Printf("mcp: read synced MCP configs: %v", err)
			return
		}
	}
	set := agents.Builtin()
	for _, b := range boxes {
		if b.State != api.BoxRunning {
			continue
		}
		creds, err := s.store.boxCredentials(b.ID)
		if err != nil {
			continue
		}
		prof := keys.GrantProfile(creds)
		if prof == "" {
			continue
		}
		files, active, err := s.sharedMCPFiles(prof, b.Environment, set)
		if err != nil || (len(files) == 0 && len(removed) == 0) {
			continue
		}
		w, err := s.worker(b.Worker)
		if err != nil {
			continue
		}
		if len(removed) > 0 {
			var loginFiles []guestproto.File
			if len(userMCP) > 0 && s.proxied(ctx, w, b.ID) {
				loginFiles, _ = s.boxFiles(creds)
			}
			byPath := make(map[string]guestproto.File, len(files))
			for _, f := range files {
				byPath[f.Path] = f
			}
			files = files[:0]
			for _, a := range set.Sorted() {
				if a.MCP == nil {
					continue
				}
				f, ok := byPath[a.MCP.File]
				if !ok {
					f = guestproto.File{Path: a.MCP.File, Mode: 0o600, Merge: true}
				}
				doc, col := mcpDoc(a, f)
				if doc == nil {
					doc = map[string]any{}
				}
				prefix := strings.Split(a.MCP.Key, ".")
				restored := false
				for _, name := range removed {
					f.Delete = append(f.Delete, append(slices.Clone(prefix), name))
					if active[name] {
						continue
					}
					if entry := syncedMCPEntry(a, name, userMCP[a.Name], loginFiles); entry != nil {
						if col == nil {
							col = map[string]any{}
							agents.SetMCPField(doc, a.MCP.Key, col)
						}
						col[name] = entry
						restored = true
					}
				}
				if restored || len(f.Data) == 0 {
					if data, err := encodeMCPDoc(f.Path, doc); err == nil {
						f.Data = data
					}
				}
				files = append(files, f)
			}
		}
		if err := rpc.Call(ctx, w.sess, api.BoxFiles, api.FilesParams{ID: b.ID, Files: guestproto.Files{Files: files}}, nil); err != nil {
			log.Printf("mcp: live sync to %s: %v", b.ID, err)
		}
	}
}

// parseFoundServer extracts an MCPFoundServer from a synced agent config entry
// using the adapter's MCPFields. It never reads or returns secret values.
func parseFoundServer(a *agents.Adapter, filePath, name string, cfg map[string]any, sealed map[string]any) (api.MCPFoundServer, bool) {
	fields := a.MCP.Fields
	urlKey := cmp.Or(fields.URL, "url")
	headersKey := cmp.Or(fields.Headers, "headers")
	envKey := cmp.Or(fields.Env, "env")
	rawURL, _ := cfg[urlKey].(string)
	if rawURL == "" {
		rawURL, _ = cfg["url"].(string)
	}
	var command string
	var args []string
	switch c := cfg["command"].(type) {
	case string:
		command = c
		if list, ok := cfg["args"].([]any); ok {
			for _, item := range list {
				if s, ok := item.(string); ok {
					args = append(args, s)
				}
			}
		}
	case []any:
		for i, item := range c {
			if s, ok := item.(string); ok {
				if i == 0 {
					command = s
				} else {
					args = append(args, s)
				}
			}
		}
	}
	if rawURL == "" && command == "" {
		return api.MCPFoundServer{}, false
	}
	transport := "stdio"
	if rawURL != "" {
		transport = "http"
		if t, _ := cfg[fields.Type].(string); strings.EqualFold(t, "sse") {
			transport = "sse"
		}
	}
	keyNames := func(obj map[string]any, key string) []string {
		m, _ := obj[key].(map[string]any)
		var out []string
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	headerNames := keyNames(sealed, headersKey)
	if len(headerNames) == 0 {
		headerNames = keyNames(cfg, headersKey)
	}
	envNames := keyNames(sealed, envKey)
	if len(envNames) == 0 {
		envNames = keyNames(cfg, envKey)
	}
	hasOAuthBlock := false
	if _, ok := cfg["oauth"]; ok {
		hasOAuthBlock = true
	} else if _, ok := sealed["oauth"]; ok {
		hasOAuthBlock = true
	}
	bearerEnv := ""
	if fields.BearerEnv != "" {
		bearerEnv, _ = cfg[fields.BearerEnv].(string)
	}
	oauth := rawURL != "" && (hasOAuthBlock || (strings.HasPrefix(strings.ToLower(rawURL), "https://") && len(headerNames) == 0 && bearerEnv == ""))
	return api.MCPFoundServer{
		Name:        name,
		Agent:       a.Name,
		File:        filePath,
		Transport:   transport,
		URL:         rawURL,
		Command:     command,
		Args:        args,
		HeaderNames: headerNames,
		EnvNames:    envNames,
		OAuth:       oauth,
	}, true
}

func (s *Server) mcpFoundList(profile, agentFilter string) (api.MCPFoundResult, error) {
	prof, err := s.resolveProfile(profile)
	if err != nil {
		return api.MCPFoundResult{}, err
	}
	l, _, err := s.userLayer()
	if err != nil {
		return api.MCPFoundResult{}, err
	}
	mcpSec, _, err := s.layerSecrets()
	if err != nil {
		return api.MCPFoundResult{}, err
	}
	existing, err := s.sharedMCPRecords(prof)
	if err != nil {
		return api.MCPFoundResult{}, err
	}
	added := map[string]bool{}
	for _, r := range existing {
		added[r.Name] = true
	}
	out := api.MCPFoundResult{Profile: prof, Servers: []api.MCPFoundServer{}}
	set := agents.Builtin()
	for _, a := range set.Sorted() {
		if a.MCP == nil || (agentFilter != "" && a.Name != agentFilter) {
			continue
		}
		for _, f := range l.Files[a.Name] {
			if !a.MCP.Matches(f.Path) {
				continue
			}
			doc, err := userlayer.DecodeConfig(f)
			if err != nil || doc == nil {
				continue
			}
			col, _ := agents.MCPField(doc, agents.MCPServerKey(doc, a.MCP.Key))
			servers, _ := col.(map[string]any)
			var sealedMap map[string]any
			if files := mcpSec[a.Name]; len(files) > 0 {
				if i := fileAt(files, f.Path); i >= 0 {
					sealedMap = mcpServerMap(files[i], a.MCP.Key)
				}
			}
			for _, name := range slices.Sorted(maps.Keys(servers)) {
				cfg, ok := servers[name].(map[string]any)
				if !ok {
					continue
				}
				sec, _ := sealedMap[name].(map[string]any)
				found, ok := parseFoundServer(a, f.Path, name, cfg, sec)
				if !ok {
					continue
				}
				found.Added = added[name]
				out.Servers = append(out.Servers, found)
			}
		}
	}
	return out, nil
}

func (s *Server) mcpPromote(ctx context.Context, p api.MCPPromoteParams) (api.MCPPromoteResult, error) {
	prof, err := s.resolveProfile(p.Profile)
	if err != nil {
		return api.MCPPromoteResult{}, oauthInputError{err}
	}
	set := agents.Builtin()
	a := set[p.Agent]
	if a == nil || a.MCP == nil {
		return api.MCPPromoteResult{}, oauthInputError{fmt.Errorf("agent %q does not support MCP", p.Agent)}
	}
	l, _, err := s.userLayer()
	if err != nil {
		return api.MCPPromoteResult{}, err
	}
	mcpSec, _, err := s.layerSecrets()
	if err != nil {
		return api.MCPPromoteResult{}, err
	}
	var found *api.MCPFoundServer
	var sealedMap map[string]any
	for _, f := range l.Files[a.Name] {
		if !a.MCP.Matches(f.Path) || (p.File != "" && f.Path != p.File) {
			continue
		}
		servers := mcpServerMap(f, a.MCP.Key)
		cfg, ok := servers[p.Name].(map[string]any)
		if !ok {
			continue
		}
		var sec map[string]any
		if files := mcpSec[a.Name]; len(files) > 0 {
			if i := fileAt(files, f.Path); i >= 0 {
				sec, _ = mcpServerMap(files[i], a.MCP.Key)[p.Name].(map[string]any)
			}
		}
		fs, ok := parseFoundServer(a, f.Path, p.Name, cfg, sec)
		if !ok {
			continue
		}
		found = &fs
		sealedMap = sec
		break
	}
	if found == nil {
		return api.MCPPromoteResult{}, oauthInputError{fmt.Errorf("MCP server %q not found in %s config", p.Name, a.Name)}
	}
	headersKey := cmp.Or(a.MCP.Fields.Headers, "headers")
	envKey := cmp.Or(a.MCP.Fields.Env, "env")
	extractMap := func(key string) map[string]string {
		m, ok := sealedMap[key].(map[string]any)
		if !ok || len(m) == 0 {
			return nil
		}
		out := make(map[string]string, len(m))
		for k, v := range m {
			if str, ok := v.(string); ok && str != "" {
				out[k] = str
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	put := api.MCPPutParams{
		Profile:     prof,
		Name:        found.Name,
		Transport:   found.Transport,
		URL:         found.URL,
		Command:     found.Command,
		Args:        found.Args,
		Environment: p.Environment,
	}
	if found.Transport == "stdio" {
		put.Env = extractMap(envKey)
	} else {
		put.Headers = extractMap(headersKey)
	}
	srv, err := s.mcpSharedPut(ctx, put)
	if err != nil {
		return api.MCPPromoteResult{}, err
	}
	return api.MCPPromoteResult{Server: srv, OAuthHint: found.OAuth}, nil
}

// duplicateMCPServers reports shared server names that also appear in one or
// more agents' own synced MCP configs.
func (s *Server) duplicateMCPServers(prof string, set agents.Set, layer api.UserLayer) map[string][]string {
	recs, err := s.sharedMCPRecords(prof)
	if err != nil || len(recs) == 0 {
		return nil
	}
	shared := map[string]bool{}
	for _, r := range recs {
		shared[r.Name] = true
	}
	dups := map[string][]string{}
	for _, a := range set.Sorted() {
		if a.MCP == nil {
			continue
		}
		for _, f := range layer.Files[a.Name] {
			if !a.MCP.Matches(f.Path) {
				continue
			}
			for name := range agents.MCPServers(f.Path, f.Data, a.MCP.Key) {
				if shared[name] && !slices.Contains(dups[name], a.Name) {
					dups[name] = append(dups[name], a.Name)
				}
			}
		}
	}
	if len(dups) == 0 {
		return nil
	}
	return dups
}

func decodeOptional[P any](raw json.RawMessage) (P, error) {
	var p P
	if len(raw) == 0 {
		return p, nil
	}
	return p, rpc.Decode(raw, &p)
}

func (s *Server) mcpListRPC(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	p, err := decodeOptional[api.MCPListParams](raw)
	if err != nil {
		return nil, err
	}
	return s.mcpSharedList(p.Profile, p.Environment)
}

func (s *Server) mcpPutRPC(ctx context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	p, err := decodeOptional[api.MCPPutParams](raw)
	if err != nil {
		return nil, err
	}
	return s.mcpSharedPut(ctx, p)
}

func (s *Server) mcpRmRPC(ctx context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	p, err := decodeOptional[api.MCPRmParams](raw)
	if err != nil {
		return nil, err
	}
	return nil, s.mcpSharedRm(ctx, p.Profile, p.Name)
}

func (s *Server) mcpFoundRPC(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	p, err := decodeOptional[api.MCPFoundParams](raw)
	if err != nil {
		return nil, err
	}
	return s.mcpFoundList(p.Profile, p.Agent)
}

func (s *Server) mcpPromoteRPC(ctx context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
	p, err := decodeOptional[api.MCPPromoteParams](raw)
	if err != nil {
		return nil, err
	}
	return s.mcpPromote(ctx, p)
}
