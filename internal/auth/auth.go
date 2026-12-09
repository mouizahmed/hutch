// Package auth implements Hutch's host-side OAuth 2.0/2.1 broker (RFC 8628
// Device Authorization Grant and RFC 7636 PKCE), token expiry/health inspection,
// and loopback callback validation. Real tokens stay on the lead and never enter
// boxes during login.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultHTTPTimeout bounds individual OAuth endpoint requests.
const DefaultHTTPTimeout = 20 * time.Second

// Token is the result of a host-side OAuth flow.
type Token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	IDToken      string    `json:"id_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	// Raw is the token response as the provider sent it, for providers that
	// return account details alongside the tokens. Never stored as is.
	Raw json.RawMessage `json:"-"`
}

// DeviceConfig configures an RFC 8628 Device Authorization Grant.
type DeviceConfig struct {
	ClientID    string
	DeviceURL   string
	TokenURL    string
	Scope       string
	ExtraParams map[string]string
	HTTPClient  *http.Client
}

// DeviceSession is an active RFC 8628 device authorization waiting for approval.
type DeviceSession struct {
	DeviceCode              string    `json:"device_code"`
	UserCode                string    `json:"user_code"`
	VerificationURI         string    `json:"verification_uri"`
	VerificationURIComplete string    `json:"verification_uri_complete,omitempty"`
	ExpiresAt               time.Time `json:"expires_at"`
	Interval                time.Duration
}

// PKCEConfig configures an RFC 7636 Authorization Code + PKCE flow.
type PKCEConfig struct {
	ClientID    string
	AuthURL     string
	TokenURL    string
	RedirectURI string
	Scope       string
	ExtraParams map[string]string
	// JSONBody sends the code exchange as JSON, with the state, as some
	// providers (Anthropic) expect, instead of a form.
	JSONBody   bool
	HTTPClient *http.Client
}

// PKCESession holds cryptographic state for an in-flight PKCE authorization.
type PKCESession struct {
	State        string    `json:"state"`
	Verifier     string    `json:"verifier"`
	Challenge    string    `json:"challenge"`
	AuthorizeURL string    `json:"authorize_url"`
	RedirectURI  string    `json:"redirect_uri"`
	ExpiresAt    time.Time `json:"expires_at"`
}

func httpClient(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return &http.Client{Timeout: DefaultHTTPTimeout}
}

func randomURLSafe(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// StartDevice initiates an RFC 8628 device authorization session.
func StartDevice(ctx context.Context, cfg DeviceConfig) (*DeviceSession, error) {
	if cfg.ClientID == "" || cfg.DeviceURL == "" || cfg.TokenURL == "" {
		return nil, errors.New("device flow requires client_id, device_url, and token_url")
	}
	form := url.Values{"client_id": {cfg.ClientID}}
	if cfg.Scope != "" {
		form.Set("scope", cfg.Scope)
	}
	for k, v := range cfg.ExtraParams {
		form.Set(k, v)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.DeviceURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient(cfg.HTTPClient).Do(req)
	if err != nil {
		return nil, fmt.Errorf("device authorization request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("device authorization failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var res struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
		Error                   string `json:"error"`
		ErrorDescription        string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, fmt.Errorf("parse device response: %w", err)
	}
	if res.Error != "" {
		return nil, fmt.Errorf("device authorization: %s: %s", res.Error, res.ErrorDescription)
	}
	if res.DeviceCode == "" || res.UserCode == "" || res.VerificationURI == "" {
		return nil, errors.New("device authorization response missing required fields")
	}
	expiresIn := res.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 900
	}
	interval := time.Duration(res.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	return &DeviceSession{
		DeviceCode:              res.DeviceCode,
		UserCode:                res.UserCode,
		VerificationURI:         res.VerificationURI,
		VerificationURIComplete: res.VerificationURIComplete,
		ExpiresAt:               time.Now().UTC().Add(time.Duration(expiresIn) * time.Second),
		Interval:                interval,
	}, nil
}

// PollDevice polls the token endpoint until the user approves, denies, the
// device code expires, or ctx is cancelled.
func PollDevice(ctx context.Context, cfg DeviceConfig, sess *DeviceSession) (*Token, error) {
	if sess == nil || sess.DeviceCode == "" {
		return nil, errors.New("missing device session")
	}
	interval := sess.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	client := httpClient(cfg.HTTPClient)
	for {
		if !sess.ExpiresAt.IsZero() && time.Now().UTC().After(sess.ExpiresAt) {
			return nil, errors.New("device code expired before approval")
		}
		tok, errCode, errDesc, err := pollDeviceOnce(ctx, client, cfg, sess.DeviceCode)
		if err != nil {
			return nil, err
		}
		if tok != nil {
			return tok, nil
		}
		switch errCode {
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		case "expired_token":
			return nil, errors.New("device code expired before approval")
		case "access_denied":
			return nil, errors.New("authorization was denied by the user")
		default:
			if errDesc != "" {
				return nil, fmt.Errorf("oauth device error (%s): %s", errCode, errDesc)
			}
			return nil, fmt.Errorf("oauth device error: %s", errCode)
		}
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

func pollDeviceOnce(ctx context.Context, client *http.Client, cfg DeviceConfig, deviceCode string) (tok *Token, errCode, errDesc string, err error) {
	form := url.Values{
		"client_id":   {cfg.ClientID},
		"device_code": {deviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", fmt.Errorf("device token poll: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, "", "", err
	}
	var payload struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		IDToken          string `json:"id_token"`
		TokenType        string `json:"token_type"`
		Scope            string `json:"scope"`
		ExpiresIn        int    `json:"expires_in"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, "", "", fmt.Errorf("parse device token response (%d): %w", resp.StatusCode, err)
	}
	if payload.Error != "" {
		return nil, payload.Error, payload.ErrorDescription, nil
	}
	if resp.StatusCode != http.StatusOK || payload.AccessToken == "" {
		return nil, "", "", fmt.Errorf("device token endpoint returned %d without access_token", resp.StatusCode)
	}
	t := &Token{
		AccessToken:  payload.AccessToken,
		RefreshToken: payload.RefreshToken,
		IDToken:      payload.IDToken,
		TokenType:    payload.TokenType,
		Scope:        payload.Scope,
	}
	if payload.ExpiresIn > 0 {
		t.ExpiresAt = time.Now().UTC().Add(time.Duration(payload.ExpiresIn) * time.Second)
	} else if exp, ok := JWTExpiry(payload.AccessToken); ok {
		t.ExpiresAt = exp
	}
	return t, "", "", nil
}

