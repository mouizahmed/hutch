package server

import (
	"encoding/json"
	"strings"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

// loginAccount is the account a login's files are for, an email: what hutch auth
// status and the console show beside the login. It reads only fields that aren't secrets, and is "" when the files don't say.
// Captured logins and the ones hutchd signs in to itself write the same files.
func loginAccount(files []guestproto.File) string {
	for _, f := range files {
		var account string
		switch f.Path {
		case "~/.claude.json":
			var d struct {
				OAuthAccount struct {
					Email string `json:"emailAddress"`
				} `json:"oauthAccount"`
			}
			if json.Unmarshal(f.Data, &d) == nil {
				account = d.OAuthAccount.Email
			}
		case "~/.codex/auth.json":
			var d struct {
				Tokens struct {
					IDToken string `json:"id_token"`
				} `json:"tokens"`
			}
			if json.Unmarshal(f.Data, &d) == nil {
				account = jwtEmail(d.Tokens.IDToken)
			}
		case "~/.gemini/antigravity-cli/antigravity-oauth-token":
			var d struct {
				Email   string `json:"id_token_email"`
				IDToken string `json:"id_token"`
			}
			if json.Unmarshal(f.Data, &d) == nil {
				account = d.Email
				if account == "" {
					account = jwtEmail(d.IDToken)
				}
			}
		}
		if account = strings.TrimSpace(account); account != "" {
			return account
		}
	}
	return ""
}
