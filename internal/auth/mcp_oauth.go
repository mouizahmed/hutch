package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ErrInvalidGrant is returned when an authorization server rejects a refresh
// token outright (OAuth error "invalid_grant").
var ErrInvalidGrant = errors.New("invalid_grant")

// ErrInvalidRedirectURI is returned when dynamic client registration refuses
// the redirect URI (RFC 7591 "invalid_redirect_uri").
var ErrInvalidRedirectURI = errors.New("invalid_redirect_uri")

// ProtectedResourceMetadata is the subset of RFC 9728 metadata Hutch uses.
type ProtectedResourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

// AuthServerMetadata is the subset of RFC 8414 / OIDC discovery metadata Hutch uses.
type AuthServerMetadata struct {
	Issuer                        string   `json:"issuer"`
	AuthorizationEndpoint         string   `json:"authorization_endpoint"`
	TokenEndpoint                 string   `json:"token_endpoint"`
	RegistrationEndpoint          string   `json:"registration_endpoint"`
	RevocationEndpoint            string   `json:"revocation_endpoint"`
	ScopesSupported               []string `json:"scopes_supported"`
	TokenEndpointAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
	CodeChallengeMethodsSupported []string `json:"code_challenge_methods_supported"`
}

// RegisteredClient is the result of RFC 7591 dynamic client registration.
type RegisteredClient struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	AuthMethod   string `json:"token_endpoint_auth_method,omitempty"`
}

func checkMCPURL(raw, label string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || (u.Scheme != "https" && u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") || u.Hostname() == "" {
		return nil, fmt.Errorf("%s %q must be an https:// URL", label, raw)
	}
	return u, nil
}

func wellKnownCandidates(u *url.URL, suffixes ...string) []string {
	origin, path := u.Scheme+"://"+u.Host, strings.TrimRight(u.Path, "/")
	var out []string
	for _, s := range suffixes {
		if path != "" {
			out = append(out, origin+"/.well-known/"+s+path)
		}
		out = append(out, origin+"/.well-known/"+s)
	}
	return out
}

func fetchMetadata[T any](ctx context.Context, client *http.Client, candidates []string, ok func(*T) bool) (*T, error) {
	var lastErr error
	for _, c := range candidates {
		var v T
		if err := getJSON(ctx, client, c, &v); err == nil && ok(&v) {
			return &v, nil
		} else {
			lastErr = err
		}
	}
	return nil, lastErr
}

// DiscoverMCPMetadata resolves RFC 9728 protected-resource metadata and RFC 8414
// authorization-server metadata for an MCP server URL.
func DiscoverMCPMetadata(ctx context.Context, client *http.Client, endpointURL string) (*ProtectedResourceMetadata, *AuthServerMetadata, error) {
	u, err := checkMCPURL(endpointURL, "MCP server URL")
	if err != nil {
		return nil, nil, err
	}
	prm, err := fetchMetadata(ctx, client, wellKnownCandidates(u, "oauth-protected-resource"), func(p *ProtectedResourceMetadata) bool {
		return p.Resource != "" || len(p.AuthorizationServers) > 0
	})
	if err != nil {
		return nil, nil, fmt.Errorf("no OAuth protected-resource metadata found for %s: %w", endpointURL, err)
	}
	if prm.Resource == "" {
		prm.Resource = endpointURL
	}
	if len(prm.AuthorizationServers) == 0 {
		return nil, nil, fmt.Errorf("protected-resource metadata for %s lists no authorization_servers", endpointURL)
	}
	asURL, err := checkMCPURL(prm.AuthorizationServers[0], "authorization server URL")
	if err != nil {
		return nil, nil, err
	}
	asm, err := fetchMetadata(ctx, client, wellKnownCandidates(asURL, "oauth-authorization-server", "openid-configuration"), func(a *AuthServerMetadata) bool {
		return a.AuthorizationEndpoint != "" && a.TokenEndpoint != ""
	})
	if err != nil {
		return nil, nil, fmt.Errorf("no OAuth authorization-server metadata found for %s: %w", prm.AuthorizationServers[0], err)
	}
	return prm, asm, nil
}

// RegisterOAuthClient performs RFC 7591 dynamic client registration.
func RegisterOAuthClient(ctx context.Context, client *http.Client, registrationURL, redirectURI string) (*RegisteredClient, error) {
	if registrationURL == "" {
		return nil, errors.New("authorization server does not advertise a registration_endpoint; pass --client-id")
	}
	payload := map[string]any{
		"client_name":                "Hutch",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, registrationURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient(client).Do(req)
	if err != nil {
		return nil, fmt.Errorf("dynamic client registration: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		if strings.Contains(string(data), "invalid_redirect_uri") {
			return nil, fmt.Errorf("%w: dynamic client registration refused %s", ErrInvalidRedirectURI, redirectURI)
		}
		return nil, fmt.Errorf("dynamic client registration failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var reg RegisteredClient
	if err := json.Unmarshal(data, &reg); err != nil {
		return nil, fmt.Errorf("parse registration response: %w", err)
	}
	if reg.ClientID == "" {
		return nil, errors.New("registration response missing client_id")
	}
	if reg.AuthMethod == "" {
		if reg.ClientSecret != "" {
			reg.AuthMethod = "client_secret_post"
		} else {
			reg.AuthMethod = "none"
		}
	}
	return &reg, nil
}

// RefreshMCPToken refreshes an OAuth access token with the RFC 8707 resource
// parameter and optional client_secret_basic / client_secret_post auth.
func RefreshMCPToken(ctx context.Context, client *http.Client, tokenURL, refreshToken, clientID, clientSecret, authMethod, resource string) (*Token, error) {
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}
	if resource != "" {
		form.Set("resource", resource)
	}
	status, body, err := doFormPOST(ctx, client, tokenURL, form, clientID, clientSecret, authMethod)
	if err != nil {
		return nil, fmt.Errorf("token refresh: %w", err)
	}
	return parseTokenResponse(status, body, "token refresh")
}

// RevokeOAuthToken performs a best-effort RFC 7009 token revocation.
func RevokeOAuthToken(ctx context.Context, client *http.Client, revocationURL, token, tokenTypeHint, clientID, clientSecret, authMethod string) error {
	if revocationURL == "" || token == "" {
		return nil
	}
	form := url.Values{"token": {token}}
	if tokenTypeHint != "" {
		form.Set("token_type_hint", tokenTypeHint)
	}
	status, _, err := doFormPOST(ctx, client, revocationURL, form, clientID, clientSecret, authMethod)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("revocation returned %d", status)
	}
	return nil
}

func getJSON(ctx context.Context, client *http.Client, rawURL string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient(client).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s returned %d", rawURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, dst)
}
