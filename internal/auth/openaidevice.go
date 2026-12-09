package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// OpenAI's device sign-in, as Codex's `codex login --device-auth` runs it:
// the code request and poll take JSON, a pending poll answers 403 or 404, and
// approval yields an authorization code plus the PKCE verifier OpenAI made
// for it, exchanged like any PKCE code.

func postJSON(ctx context.Context, client *http.Client, u string, in any) (int, []byte, error) {
	b, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	return resp.StatusCode, body, err
}

func startOpenAIDevice(ctx context.Context, cfg DeviceConfig) (*DeviceSession, error) {
	if cfg.PollURL == "" || cfg.VerificationURI == "" || cfg.RedirectURI == "" {
		return nil, errors.New("openai device flow requires poll_url, verification_uri, and redirect_uri")
	}
	status, body, err := postJSON(ctx, httpClient(cfg.HTTPClient), cfg.DeviceURL, map[string]string{"client_id": cfg.ClientID})
	if err != nil {
		return nil, fmt.Errorf("device authorization request: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("device authorization failed (%d): %s", status, strings.TrimSpace(string(body)))
	}
	var res struct {
		DeviceAuthID string          `json:"device_auth_id"`
		UserCode     string          `json:"user_code"`
		UserCodeAlt  string          `json:"usercode"`
		Interval     json.RawMessage `json:"interval"` // "5"
		ExpiresAt    time.Time       `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, fmt.Errorf("parse device response: %w", err)
	}
	if res.UserCode == "" {
		res.UserCode = res.UserCodeAlt
	}
	if res.DeviceAuthID == "" || res.UserCode == "" {
		return nil, errors.New("device authorization response missing required fields")
	}
	interval := 5 * time.Second
	if n, err := strconv.Atoi(strings.Trim(string(res.Interval), `"`)); err == nil && n > 0 {
		interval = time.Duration(n) * time.Second
	}
	exp := res.ExpiresAt.UTC()
	if exp.IsZero() {
		exp = time.Now().UTC().Add(15 * time.Minute)
	}
	return &DeviceSession{
		DeviceCode:      res.DeviceAuthID,
		UserCode:        res.UserCode,
		VerificationURI: cfg.VerificationURI,
		ExpiresAt:       exp,
		Interval:        interval,
	}, nil
}

func pollOpenAIDevice(ctx context.Context, cfg DeviceConfig, sess *DeviceSession) (*Token, error) {
	client := httpClient(cfg.HTTPClient)
	interval := sess.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	for {
		if !sess.ExpiresAt.IsZero() && time.Now().UTC().After(sess.ExpiresAt) {
			return nil, errors.New("device code expired before approval")
		}
		status, body, err := postJSON(ctx, client, cfg.PollURL, map[string]string{
			"device_auth_id": sess.DeviceCode,
			"user_code":      sess.UserCode,
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("device token poll: %w", err)
		}
		switch status {
		case http.StatusOK:
			var res struct {
				Code     string `json:"authorization_code"`
				Verifier string `json:"code_verifier"`
			}
			if err := json.Unmarshal(body, &res); err != nil || res.Code == "" || res.Verifier == "" {
				return nil, errors.New("device approval response missing authorization_code or code_verifier")
			}
			return ExchangePKCE(ctx,
				PKCEConfig{ClientID: cfg.ClientID, TokenURL: cfg.TokenURL, HTTPClient: cfg.HTTPClient},
				&PKCESession{Verifier: res.Verifier, RedirectURI: cfg.RedirectURI},
				res.Code)
		case http.StatusForbidden, http.StatusNotFound:
			// still pending
		default:
			return nil, fmt.Errorf("device sign-in failed (%d): %s", status, strings.TrimSpace(string(body)))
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
