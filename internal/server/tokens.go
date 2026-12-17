package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/rpc"
)

var validTokenScopes = []string{
	"admin",
	"boxes:read",
	"boxes:write",
	"exec",
	"run",
	"events",
	"logins",
}

var (
	errTokenInvalid = errors.New("invalid api token")
	errTokenExpired = errors.New("api token expired")
)

func normalizeTokenScopes(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{"admin"}, nil
	}
	var out []string
	seen := make(map[string]bool, len(raw))
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !slices.Contains(validTokenScopes, s) {
			return nil, rpc.Errorf(rpc.Invalid, "unknown token scope %q (valid: %s)", s, strings.Join(validTokenScopes, ", "))
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return []string{"admin"}, nil
	}
	return out, nil
}

func normalizeTokenBoxes(raw []string) []string {
	var out []string
	seen := make(map[string]bool, len(raw))
	for _, b := range raw {
		b = strings.TrimSpace(b)
		if b == "" || seen[b] {
			continue
		}
		seen[b] = true
		out = append(out, b)
	}
	return out
}

// normalizeTokenProfiles checks the credential profiles a token is limited to:
// nil is no limit, and stays apart from an empty list, which allows none.
func (s *Server) normalizeTokenProfiles(raw, scopes []string) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	if slices.Contains(scopes, "admin") {
		return nil, rpc.Errorf(rpc.Invalid, "an admin token can't be limited to credential profiles, since it can change them; give it other scopes")
	}
	out := []string{}
	for _, name := range raw {
		if name = strings.TrimSpace(name); name == "" || slices.Contains(out, name) {
			continue
		}
		if _, err := s.resolveProfile(name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, nil
}

func parseTokenTTL(ttl string) (time.Duration, error) {
	ttl = strings.TrimSpace(ttl)
	if ttl == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(ttl)
	if err != nil {
		d, err = config.ParseDuration(ttl)
		if err != nil {
			return 0, rpc.Errorf(rpc.Invalid, "invalid ttl %q: %w", ttl, err)
		}
	}
	if d <= 0 {
		return 0, rpc.Errorf(rpc.Invalid, "ttl must be positive, got %q", ttl)
	}
	return d, nil
}

func (s *Server) normalizeTokenProject(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", nil
	}
	if proj, err := s.store.project(p); err == nil {
		return proj.ID, nil
	}
	if proj, err := s.store.projectBySlug(p); err == nil {
		return proj.ID, nil
	}
	if norm, err := normalizeProjectRepo(p); err == nil {
		return norm, nil
	}
	return "", rpc.Errorf(rpc.Invalid, "unknown project %q (pass a registered project slug or host/owner/repo)", p)
}

func (s *Server) resolveProjectRef(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if proj, err := s.store.project(p); err == nil {
		return proj.ID
	}
	if proj, err := s.store.projectBySlug(p); err == nil {
		return proj.ID
	}
	if norm, err := normalizeProjectRepo(p); err == nil {
		return norm
	}
	return p
}

func (s *Server) createToken(p api.TokenCreateParams) (api.TokenCreateResult, error) {
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return api.TokenCreateResult{}, rpc.Errorf(rpc.Invalid, "token name is required")
	}
	scopes, err := normalizeTokenScopes(p.Scopes)
	if err != nil {
		return api.TokenCreateResult{}, err
	}
	boxes := normalizeTokenBoxes(p.Boxes)
	project, err := s.normalizeTokenProject(p.Project)
	if err != nil {
		return api.TokenCreateResult{}, err
	}
	ttl, err := parseTokenTTL(p.TTL)
	if err != nil {
		return api.TokenCreateResult{}, err
	}
	// Held until the token is stored, so a profile on its list can't be renamed
	// or deleted in between.
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	profiles, err := s.normalizeTokenProfiles(p.Profiles, scopes)
	if err != nil {
		return api.TokenCreateResult{}, err
	}

	now := time.Now().UTC().Truncate(time.Second)
	tok := api.APIToken{
		ID:       "tok_" + randomHex(6),
		Name:     name,
		Scopes:   scopes,
		Boxes:    boxes,
		Project:  project,
		Profiles: profiles,
		Created:  now,
	}
	if ttl > 0 {
		exp := now.Add(ttl)
		tok.Expires = &exp
	}
	secret := "ht_" + randomHex(16)
	hash := hashSecret(secret)

	if err := s.store.createAPIToken(tok, hash); err != nil {
		return api.TokenCreateResult{}, err
	}
	return api.TokenCreateResult{Token: tok, Secret: secret}, nil
}

func (s *Server) createSessionToken(name string, ttl time.Duration) (api.TokenCreateResult, error) {
	now := time.Now().UTC().Truncate(time.Second)
	exp := now.Add(ttl)
	tok := api.APIToken{
		ID:      "tok_" + randomHex(6),
		Name:    name,
		Scopes:  []string{"admin"},
		Session: true,
		Created: now,
		Expires: &exp,
	}
	secret := "ht_" + randomHex(16)
	hash := hashSecret(secret)
	if err := s.store.createAPIToken(tok, hash); err != nil {
		return api.TokenCreateResult{}, err
	}
	return api.TokenCreateResult{Token: tok, Secret: secret}, nil
}