// StartPKCE generates cryptographic state and an S256 PKCE verifier/challenge,
// returning the authorization URL to open in a browser.
func StartPKCE(cfg PKCEConfig) (*PKCESession, error) {
	if cfg.ClientID == "" || cfg.AuthURL == "" || cfg.TokenURL == "" {
		return nil, errors.New("pkce flow requires client_id, auth_url, and token_url")
	}
	u, err := url.Parse(cfg.AuthURL)
	if err != nil || u.Scheme != "https" && u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" {
		return nil, fmt.Errorf("invalid auth_url %q", cfg.AuthURL)
	}
	state, err := randomURLSafe(32)
	if err != nil {
		return nil, err
	}
	verifier, err := randomURLSafe(32)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", cfg.ClientID)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	if cfg.RedirectURI != "" {
		q.Set("redirect_uri", cfg.RedirectURI)
	}
	if cfg.Scope != "" {
		q.Set("scope", cfg.Scope)
	}
	for k, v := range cfg.ExtraParams {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return &PKCESession{
		State:        state,
		Verifier:     verifier,
		Challenge:    challenge,
		AuthorizeURL: u.String(),
		RedirectURI:  cfg.RedirectURI,
		ExpiresAt:    time.Now().UTC().Add(15 * time.Minute),
	}, nil
}

// ParseCallbackURL extracts an authorization code from either a pasted full
// redirect URL (validating OAuth error and constant-time state) or a bare code.
func ParseCallbackURL(input, expectedState string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", errors.New("empty authorization callback or code")
	}
	if strings.Contains(input, "://") || strings.Contains(input, "?") {
		u, err := url.Parse(input)
		if err != nil {
			return "", fmt.Errorf("invalid callback URL: %w", err)
		}
		q := u.Query()
		if e := q.Get("error"); e != "" {
			if desc := q.Get("error_description"); desc != "" {
				return "", fmt.Errorf("authorization failed (%s): %s", e, desc)
			}
			return "", fmt.Errorf("authorization failed: %s", e)
		}
		gotState := q.Get("state")
		if expectedState != "" && subtle.ConstantTimeCompare([]byte(gotState), []byte(expectedState)) != 1 {
			return "", errors.New("oauth state mismatch")
		}
		code := q.Get("code")
		if code == "" {
			return "", errors.New("callback URL is missing code parameter")
		}
		return code, nil
	}
	// Bare code paste (e.g. Anthropic code#state or plain code).
	if code, state, ok := strings.Cut(input, "#"); ok {
		if expectedState != "" && subtle.ConstantTimeCompare([]byte(state), []byte(expectedState)) != 1 {
			return "", errors.New("oauth state mismatch")
		}
		input = code
	}
	if strings.ContainsAny(input, " \t\r\n") {
		return "", errors.New("authorization code contains whitespace")
	}
	return input, nil
}

