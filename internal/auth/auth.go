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
	"net/http"
	"net/url"
	"strings"
	"time"
)

const DefaultHTTPTimeout = 20 * time.Second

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

// DeviceConfig configures an RFC 8628 Device Authorization Grant, or with
// API "openai" OpenAI's own device sign-in (Codex's --device-auth).
type DeviceConfig struct {
	ClientID    string
	DeviceURL   string
	TokenURL    string
	Scope       string
	ExtraParams map[string]string
	// API "openai": DeviceURL issues the code, PollURL is polled until the
	// user approves and returns an authorization code with its PKCE verifier,
	// which is exchanged at TokenURL with RedirectURI. The user enters the
	// code at VerificationURI.
	API             string
	PollURL         string
	VerificationURI string
	RedirectURI     string
	HTTPClient      *http.Client
}

type DeviceSession struct {
	DeviceCode              string    `json:"device_code"`
	UserCode                string    `json:"user_code"`
	VerificationURI         string    `json:"verification_uri"`
	VerificationURIComplete string    `json:"verification_uri_complete,omitempty"`
	ExpiresAt               time.Time `json:"expires_at"`
	Interval                time.Duration
}

type PKCEConfig struct {
	ClientID     string
	ClientSecret string
	AuthURL      string
	TokenURL     string
	RedirectURI  string
	Scope        string
	ExtraParams  map[string]string
	// Resource is the RFC 8707 resource parameter sent on both authorize and
	// token exchange requests.
	Resource string
	// AuthMethod is "none", "client_secret_basic", or "client_secret_post".
	AuthMethod string
	// JSONBody sends the code exchange as JSON, with the state, as some
	// providers (Anthropic) expect, instead of a form.
	JSONBody   bool
	HTTPClient *http.Client
}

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

