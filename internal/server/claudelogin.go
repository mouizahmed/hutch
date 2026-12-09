package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

// claudeProfileURL is where Claude Code reads the account and plan behind a
// login; hutchd reads it once when it logs Claude in itself.
var claudeProfileURL = "https://api.anthropic.com/api/oauth/profile"

// claudeLoginFiles are the files `claude auth login` leaves, built from a
// token hutchd got itself: the tokens under claudeAiOauth in
// ~/.claude/.credentials.json and the account under oauthAccount in
// ~/.claude.json, each merged into its file like a captured login. Account
// details come from the token response and, when it answers, Anthropic's
// profile; Claude Code fills in anything missing on its own.
func (s *Server) claudeLoginFiles(ctx context.Context, tok *auth.Token) ([]guestproto.File, error) {
	if tok.AccessToken == "" || tok.RefreshToken == "" {
		return nil, errors.New("the token response from Anthropic has no access or refresh token")
	}
	var resp struct {
		Account struct {
			UUID  string `json:"uuid"`
			Email string `json:"email_address"`
		} `json:"account"`
		Organization struct {
			UUID string `json:"uuid"`
			Name string `json:"name"`
		} `json:"organization"`
	}
	_ = json.Unmarshal(tok.Raw, &resp)
	account, org, fetched := s.claudeProfile(ctx, tok.AccessToken)

	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	first := func(vals ...string) string {
		for _, v := range vals {
			if v != "" {
				return v
			}
		}
		return ""
	}
	accountUUID := first(str(account, "uuid"), resp.Account.UUID)
	orgUUID := first(str(org, "uuid"), resp.Organization.UUID)

	creds := map[string]any{
		"accessToken":  tok.AccessToken,
		"refreshToken": tok.RefreshToken,
		"scopes":       strings.Fields(tok.Scope),
	}
	if !tok.ExpiresAt.IsZero() {
		creds["expiresAt"] = tok.ExpiresAt.UnixMilli()
	}
	set := func(m map[string]any, k string, v any) {
		if sv, ok := v.(string); ok && sv == "" || v == nil {
			return
		}
		m[k] = v
	}
	// organization_type is e.g. claude_pro or claude_max; Claude Code calls the plan pro or max.
	set(creds, "subscriptionType", strings.TrimPrefix(str(org, "organization_type"), "claude_"))
	set(creds, "rateLimitTier", str(org, "rate_limit_tier"))
	set(creds, "accountUuid", accountUUID)
	set(creds, "organizationUuid", orgUUID)

	acct := map[string]any{}
	set(acct, "accountUuid", accountUUID)
	set(acct, "emailAddress", first(str(account, "email"), str(account, "email_address"), resp.Account.Email))
	set(acct, "organizationUuid", orgUUID)
	set(acct, "organizationName", first(str(org, "name"), resp.Organization.Name))
	set(acct, "displayName", str(account, "display_name"))
	set(acct, "fullName", str(account, "full_name"))
	set(acct, "accountCreatedAt", str(account, "created_at"))
	set(acct, "organizationType", str(org, "organization_type"))
	set(acct, "billingType", str(org, "billing_type"))
	set(acct, "organizationRateLimitTier", str(org, "rate_limit_tier"))
	set(acct, "subscriptionCreatedAt", str(org, "subscription_created_at"))
	if v, ok := org["has_extra_usage_enabled"].(bool); ok {
		acct["hasExtraUsageEnabled"] = v
	}
	if fetched {
		acct["profileFetchedAt"] = time.Now().UnixMilli()
	}

	credData, _ := json.Marshal(map[string]any{"claudeAiOauth": creds})
	files := []guestproto.File{{Path: "~/.claude/.credentials.json", Mode: 0o600, Data: credData, Merge: true}}
	if accountUUID != "" {
		acctData, _ := json.Marshal(map[string]any{"oauthAccount": acct})
		files = append(files, guestproto.File{Path: "~/.claude.json", Mode: 0o600, Data: acctData, Merge: true})
	}
	return files, nil
}

// claudeProfile reads the account and organization behind an access token.
// It's best effort: a login without them still works, and Claude Code
// fetches its profile itself.
func (s *Server) claudeProfile(ctx context.Context, accessToken string) (account, org map[string]any, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, claudeProfileURL, nil)
	if err != nil {
		return nil, nil, false
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	client := s.authHTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil, nil, false
	}
	var m struct {
		Account      map[string]any `json:"account"`
		Organization map[string]any `json:"organization"`
	}
	if json.Unmarshal(body, &m) != nil || m.Account == nil {
		return nil, nil, false
	}
	return m.Account, m.Organization, true
}