func (s *Server) tokenCreate(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.TokenCreateParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.createToken(p)
}

func (s *Server) tokenList(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	toks, err := s.store.listAPITokens()
	if err != nil {
		return nil, err
	}
	if toks == nil {
		toks = []api.APIToken{}
	}
	return toks, nil
}

func (s *Server) tokenRm(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.IDParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		return nil, rpc.Errorf(rpc.Invalid, "token id is required")
	}
	return nil, s.store.deleteAPIToken(id)
}

func (s *Server) authenticateToken(secret string) (*api.APIToken, error) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return nil, errTokenInvalid
	}
	tok, err := s.store.lookupAPITokenByHash(hashSecret(secret))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if tok.Expires != nil && now.After(*tok.Expires) {
		return nil, errTokenExpired
	}
	s.store.touchAPIToken(tok.ID, now)
	return tok, nil
}

func (s *store) createAPIToken(tok api.APIToken, hash string) error {
	scopesJSON, err := json.Marshal(tok.Scopes)
	if err != nil {
		return err
	}
	boxes := tok.Boxes
	if boxes == nil {
		boxes = []string{}
	}
	boxesJSON, err := json.Marshal(boxes)
	if err != nil {
		return err
	}
	profiles := "" // no list
	if tok.Profiles != nil {
		data, err := json.Marshal(tok.Profiles)
		if err != nil {
			return err
		}
		profiles = string(data)
	}
	var expires sql.NullTime
	if tok.Expires != nil {
		expires = sql.NullTime{Time: tok.Expires.UTC(), Valid: true}
	}
	var sessInt int
	if tok.Session {
		sessInt = 1
	}
	_, err = s.exec(
		`INSERT INTO api_tokens (id, name, hash, scopes, boxes, project, profiles, created, expires, session) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		tok.ID, tok.Name, hash, string(scopesJSON), string(boxesJSON), tok.Project, profiles, tok.Created.UTC(), expires, sessInt,
	)
	return err
}

func scanAPIToken(row rowScanner) (api.APIToken, error) {
	var tok api.APIToken
	var scopesRaw, boxesRaw, profilesRaw string
	var expires, lastUsed sql.NullTime
	var sessInt int
	if err := row.Scan(&tok.ID, &tok.Name, &scopesRaw, &boxesRaw, &tok.Project, &profilesRaw, &tok.Created, &expires, &lastUsed, &sessInt); err != nil {
		return tok, err
	}
	tok.Session = sessInt != 0
	if scopesRaw != "" {
		_ = json.Unmarshal([]byte(scopesRaw), &tok.Scopes)
	}
	if boxesRaw != "" {
		_ = json.Unmarshal([]byte(boxesRaw), &tok.Boxes)
	}
	if len(tok.Boxes) == 0 {
		tok.Boxes = nil
	}
	if profilesRaw != "" {
		// A list that can't be read must not become no limit.
		if err := json.Unmarshal([]byte(profilesRaw), &tok.Profiles); err != nil {
			return tok, err
		}
	}
	if expires.Valid {
		t := expires.Time.UTC()
		tok.Expires = &t
	}
	if lastUsed.Valid {
		t := lastUsed.Time.UTC()
		tok.LastUsed = &t
	}
	return tok, nil
}

func (s *store) listAPITokens() ([]api.APIToken, error) {
	return queryAll(s.db, `SELECT id, name, scopes, boxes, project, profiles, created, expires, last_used, session FROM api_tokens ORDER BY created, id`,
		func(rows *sql.Rows) (api.APIToken, error) {
			return scanAPIToken(rows)
		})
}

func (s *store) deleteAPIToken(id string) error {
	res, err := s.exec(`DELETE FROM api_tokens WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return rpc.Errorf(rpc.NotFound, "no token %q", id)
	}
	return nil
}

func (s *store) lookupAPITokenByHash(hash string) (*api.APIToken, error) {
	tok, err := scanAPIToken(s.db.QueryRow(
		`SELECT id, name, scopes, boxes, project, profiles, created, expires, last_used, session FROM api_tokens WHERE hash = ?`, hash,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	return &tok, nil
}

// tokenAllowsProfile reports whether the credential profiles a token is limited
// to include profile now.
func (s *store) tokenAllowsProfile(id, profile string) (bool, error) {
	var raw string
	err := s.db.QueryRow(`SELECT profiles FROM api_tokens WHERE id = ?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var profiles []string
	err = json.Unmarshal([]byte(raw), &profiles)
	return slices.Contains(profiles, profile), err
}

func (s *store) touchAPIToken(id string, at time.Time) {
	_, _ = s.db.Exec(`UPDATE api_tokens SET last_used = ? WHERE id = ?`, at.UTC(), id)
}