func StartDevice(ctx context.Context, cfg DeviceConfig) (*DeviceSession, error) {
	if cfg.ClientID == "" || cfg.DeviceURL == "" || cfg.TokenURL == "" {
		return nil, errors.New("device flow requires client_id, device_url, and token_url")
	}
	if cfg.API == "openai" {
		return startOpenAIDevice(ctx, cfg)
	}
	form := url.Values{"client_id": {cfg.ClientID}}
	if cfg.Scope != "" {
		form.Set("scope", cfg.Scope)
	}
	for k, v := range cfg.ExtraParams {
		form.Set(k, v)
	}
	status, body, err := devicePOST(ctx, cfg, cfg.DeviceURL, form)
	if err != nil {
		return nil, fmt.Errorf("device authorization request: %w", err)
	}
	if status != http.StatusOK {
		if cfg.API == "opencode" {
			return nil, fmt.Errorf("OpenCode device authorization failed (HTTP %d)", status)
		}
		return nil, fmt.Errorf("device authorization failed (%d): %s", status, strings.TrimSpace(string(body)))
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
		if cfg.API == "opencode" {
			return nil, errors.New("invalid OpenCode device response")
		}
		return nil, fmt.Errorf("parse device response: %w", err)
	}
	if cfg.API == "opencode" {
		base, _ := url.Parse(strings.TrimSuffix(cfg.DeviceURL, "auth/device/code"))
		u, err := base.Parse(res.VerificationURIComplete)
		if err != nil || res.VerificationURIComplete == "" || u.Hostname() == "" || u.User != nil ||
			(u.Scheme != "http" && u.Scheme != "https") {
			return nil, errors.New("invalid OpenCode device verification URL")
		}
		res.VerificationURI, res.VerificationURIComplete = u.String(), u.String()
		if res.Error != "" {
			return nil, errors.New("OpenCode device authorization failed")
		}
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
	if cfg.API == "openai" {
		return pollOpenAIDevice(ctx, cfg, sess)
	}
	return waitDevice(ctx, sess, func() (*Token, bool, error) {
		tok, errCode, errDesc, err := pollDeviceOnce(ctx, cfg, sess.DeviceCode)
		if err != nil || tok != nil {
			return tok, false, err
		}
		switch errCode {
		case "authorization_pending":
			return nil, false, nil
		case "slow_down":
			return nil, true, nil
		case "expired_token":
			return nil, false, errors.New("device code expired before approval")
		case "access_denied":
			return nil, false, errors.New("authorization was denied by the user")
		}
		if cfg.API == "opencode" {
			return nil, false, errors.New("OpenCode device authorization failed")
		}
		if errDesc != "" {
			return nil, false, fmt.Errorf("oauth device error (%s): %s", errCode, errDesc)
		}
		return nil, false, fmt.Errorf("oauth device error: %s", errCode)
	})
}

// waitDevice calls poll until it returns a token or an error, waiting the
// session's interval between calls; slower adds five seconds to it. It gives up
// when the device code expires or ctx ends.
func waitDevice(ctx context.Context, sess *DeviceSession, poll func() (tok *Token, slower bool, err error)) (*Token, error) {
	interval := sess.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	for {
		if !sess.ExpiresAt.IsZero() && time.Now().UTC().After(sess.ExpiresAt) {
			return nil, errors.New("device code expired before approval")
		}
		tok, slower, err := poll()
		if err != nil || tok != nil {
			return tok, err
		}
		if slower {
			interval += 5 * time.Second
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

func pollDeviceOnce(ctx context.Context, cfg DeviceConfig, deviceCode string) (tok *Token, errCode, errDesc string, err error) {
	form := url.Values{
		"client_id":   {cfg.ClientID},
		"device_code": {deviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	status, body, err := devicePOST(ctx, cfg, cfg.TokenURL, form)
	if err != nil {
		return nil, "", "", fmt.Errorf("device token poll: %w", err)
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
		return nil, "", "", fmt.Errorf("invalid device token response (HTTP %d)", status)
	}
	if payload.Error != "" {
		return nil, payload.Error, payload.ErrorDescription, nil
	}
	if status != http.StatusOK || payload.AccessToken == "" {
		return nil, "", "", fmt.Errorf("device token endpoint returned %d without access_token", status)
	}
	if cfg.API == "opencode" && (payload.RefreshToken == "" || payload.ExpiresIn <= 0) {
		return nil, "", "", errors.New("OpenCode device token response is missing refresh credentials")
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
	if cfg.Resource != "" {
		q.Set("resource", cfg.Resource)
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
	if cfg.ClientSecret != "" && cfg.AuthMethod != "client_secret_basic" {
		form.Set("client_secret", cfg.ClientSecret)
	}
	if cfg.Resource != "" {
		form.Set("resource", cfg.Resource)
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
	if cfg.ClientSecret != "" && cfg.AuthMethod == "client_secret_basic" {
		req.SetBasicAuth(cfg.ClientID, cfg.ClientSecret)
	}
	resp, err := httpClient(cfg.HTTPClient).Do(req)
	if err != nil {
		return nil, fmt.Errorf("token exchange: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	return parseTokenResponse(resp.StatusCode, body, "token exchange", cfg.ClientID, cfg.ClientSecret, sess.Verifier, form.Get("code"))
}

func doFormPOST(ctx context.Context, client *http.Client, endpoint string, form url.Values, clientID, clientSecret, authMethod string) (int, []byte, error) {
	if clientID != "" && (authMethod != "client_secret_basic" || clientSecret == "") {
		form.Set("client_id", clientID)
	}
	if clientSecret != "" && authMethod != "client_secret_basic" {
		form.Set("client_secret", clientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if clientSecret != "" && authMethod == "client_secret_basic" {
		req.SetBasicAuth(clientID, clientSecret)
	}
	resp, err := httpClient(client).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	return resp.StatusCode, body, err
}

// parseTokenResponse reads a token endpoint's answer. Its error says none of the
// secrets that were sent: a server may say the request back, and errors are logged.
func parseTokenResponse(status int, body []byte, op, clientID, clientSecret string, sent ...string) (*Token, error) {
	var p struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		IDToken          string `json:"id_token"`
		TokenType        string `json:"token_type"`
		Scope            string `json:"scope"`
		ExpiresIn        int    `json:"expires_in"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("parse %s response (%d): %w", op, status, err)
	}
	if clientSecret != "" {
		sent = append(sent, clientSecret, base64.StdEncoding.EncodeToString([]byte(clientID+":"+clientSecret)))
	}
	for _, secret := range sent {
		if secret == "" {
			continue
		}
		hide := strings.NewReplacer(secret, "[redacted]", url.QueryEscape(secret), "[redacted]")
		p.Error, p.ErrorDescription = hide.Replace(p.Error), hide.Replace(p.ErrorDescription)
	}
	if p.Error == "invalid_grant" {
		if p.ErrorDescription != "" {
			return nil, fmt.Errorf("%w: %s", ErrInvalidGrant, p.ErrorDescription)
		}
		return nil, ErrInvalidGrant
	}
	if p.Error != "" {
		return nil, fmt.Errorf("%s (%s): %s", op, p.Error, p.ErrorDescription)
	}
	if status != http.StatusOK || p.AccessToken == "" {
		return nil, fmt.Errorf("%s failed (%d)", op, status)
	}
	t := &Token{
		AccessToken:  p.AccessToken,
		RefreshToken: p.RefreshToken,
		IDToken:      p.IDToken,
		TokenType:    p.TokenType,
		Scope:        p.Scope,
		Raw:          json.RawMessage(body),
	}
	if p.ExpiresIn > 0 {
		t.ExpiresAt = time.Now().UTC().Add(time.Duration(p.ExpiresIn) * time.Second)
	} else if exp, ok := JWTExpiry(p.AccessToken); ok {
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

const (
	HealthValid    = "valid"
	HealthExpiring = "expiring"
	HealthExpired  = "expired"
	HealthRevoked  = "revoked"
	HealthAPIKey   = "api_key"
	HealthMissing  = "missing"
)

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

func devicePOST(ctx context.Context, cfg DeviceConfig, endpoint string, form url.Values) (int, []byte, error) {
	if cfg.API != "opencode" {
		return doFormPOST(ctx, cfg.HTTPClient, endpoint, form, "", "", "")
	}
	fields := map[string]any{}
	for k := range form {
		fields[k] = form.Get(k)
	}
	if endpoint == cfg.DeviceURL {
		fields["supports_org_scope"] = true
	}
	status, body, err := postJSON(ctx, openCodeClient(cfg), endpoint, fields)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, errors.New("OpenCode device request failed")
	}
	return status, body, nil
}

func openCodeClient(cfg DeviceConfig) *http.Client {
	client := *httpClient(cfg.HTTPClient)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

func OpenCodeEmail(ctx context.Context, cfg DeviceConfig, token string) (string, error) {
	endpoint := strings.TrimSuffix(cfg.DeviceURL, "/auth/device/code") + "/api/user"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", errors.New("invalid OpenCode account endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := openCodeClient(cfg).Do(req)
	if err != nil {
		return "", errors.New("OpenCode account lookup failed")
	}
	defer resp.Body.Close()
	var user struct {
		Email string `json:"email"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&user) != nil || user.Email == "" {
		return "", errors.New("OpenCode account lookup did not return an email")
	}
	return user.Email, nil
}
