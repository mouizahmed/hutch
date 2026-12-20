#!/usr/bin/env bash
# Installs each built-in agent with its adapter's install line, as boxes do,
# and checks what hutchd relies on in its latest release: that it takes the
# login file boxes get, and that OpenCode can still connect claude-agent for
# the Claude sign-in. Every login is a placeholder. Run it in a throwaway HOME.
set -uo pipefail
cd "$(dirname "$0")/.."
export PATH="$HOME/.local/bin:$PATH"
failed=()
fail() { echo "FAIL $1"; failed+=("$1"); }

for f in internal/agents/builtin/*.toml; do
	line=$(sed -n 's/^install *= *"\(.*\)".*/\1/p' "$f")
	[ -n "$line" ] || continue
	name=$(basename "$f" .toml)
	echo "== install $name"
	(cd "$HOME" && bash -c "$line") >"/tmp/install-$name.log" 2>&1 || { tail -20 "/tmp/install-$name.log"; fail "$name install"; }
done
pi --version >/dev/null 2>&1 || fail "pi runs"

b64() { printf '%s' "$1" | base64 -w0 | tr '+/' '-_' | tr -d '='; }
exp=$(($(date +%s) + 3600))

echo "== claude"
mkdir -p ~/.claude
printf '{"claudeAiOauth":{"accessToken":"sk-ant-oat01-check","refreshToken":"sk-ant-ort01-check","expiresAt":%s000,"scopes":["user:inference","user:profile"],"subscriptionType":"max"}}' "$exp" >~/.claude/.credentials.json
out=$(env -u ANTHROPIC_API_KEY -u CLAUDE_CODE_OAUTH_TOKEN claude auth status </dev/null 2>&1)
grep -q '"authMethod": "claude.ai"' <<<"$out" || { echo "$out"; fail "claude takes .credentials.json"; }

echo "== codex"
jwt="$(b64 '{"alg":"none"}').$(b64 '{"email":"check@example.com","https://api.openai.com/auth":{"chatgpt_account_id":"acct","chatgpt_plan_type":"plus"}}').sig"
mkdir -p ~/.codex
printf '{"OPENAI_API_KEY":null,"tokens":{"id_token":"%s","access_token":"%s","refresh_token":"rt-check","account_id":"acct"},"last_refresh":"%s"}' "$jwt" "$jwt" "$(date -u +%FT%TZ)" >~/.codex/auth.json
out=$(env -u OPENAI_API_KEY codex login status </dev/null 2>&1)
grep -q 'Logged in using ChatGPT' <<<"$out" || { echo "$out"; fail "codex takes auth.json"; }

echo "== agy"
# No status command: with the token it tries to refresh it (Google rejects
# the placeholder); without one it would ask to sign in.
mkdir -p ~/.gemini/antigravity-cli
printf '{"token":{"access_token":"ya29.check","refresh_token":"1//check","token_type":"Bearer","expiry":"%s"},"auth_method":"consumer"}' "$(date -u -d "@$exp" +%FT%TZ)" >~/.gemini/antigravity-cli/antigravity-oauth-token
out=$(timeout 90 agy -p hi --no-server --print-timeout 60s </dev/null 2>&1)
grep -q 'invalid_grant' <<<"$out" || { echo "$out"; fail "agy takes antigravity-oauth-token"; }

echo "== opencode"
# To a file: OpenCode's background server would hold a pipe open.
(cd "$HOME" && opencode auth login claude-agent --method claude-login && opencode auth list) </dev/null >/tmp/opencode.out 2>&1
grep -q '^Claude Agent ' /tmp/opencode.out || { cat /tmp/opencode.out; fail "opencode connects claude-agent"; }

if [ ${#failed[@]} -gt 0 ]; then
	printf 'failed: %s\n' "${failed[@]}"
	exit 1
fi
echo "all agents ok"
