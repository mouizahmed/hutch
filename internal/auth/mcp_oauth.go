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
	"time"
)

// ErrInvalidGrant is returned when an authorization server rejects a refresh
// token outright (OAuth error "invalid_grant").
var ErrInvalidGrant = errors.New("invalid_grant")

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

// DiscoverMCPMetadata resolves RFC 9728 protected-resource metadata and RFC 8414
// authorization-server metadata for an MCP server URL.
func DiscoverMCPMetadata(ctx context.Context, client *http.Client, endpointURL string) (*ProtectedResourceMetadata, *AuthServerMetadata, error) {
	u, err := url.Parse(strings.TrimSpace(endpointURL))
	if err != nil || (u.Scheme != "https" && u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") || u.Hostname() == "" {
		return nil, nil, fmt.Errorf("MCP server URL %q must be an https:// URL", endpointURL)
	}
	origin := u.Scheme + "://" + u.Host
	path := strings.TrimRight(u.Path, "/")
	var prmCandidates []string
	if path != "" {
		prmCandidates = append(prmCandidates, origin+"/.well-known/oauth-protected-resource"+path)
	}
	prmCandidates = append(prmCandidates, origin+"/.well-known/oauth-protected-resource")

	var prm ProtectedResourceMetadata
	var foundPRM bool
	var lastErr error
	for _, c := range prmCandidates {
		if err := getJSON(ctx, client, c, &prm); err == nil && (prm.Resource != "" || len(prm.AuthorizationServers) > 0) {
			foundPRM = true
			break
		} else {
			lastErr = err
		}
	}
	if !foundPRM {
		return nil, nil, fmt.Errorf("no OAuth protected-resource metadata found for %s: %w", endpointURL, lastErr)
	}
	if prm.Resource == "" {
		prm.Resource = endpointURL
	}
	if len(prm.AuthorizationServers) == 0 {
		return nil, nil, fmt.Errorf("protected-resource metadata for %s lists no authorization_servers", endpointURL)
	}
	asURL, err := url.Parse(strings.TrimRight(prm.AuthorizationServers[0], "/"))
	if err != nil || (asURL.Scheme != "https" && asURL.Hostname() != "127.0.0.1" && asURL.Hostname() != "localhost") || asURL.Hostname() == "" {
		return nil, nil, fmt.Errorf("invalid authorization server URL %q", prm.AuthorizationServers[0])
	}
	asOrigin := asURL.Scheme + "://" + asURL.Host
	asPath := strings.TrimRight(asURL.Path, "/")
	var asCandidates []string
	if asPath != "" {
		asCandidates = append(asCandidates,
			asOrigin+"/.well-known/oauth-authorization-server"+asPath,
			asOrigin+asPath+"/.well-known/oauth-authorization-server",
			asOrigin+"/.well-known/openid-configuration"+asPath,
			asOrigin+asPath+"/.well-known/openid-configuration",
		)
	} else {
		asCandidates = append(asCandidates,
			asOrigin+"/.well-known/oauth-authorization-server",
			asOrigin+"/.well-known/openid-configuration",
		)
	}
	var asm AuthServerMetadata
	var foundASM bool
	for _, c := range asCandidates {
		if err := getJSON(ctx, client, c, &asm); err == nil && asm.AuthorizationEndpoint != "" && asm.TokenEndpoint != "" {
			foundASM = true
			break
		} else {
			lastErr = err
		}
	}
	if !foundASM {
		return nil, nil, fmt.Errorf("no OAuth authorization-server metadata found for %s: %w", prm.AuthorizationServers[0], lastErr)
	}
	return &prm, &asm, nil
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
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}
	if resource != "" {
		form.Set("resource", resource)
	}
	if clientID != "" && (authMethod != "client_secret_basic" || clientSecret == "") {
		form.Set("client_id", clientID)
	}
	if clientSecret != "" && authMethod != "client_secret_basic" {
		form.Set("client_secret", clientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if clientSecret != "" && authMethod == "client_secret_basic" {
		req.SetBasicAuth(clientID, clientSecret)
	}
	resp, err := httpClient(client).Do(req)
	if err != nil {
		return nil, fmt.Errorf("token refresh: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	var payload struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		TokenType        string `json:"token_type"`
		Scope            string `json:"scope"`
		ExpiresIn        int    `json:"expires_in"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &payload)
	if payload.Error == "invalid_grant" || bytes.Contains(body, []byte(`"invalid_grant"`)) {
		if payload.ErrorDescription != "" {
			return nil, fmt.Errorf("%w: %s", ErrInvalidGrant, payload.ErrorDescription)
		}
		return nil, ErrInvalidGrant
	}
	if payload.Error != "" {
		return nil, fmt.Errorf("token refresh (%s): %s", payload.Error, payload.ErrorDescription)
	}
	if resp.StatusCode != http.StatusOK || payload.AccessToken == "" {
		return nil, fmt.Errorf("token refresh failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	t := &Token{
		AccessToken:  payload.AccessToken,
		RefreshToken: payload.RefreshToken,
		TokenType:    payload.TokenType,
		Scope:        payload.Scope,
		Raw:          json.RawMessage(body),
	}
	if payload.ExpiresIn > 0 {
		t.ExpiresAt = time.Now().UTC().Add(time.Duration(payload.ExpiresIn) * time.Second)
	} else if exp, ok := JWTExpiry(payload.AccessToken); ok {
		t.ExpiresAt = exp
	}
	return t, nil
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
	if clientID != "" && (authMethod != "client_secret_basic" || clientSecret == "") {
		form.Set("client_id", clientID)
	}
	if clientSecret != "" && authMethod != "client_secret_basic" {
		form.Set("client_secret", clientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, revocationURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if clientSecret != "" && authMethod == "client_secret_basic" {
		req.SetBasicAuth(clientID, clientSecret)
	}
	resp, err := httpClient(client).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("revocation returned %d", resp.StatusCode)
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
