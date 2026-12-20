package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"slices"
	"strings"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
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

// OpenCode signs in to Anthropic through its claude-agent integration, which
// runs the box's Claude Code: the sign-in is Claude Code's own, its
// ~/.claude/.credentials.json with the placeholders the keys proxy answers.
// Claude Code prefers ANTHROPIC_API_KEY to it, so OpenCode runs without that
// variable, and with its own server: the box's shared one keeps the
// environment it started with.

// borrowedSignIn is the agent whose sign-in a uses for provider when it's
// another agent's: OpenCode's Anthropic sign-in is Claude Code's.
func borrowedSignIn(a *agents.Adapter, provider string) string {
	if a != nil && a.Name == "opencode" && provider == "anthropic" {
		return "claude"
	}
	return ""
}

// borrowedSignInHeld is whether profile has the sign-in a borrows for
// provider, whichever credential the lender itself uses.
func (s *Server) borrowedSignInHeld(profile string, a *agents.Adapter, provider string) (bool, error) {
	from := borrowedSignIn(a, provider)
	if from == "" {
		return false, nil
	}
	set, err := s.adapters()
	if err != nil {
		return false, err
	}
	held, _, err := s.heldCredentials(profile, set[from])
	return slices.Contains(held, agents.CredentialSignIn), err
}

// signInInUse is whether a's sign-in in profile reaches boxes and the keys
// proxy: a uses it, or an agent borrows it.
func (s *Server) signInInUse(profile string, set agents.Set, a *agents.Adapter) (bool, error) {
	if _, active, err := s.heldCredentials(profile, a); err != nil || active != agents.CredentialKey {
		return err == nil, err
	}
	for _, b := range set.Sorted() {
		for provider := range b.Providers {
			if borrowedSignIn(b, provider) != a.Name {
				continue
			}
			if uses, err := s.usesBorrowedSignIn(profile, b, provider); err != nil || uses {
				return uses, err
			}
		}
	}
	return false, nil
}

// usesBorrowedSignIn is whether a's threads in profile use the sign-in they
// borrow for provider: it's held, and the provider has no key or a's default
// names the sign-in.
func (s *Server) usesBorrowedSignIn(profile string, a *agents.Adapter, provider string) (bool, error) {
	if held, err := s.borrowedSignInHeld(profile, a, provider); err != nil || !held {
		return false, err
	}
	key, err := s.providerKey(profile, provider)
	if err != nil || key.Value == "" {
		return err == nil, err
	}
	sel, err := s.readSelection(profile, a.Name)
	return sel.Provider == provider && sel.Credential == agents.CredentialSignIn, err
}

// boxBorrowsSignIn is whether a's threads in a box granted creds use a
// borrowed sign-in: the box has the lender's login and the profile uses it.
func (s *Server) boxBorrowsSignIn(creds []string, a *agents.Adapter) (bool, error) {
	prof := keys.GrantProfile(creds)
	for provider := range a.Providers {
		if from := borrowedSignIn(a, provider); from != "" && prof != "" && granted(creds, profLogin(prof, from)) {
			return s.usesBorrowedSignIn(prof, a, provider)
		}
	}
	return false, nil
}

// standaloneOpenCode gives OpenCode in a box that borrows Claude Code's
// sign-in its own server, one without ANTHROPIC_API_KEY.
func (s *Server) standaloneOpenCode(creds []string, a *agents.Adapter, argv []string) ([]string, error) {
	if a == nil || a.Name != "opencode" || slices.Contains(argv, "--standalone") {
		return argv, nil
	}
	borrows, err := s.boxBorrowsSignIn(creds, a)
	if err != nil || !borrows {
		return argv, err
	}
	return append(slices.Clone(argv), "--standalone"), nil
}

// claudeAgentModel is OpenCode's claude-agent model for model, which takes
// only Claude Code's aliases: anthropic/claude-sonnet-5-5 is claude-agent/sonnet.
func claudeAgentModel(model string) (string, error) {
	name := model[strings.LastIndexByte(model, '/')+1:]
	if name == "" {
		return "claude-agent/sonnet", nil
	}
	for _, alias := range []string{"fable", "opus", "sonnet", "haiku"} {
		if name == alias || strings.HasPrefix(name, "claude-"+alias) {
			return "claude-agent/" + alias, nil
		}
	}
	return "", rpc.Errorf(rpc.Invalid, "OpenCode on the Claude sign-in takes fable, opus, sonnet or haiku, not %s", model)
}

// claudeAgentLoginScript connects OpenCode's claude-agent integration once, a
// pointer to Claude Code's login. Output goes to a file: OpenCode starts a
// background server that would hold a pipe open. A server lists claude-agent's
// models only once it has started Claude Code, and on a cold box the first one
// after the login picked its model before that; so the models are listed until
// they show, which also proves the integration there. A listing can hang on a
// cold box too, so each gets 15 seconds. It exits 3, with OpenCode's output,
// when OpenCode can't, as one without the integration can't.
const claudeAgentLoginScript = `cd "$HOME"
t=$(mktemp)
trap 'rm -f "$t"' EXIT
opencode auth list </dev/null >"$t" 2>&1
grep -q '^Claude Agent ' "$t" && exit 0
opencode auth login claude-agent --method claude-login </dev/null >"$t" 2>&1 || { cat "$t" >&2; exit 3; }
i=0
until timeout -k 2 15 opencode models --standalone </dev/null >"$t" 2>&1; grep -q '^claude-agent/' "$t"; do
  i=$((i+1)); [ $i -lt 10 ] || { echo "OpenCode lists no claude-agent models" >&2; exit 3; }
  sleep 1
done
`

// loginClaudeAgent readies OpenCode's claude-agent in box before a thread on
// the Claude sign-in starts, and refuses the thread when OpenCode has no
// claude-agent rather than letting it fall back to an API key.
func (s *Server) loginClaudeAgent(ctx context.Context, w *workerConn, box, profile string) error {
	var stderr bytes.Buffer
	err := s.run(ctx, w, box, api.ExecParams{User: "dev", Argv: []string{"sh", "-c", claudeAgentLoginScript}}, io.Discard, &stderr)
	if err == nil {
		return nil
	}
	return rpc.Errorf(rpc.Invalid, "OpenCode in %s couldn't connect its claude-agent integration, which it uses for the Claude sign-in (%v: %s); update OpenCode in the box, or use an Anthropic API key: hutch auth profile set %s --provider opencode=anthropic:key",
		box, err, strings.TrimSpace(stderr.String()), profile)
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