// ExchangePKCE exchanges an authorization code and PKCE verifier for a token.
func ExchangePKCE(ctx context.Context, cfg PKCEConfig, sess *PKCESession, code string) (*Token, error) {
	if sess == nil || sess.Verifier == "" {
		return nil, errors.New("missing pkce session")
	}
	if !sess.ExpiresAt.IsZero() && time.Now().UTC().After(sess.ExpiresAt) {
		return nil, errors.New("pkce authorization session expired")
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {cfg.ClientID},
		"code":          {code},
		"code_verifier": {sess.Verifier},
	}
	if sess.RedirectURI != "" {
		form.Set("redirect_uri", sess.RedirectURI)
	}
	reqBody, contentType := form.Encode(), "application/x-www-form-urlencoded"
	if cfg.JSONBody {
		m := map[string]string{"state": sess.State}
		for k := range form {
			m[k] = form.Get(k)
		}
		b, _ := json.Marshal(m)
		reqBody, contentType = string(b), "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.TokenURL, strings.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient(cfg.HTTPClient).Do(req)
	if err != nil {
		return nil, fmt.Errorf("token exchange: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	var payload struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		IDToken          string `json:"id_token"`
		TokenType        string `json:"token_type"`
		Scope            string `json:"scope"`
		ExpiresIn        int    `json:"expires_in"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("parse token response (%d): %w", resp.StatusCode, err)
	}
	if payload.Error != "" {
		return nil, fmt.Errorf("token exchange (%s): %s", payload.Error, payload.ErrorDescription)
	}
	if resp.StatusCode != http.StatusOK || payload.AccessToken == "" {
		return nil, fmt.Errorf("token exchange failed (%d)", resp.StatusCode)
	}
	t := &Token{
		AccessToken:  payload.AccessToken,
		RefreshToken: payload.RefreshToken,
		IDToken:      payload.IDToken,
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

// JWTExpiry extracts the standard "exp" claim from a JWT payload without
// verifying the signature. Returns false for non-JWTs or tokens without exp.
func JWTExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(b, &claims); err != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0).UTC(), true
}

// HealthState classifies the current validity of a stored credential.
const (
	HealthValid    = "valid"
	HealthExpiring = "expiring"
	HealthExpired  = "expired"
	HealthRevoked  = "revoked"
	HealthAPIKey   = "api_key"
	HealthMissing  = "missing"
)

// EvaluateHealth computes the health status of a credential at now.
func EvaluateHealth(kind string, expiresAt time.Time, revoked bool, now time.Time, expiringLead time.Duration) string {
	if revoked {
		return HealthRevoked
	}
	if kind == "api_key" || kind == "provider" {
		return HealthAPIKey
	}
	if expiresAt.IsZero() {
		return HealthValid
	}
	if !expiresAt.After(now) {
		return HealthExpired
	}
	if expiringLead > 0 && expiresAt.Sub(now) <= expiringLead {
		return HealthExpiring
	}
	return HealthValid
}

// ValidateRedirectLoopback validates a pasted OAuth callback URL before
// replaying it into a login box's loopback port via BoxDial. Only http URLs
// targeting localhost/127.0.0.1 with an explicit valid port and safe request URI
// are accepted.
func ValidateRedirectLoopback(rawURL string) (port int, requestURI string, hostHeader string, err error) {
	rawURL = strings.TrimSpace(rawURL)
	if strings.ContainsAny(rawURL, "\r\n") {
		return 0, "", "", errors.New("callback URL contains control characters")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, "", "", fmt.Errorf("invalid callback URL: %w", err)
	}
	if u.Scheme != "http" {
		return 0, "", "", fmt.Errorf("callback URL must use http://localhost:<port>, got %q", u.Scheme)
	}
	h, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		return 0, "", "", errors.New("callback URL must include an explicit loopback port")
	}
	if !strings.EqualFold(h, "localhost") && h != "127.0.0.1" && h != "::1" {
		return 0, "", "", fmt.Errorf("callback host %q is not loopback", h)
	}
	port, err = strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return 0, "", "", fmt.Errorf("invalid callback port %q", portStr)
	}
	reqURI := u.RequestURI()
	if strings.ContainsAny(reqURI, "\r\n ") {
		return 0, "", "", errors.New("callback URI contains unsafe characters")
	}
	return port, reqURI, u.Host, nil
}
