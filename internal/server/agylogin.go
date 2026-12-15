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

// agyLoginFiles is the ~/.gemini/antigravity-cli/antigravity-oauth-token file
// `agy login` leaves after a Google sign-in, built from a token hutchd got
// itself. Boxes get it with placeholders for both tokens.
func agyLoginFiles(tok *auth.Token) ([]guestproto.File, error) {
	if tok.AccessToken == "" || tok.RefreshToken == "" {
		return nil, errors.New("the token response from Google has no access or refresh token")
	}
	tokenType := tok.TokenType
	if tokenType == "" {
		tokenType = "Bearer"
	}
	tokenObj := map[string]any{
		"access_token":  tok.AccessToken,
		"refresh_token": tok.RefreshToken,
		"token_type":    tokenType,
	}
	if !tok.ExpiresAt.IsZero() {
		tokenObj["expiry"] = tok.ExpiresAt.UTC().Format(time.RFC3339Nano)
		if rem := int(time.Until(tok.ExpiresAt).Seconds()); rem > 0 {
			tokenObj["expires_in"] = rem
		}
	}
	doc := map[string]any{
		"token":       tokenObj,
		"auth_method": "consumer",
	}
	if email := jwtEmail(tok.IDToken); email != "" {
		doc["id_token_email"] = email
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return []guestproto.File{{Path: "~/.gemini/antigravity-cli/antigravity-oauth-token", Mode: 0o600, Data: data}}, nil
}

// jwtEmail reads the email claim from an ID token received over TLS from the
// provider's token endpoint, without verifying the signature.
func jwtEmail(idToken string) string {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Email string `json:"email"`
		// OpenAI's ID tokens may carry it in their profile claim instead.
		Profile struct {
			Email string `json:"email"`
		} `json:"https://api.openai.com/profile"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	if claims.Email != "" {
		return claims.Email
	}
	return claims.Profile.Email
}
