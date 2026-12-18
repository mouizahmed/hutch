package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

// openCodeLoginPath is where boxes get OpenCode's ChatGPT login. OpenCode 2
// keeps logins in its database, not in a file it reads, so a box imports this
// one (openCodeImportScript) when an OpenCode thread or run starts.
const openCodeLoginPath = "~/.config/hutch/opencode-auth.json"

// openCodeLoginID names the login in OpenCode, so an import replaces hutchd's
// own and leaves any the user made in the box alone.
const openCodeLoginID = "hutch-openai"

// openCodeLoginFiles is a ChatGPT login hutchd signed in to, in the form
// `opencode auth export` prints and `opencode auth import` reads, as OpenCode's
// own "chatgpt-headless" sign-in (Codex's device sign-in) leaves it. Boxes get
// it with placeholders for the access and refresh tokens; a refresh from a box
// goes through the keys proxy, as Codex's does, and never sees a real token.
func openCodeLoginFiles(tok *auth.Token) ([]guestproto.File, error) {
	if tok.AccessToken == "" || tok.RefreshToken == "" {
		return nil, errors.New("the token response from OpenAI has no access or refresh token")
	}
	value := map[string]any{
		"type":     "oauth",
		"methodID": "chatgpt-headless",
		"access":   tok.AccessToken,
		"refresh":  tok.RefreshToken,
	}
	if !tok.ExpiresAt.IsZero() {
		value["expires"] = tok.ExpiresAt.UnixMilli()
	}
	if id := chatGPTAccountID(tok.IDToken); id != "" {
		value["metadata"] = map[string]any{"accountID": id}
	}
	data, err := json.MarshalIndent([]map[string]any{{
		"id":            openCodeLoginID,
		"integrationID": "openai",
		"label":         "OpenAI",
		"active":        true,
		"value":         value,
	}}, "", "  ")
	if err != nil {
		return nil, err
	}
	return []guestproto.File{{Path: openCodeLoginPath, Mode: 0o600, Data: data}}, nil
}

// openCodeImportScript brings the login file into OpenCode when it changed
// since the last import: OpenCode skips a login it already has, so hutchd's is
// logged out first, then imported and made the active OpenAI login. A box that
// moved to a profile without one is only logged out. Nothing happens in a box
// that never had the file, or without OpenCode.
const openCodeImportScript = `f="$HOME/.config/hutch/opencode-auth.json"
[ -f "$f" ] || [ -f "$f.imported" ] || exit 0
command -v opencode >/dev/null 2>&1 || exit 0
cmp -s "$f" "$f.imported" && exit 0
cd "$HOME"
opencode auth logout openai ` + openCodeLoginID + ` </dev/null >/dev/null 2>&1 || true
[ -f "$f" ] || { rm -f "$f.imported"; exit 0; }
opencode auth import "$f" </dev/null >/dev/null
opencode auth switch openai ` + openCodeLoginID + ` </dev/null >/dev/null
cp "$f" "$f.imported"
`

// importOpenCodeLogin runs openCodeImportScript in a box before OpenCode
// starts there. A failure is logged and the thread starts anyway: OpenCode
// still has any other login, and says so itself when it has none.
func (s *Server) importOpenCodeLogin(ctx context.Context, w *workerConn, box string) {
	if err := s.run(ctx, w, box, api.ExecParams{User: "dev", Argv: []string{"sh", "-c", openCodeImportScript}}, io.Discard, io.Discard); err != nil {
		log.Printf("opencode: import the ChatGPT login in %s: %v", box, err)
	}
}

// openCodeProviderLaunch gives an endpoint its own integration so OpenCode
// uses its wire protocol and key even with a native ChatGPT login present.
func openCodeProviderLaunch(name, model string, rec *authRecord, placeholder string) providerLaunch {
	integration := "hutch-" + name
	id := integration + "/" + model
	config, _ := json.Marshal(map[string]any{
		"model": id,
		"providers": map[string]any{
			integration: map[string]any{
				"package":  "@opencode/ai/providers/" + rec.Protocol + "-compatible",
				"settings": map[string]string{"baseURL": rec.BaseURL, "apiKey": placeholder},
				"models":   map[string]any{model: map[string]any{}},
			},
		},
	})
	return providerLaunch{
		model: id, env: []string{"OPENCODE_CONFIG_CONTENT=" + string(config)}, interactiveModelInEnv: true,
	}
}
