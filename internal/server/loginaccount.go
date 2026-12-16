package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

// loginAccount is the account a login's files are for, an email or a GitHub
// username: what hutch auth status and the console show beside the login. It
// reads only fields that aren't secrets, and is "" when the files don't say.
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
		case "~/.config/gh/hosts.yml":
			account = ghHostsUser(f.Data)
		}
		if account = strings.TrimSpace(account); account != "" {
			return account
		}
	}
	return ""
}

// ghHostsUser is the user gh's hosts.yml names for github.com: the "user:"
// key directly under the github.com entry.
func ghHostsUser(data []byte) string {
	sc := bufio.NewScanner(bytes.NewReader(data))
	inGitHub := false
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			inGitHub = strings.TrimSuffix(strings.TrimSpace(line), ":") == "github.com"
			continue
		}
		if !inGitHub {
			continue
		}
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && k == "user" {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

// githubLogin asks GitHub which user token belongs to, so a gh login hutchd
// signs in to itself names its user, as gh's own login does. "" when GitHub
// doesn't answer in time; the login works without it.
func githubLogin(ctx context.Context, token string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubAPI+"/user", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return ""
	}
	var u struct {
		Login string `json:"login"`
	}
	if json.NewDecoder(res.Body).Decode(&u) != nil {
		return ""
	}
	return u.Login
}

// githubAPI is GitHub's REST API; tests point it at a fake.
var githubAPI = "https://api.github.com"
