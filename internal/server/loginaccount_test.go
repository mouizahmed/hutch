package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

// idTokenWith is an unsigned ID token with these claims; loginAccount reads claims
// without checking signatures, as the tokens come straight from the provider.
func idTokenWith(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc(b) + ".sig"
}

func TestLoginAccount(t *testing.T) {
	codexAuth, _ := json.Marshal(map[string]any{"tokens": map[string]any{
		"id_token": idTokenWith(t, map[string]any{"https://api.openai.com/profile": map[string]any{"email": "codex@example.com"}}),
	}})
	agyByToken, _ := json.Marshal(map[string]any{"id_token": idTokenWith(t, map[string]any{"email": "agy@example.com"})})
	for _, tc := range []struct {
		name  string
		files []guestproto.File
		want  string
	}{
		{"claude", []guestproto.File{
			{Path: "~/.claude/.credentials.json", Data: []byte(`{"claudeAiOauth":{"accessToken":"secret"}}`)},
			{Path: "~/.claude.json", Data: []byte(`{"oauthAccount":{"emailAddress":"claude@example.com"}}`)},
		}, "claude@example.com"},
		{"codex, from the ID token's profile claim", []guestproto.File{{Path: "~/.codex/auth.json", Data: codexAuth}}, "codex@example.com"},
		{"agy, as hutchd writes it", []guestproto.File{{Path: "~/.gemini/antigravity-cli/antigravity-oauth-token", Data: []byte(`{"id_token_email":"agy@example.com"}`)}}, "agy@example.com"},
		{"agy, from its ID token", []guestproto.File{{Path: "~/.gemini/antigravity-cli/antigravity-oauth-token", Data: agyByToken}}, "agy@example.com"},
		{"gh", []guestproto.File{{Path: "~/.config/gh/hosts.yml", Data: []byte("github.com:\n    oauth_token: gho_x\n    git_protocol: https\n    user: octocat\n")}}, "octocat"},
		{"gh, another host's user doesn't count", []guestproto.File{{Path: "~/.config/gh/hosts.yml", Data: []byte("ghe.example.com:\n    user: other\ngithub.com:\n    oauth_token: gho_x\n")}}, ""},
		{"no account", []guestproto.File{{Path: "~/.claude/.credentials.json", Data: []byte(`{}`)}}, ""},
		{"not JSON", []guestproto.File{{Path: "~/.claude.json", Data: []byte(`nope`)}}, ""},
	} {
		if got := loginAccount(tc.files); got != tc.want {
			t.Errorf("%s: loginAccount = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSynthesizedGHFilesNameTheUser(t *testing.T) {
	if got := loginAccount(synthesizeGHFiles("gho_x", "octocat")); got != "octocat" {
		t.Errorf("with a user: %q", got)
	}
	if got := loginAccount(synthesizeGHFiles("gho_x", "")); got != "" {
		t.Errorf("without one: %q", got)
	}
}

func TestGitHubLogin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || r.Header.Get("Authorization") != "Bearer gho_good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"login":"octocat"}`))
	}))
	defer srv.Close()
	old := githubAPI
	githubAPI = srv.URL
	defer func() { githubAPI = old }()
	if got := githubLogin(t.Context(), "gho_good"); got != "octocat" {
		t.Errorf("good token: %q", got)
	}
	if got := githubLogin(t.Context(), "gho_bad"); got != "" {
		t.Errorf("bad token: %q", got)
	}
}

func TestGHAccountBackfill(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gho_real" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"login":"octocat"}`))
	}))
	defer srv.Close()
	old := githubAPI
	githubAPI = srv.URL
	defer func() { githubAPI = old }()

	s := newTestServer(t)
	// A gh login from before hutchd recorded users: hosts.yml has no user:.
	data, _ := json.Marshal(synthesizeGHFiles("gho_real", ""))
	if _, _, err := s.store.putLayerPart(credentialsPrefix+"gh", -1, data); err != nil {
		t.Fatal(err)
	}
	account := func() string {
		entries, err := s.collectAuthStatus()
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name == "gh" {
				return e.Account
			}
		}
		t.Fatal("no gh entry")
		return ""
	}
	_ = account() // starts the lookup
	deadline := time.Now().Add(5 * time.Second)
	for account() != "octocat" {
		if time.Now().After(deadline) {
			t.Fatalf("gh account = %q, want octocat after the backfill", account())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
