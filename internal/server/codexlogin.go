package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

// codexLoginFiles is the ~/.codex/auth.json `codex login` leaves after a
// ChatGPT sign-in, built from a token hutchd got itself. The ChatGPT account
// comes from the ID token's claims. Boxes get it with placeholders; a JWT's
// placeholder keeps its claims, which Codex reads.
func codexLoginFiles(tok *auth.Token, clientID string) ([]guestproto.File, error) {
	if tok.AccessToken == "" || tok.RefreshToken == "" || tok.IDToken == "" {
		return nil, errors.New("OpenAI's token response has no access, refresh or ID token")
	}
	tokens := map[string]any{
		"id_token":      tok.IDToken,
		"access_token":  tok.AccessToken,
		"refresh_token": tok.RefreshToken,
		"oauth_provenance": map[string]any{
			"issuer":    "https://auth.openai.com",
			"client_id": clientID,
		},
	}
	if id := chatGPTAccountID(tok.IDToken); id != "" {
		tokens["account_id"] = id
	}
	data, err := json.MarshalIndent(map[string]any{
		"auth_mode":      "chatgpt",
		"OPENAI_API_KEY": nil,
		"tokens":         tokens,
		"last_refresh":   time.Now().UTC().Format(time.RFC3339Nano),
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	return []guestproto.File{{Path: "~/.codex/auth.json", Mode: 0o600, Data: data}}, nil
}

// chatGPTAccountID reads the ChatGPT account an OpenAI ID token is for. The
// token came straight from OpenAI's token endpoint over TLS, so its claims
// are read without checking the signature.
func chatGPTAccountID(idToken string) string {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Auth struct {
			AccountID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return claims.Auth.AccountID
}
