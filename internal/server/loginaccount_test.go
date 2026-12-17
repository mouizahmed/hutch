package server

import (
	"encoding/base64"
	"encoding/json"
	"testing"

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
		{"no account", []guestproto.File{{Path: "~/.claude/.credentials.json", Data: []byte(`{}`)}}, ""},
		{"not JSON", []guestproto.File{{Path: "~/.claude.json", Data: []byte(`nope`)}}, ""},
	} {
		if got := loginAccount(tc.files); got != tc.want {
			t.Errorf("%s: loginAccount = %q, want %q", tc.name, got, tc.want)
		}
	}
}
