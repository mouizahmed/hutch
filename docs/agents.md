# Agents, logins, and MCPs

Hutch runs each agent's own CLI in a box, as you would on your computer. This page covers signing agents in, bringing your agent config and MCP servers into boxes, and adding an agent Hutch doesn't know. Antigravity CLI (`agy`), Claude Code, Codex, OpenCode, pi, and the GitHub CLI are built in.

## Log in

```sh
hutch login claude gh      # or codex, or any of them
```

The machine signs in to each provider itself, with the tool's own sign-in: GitHub, Codex and OpenCode show a code to enter on their site, and Claude and Antigravity (`agy`) give you a link, then take the code it shows, pasted back. No box is involved. Hutch keeps the login on the machine, encrypted, and writes the tool's own login files into boxes. With no names, `hutch login` signs in whatever isn't signed in yet. The web console's Agents page does the same.

`hutch login opencode` signs OpenCode in with a ChatGPT subscription, through the same OpenAI sign-in as Codex. OpenCode keeps logins in its database, so a box imports the login (as `hutch-openai`, its active OpenAI login) when an OpenCode terminal or run starts. OpenCode's API keys stay beside it.

An agent without a sign-in Hutch knows, such as pi or one you add, uses an API key instead: `hutch auth set <agent>`.

`hutch auth status` shows who each login is for in its ACCOUNT column, and the console shows it on the login's row.

Every box gets the logins, but never the real tokens. A box holds placeholders, and a proxy on the machine swaps them for the real credentials only in requests to that agent's own hosts, such as `anthropic.com` for Claude. Refreshes happen on the machine, so one box refreshing a login doesn't sign the others out. See the [security model](security.md#credentials) for what this protects and what it doesn't.

`gh` signs in to a [GitHub account](#github-accounts), which gives boxes Git access to your repositories, as private projects need, and the `gh` command.

To sign in again, for a different account or after a provider revokes the login, run `hutch login <agent>` again.

### GitHub accounts

You can sign in to several GitHub accounts. Each is known by its GitHub username, and each project is linked to the one its repository comes from:

```sh
hutch login gh                          # again for each account; or hutch github login --token-stdin
hutch github ls                         # * marks the main account
hutch github set octocat --git-name "Octo Cat" --git-email octo@work.example
hutch project github octocat            # the account this repository's project uses
```

GitHub signs you in as whichever account your browser is signed in to, so switch there before adding another. Signing in to the same account again replaces its login. The first account is the main one, until `hutch github main <account>` chooses another.

A project's boxes clone, build templates, push, run `gh` and commit as its account. Boxes without a project use the main account. The name and email for commits start as your global Git identity for the first account, and as the account's GitHub name and no-reply address for others; `hutch github set` changes them. Your global Git identity (from `hutch user sync`, or the console's Config tab) is used only by boxes without a GitHub account: when none is signed in, or when a box's project isn't linked to one.

Adding a project links its account. In the console, it's the account whose repository you pick. For a pasted URL or `hutch init`, Hutch links the account that can push to the repository, the main one first if several can, and says which. If none can, the project has no account, and its boxes get no GitHub login until you choose one. Signing in to an account links it to every project that has none and that it can push to. `hutch project ls` shows each project's account.

`hutch project github <account>`, or the project's page in the console, changes it to another that can see the repository. Running boxes switch at once and sleeping ones when they wake, and the first account's login stops working in them. Hutch never changes a project's account by itself or tries another when it fails. A repository's `hutch.toml` can't choose the account. `hutch github rm` signs out of an account, unless projects still use it.

To give a box no GitHub at all, leave `gh` out of the [`credentials` setting](configuration.md).

### Credential profiles

A credential profile is a whole set of agent logins: sign-ins, API keys, custom providers, and optionally a default agent and each agent's default model. GitHub is apart from them, so a project's profile and its GitHub account change independently. A machine starts with one, `default`. Make others for work and personal accounts, or for CI:

```sh
hutch auth profile new work                                # --copy-from default copies its API keys, providers and defaults
hutch login claude --profile work
hutch auth set codex --profile work
hutch auth profile set work --default-agent codex --model codex=gpt-6.1-sol
hutch auth profile list                                    # * marks the default profile
hutch new --profile work "Fix the flaky login test"
```

Every `hutch login` and `hutch auth` command takes `--profile`; without it, they use the default profile (`hutch auth profile default <name>` changes which). A box takes exactly one profile's logins, never a mix: a box in `work` gets work's Claude login, and none at all if work has none, rather than another profile's. When one combination of logins is needed often, make it a profile of its own.

A box takes the profile `--profile` names, else its fork source's, else its project's (`hutch init --profile`, `hutch project profile work`, or the Projects page), else its GitHub account's (`hutch github set octocat --profile work`), else the default. A box without a project goes by the main GitHub account. `hutch project ls` says which profile a project takes and where it comes from. The profile a project's template was built in doesn't matter. `hutch project profile --unset` clears a project's own; changing a project's profile leaves its existing boxes on theirs (see [below](#move-a-box-to-another-profile)). With no `--agent` or `--model`, it runs its profile's default agent and that agent's model.

`--copy-from` never copies OAuth sign-ins, so two profiles don't share, and race to rotate, one refresh token. A box forked into another profile loses the login files of the first. `hutch auth profile rename` moves a profile's logins, boxes, projects and GitHub accounts together; `hutch auth profile rm` deletes a profile and its logins, but not the default one or one that boxes, projects or GitHub accounts still take.

#### Switch between a sign-in and an API key

Claude, Codex, and Antigravity can keep a sign-in and an API key in the same profile. The one you add or update last becomes active. Boxes get the active sign-in's login files or the active key's environment variable. The profile keeps both, and `hutch auth status` marks the active one with `*` in the ACTIVE column.

```sh
hutch auth status --profile work
hutch auth use claude api-key --profile work
hutch auth use claude sign-in --profile work --restart
hutch auth rm claude --api-key --profile work
```

The Agents page in the console shows the same selection and lets you switch. New terminals use the newly active credential. Hutch lists running agents' terminals that need a restart. With `--restart`, each opens its conversation picker in a replacement terminal. Open shells retain their original environment, and sleeping boxes pick up the change when they wake. Removing the active API key activates the stored sign-in.

#### Keep several sign-ins

Claude, Codex, Antigravity, and OpenCode (its ChatGPT sign-in) can keep a sign-in to each of several accounts in a profile, such as a personal and a work Claude subscription. `hutch login claude` with another account adds it beside the stored ones and makes it active; signing in again to a stored account updates that one. Accounts are told apart by what the provider says: the email, login or account ID in the ACCOUNT column of `hutch auth status`, which lists every sign-in and marks the active one.

```sh
hutch auth status --profile work
hutch auth use claude work@example.com --profile work   # switch by account
hutch auth rm claude --account me@example.com --profile work
```

`sign-in` in `hutch auth use` is the active sign-in. Removing the active sign-in makes another stored one active. Only the active sign-in is refreshed; another one is refreshed when it becomes active again, if it's due.

Switching from one sign-in to another is live. Boxes only hold placeholders, so the keys proxy swaps in the other account's tokens: a running Claude uses the other account on its next request, with no restart. Running boxes' login files are rewritten to name the other account, and Claude Code re-reads them, so its `/status` shows the other account too. Claude Code asks before a conversation started under one account goes on under another; boxes' `~/.claude.json` approves moves between the profile's Claude sign-ins (`approvedAccountMoves`), so it doesn't ask. Codex and OpenCode are switched live too. OpenCode's API keys stay in use beside whichever ChatGPT sign-in is active, so `hutch auth use opencode <account>` only switches accounts. Codex sends its ChatGPT account ID from `auth.json` with each request, and a running Codex never loads another account's `auth.json`, so the keys proxy sends the active sign-in's account ID in its place; OpenCode sends the one stored with its sign-in, and gets the same. Running boxes keep their Codex files, because Codex saves a token refresh only over the `auth.json` it loaded; until a box next wakes, Codex's own display there names the account it started with. Antigravity's token file names its account, so for it a switch rewrites boxes' login files and lists the terminals to restart, as a switch to the API key does. Switching between a sign-in and the API key always rewrites boxes' files, as above.

The Agents page in the console lists the same sign-ins, switches between them, signs in to another account, and removes one.

OpenCode and pi retain simultaneous credentials for their providers.

#### Move a box to another profile

```sh
hutch profile misty-owl          # the profile it's in
hutch profile misty-owl work     # move it
```

The box keeps its name, files, branch and snapshots, and which logins it was granted; they now come from `work`. The first profile's logins stop working in it at once and their files are removed, so an agent `work` has no login for is signed out. A login you made by hand inside the box stays, until its new profile has one for that agent. A sleeping box isn't woken: it gets the new logins when it wakes. Its GitHub account is its project's and doesn't change. The box page in the console has the same choice, next to **Profile**.

An agent that's already running keeps the login it started with, and its requests fail from then on. Hutch names those terminals and offers to restart each one; it never restarts one unasked. A restarted agent opens its conversation picker in a new terminal, which replaces the old one, so the conversation goes on with the new login. `--restart` restarts them all. Codex and OpenCode each share one background server between their terminals in a box, so starting or restarting one terminal after a move restarts that agent's server for the others too. A shell that was open keeps the API keys in its environment too: open a new one.

If the move fails after the box has changed profile, nothing of the first profile works in it; run the command again, or let the box sleep and wake, to write its logins. A box made without logins has no profile to change. A project's template box can't be moved: it takes its project's profile when it's built.

Logins from before credential profiles, including `<agent>:<name>` ones like `claude:work`, aren't kept: sign in again into a profile. Neither are GitHub logins and Git identities that were part of a profile: run `hutch login gh`, and existing projects are linked as above.

### Antigravity CLI

Sign in with a Google account using `hutch login agy`, or seal a Gemini API key with `hutch auth set agy`. With a Google account, boxes get `~/.gemini/antigravity-cli/antigravity-oauth-token` with placeholders for both tokens, the proxy swaps the real access token only toward Antigravity's Google hosts (`daily-cloudcode-pa.googleapis.com`, `cloudcode-pa.googleapis.com`, `aicode.googleapis.com` for its settings, `oauth2.googleapis.com` for its refresh, and only `/oauth2/` on `www.googleapis.com` for its account lookup), and the machine refreshes the login. With an API key, boxes get a placeholder in `GEMINI_API_KEY` (swapped only toward `generativelanguage.googleapis.com`) and `modelProvider = "gemini"` in `settings.json`. Antigravity keeps conversations in SQLite databases, so they stay in the box: `hutch cloud` and `hutch local` don't move them. `hutch models` lists the IDs `--model` takes.

### Which models

`hutch models` lists the models each login and custom provider offers, and which agents can run each; `--json` prints them as `GET /v1/models` and the `hutch_list_models` MCP tool return them. The console's new-box form offers the same. Each list says where it came from:

- `agent`: the agent's own list (`agy models`, `codex debug models`, `opencode models`, `pi --list-models`), run in the machine's default template when it's built.
- `catalog`: for Claude Code, which can't list its models, the `anthropic/` IDs that both pi's and OpenCode's own lists name, without the prefix. hutchd never sends a subscription sign-in to Anthropic itself, so this is a Claude subscription's list. It isn't limited to what your plan offers, and it's only as new as the last default template build.
- `provider`: the provider's model list, which the machine fetches with the sealed key, for a Claude Code API key and custom providers. Only model IDs come back, kept for five minutes. If the fetch fails, Claude Code keeps its `catalog` list, with a note.
- `adapter`: the adapter's `models`, when none of these is there; a note says why. Claude Code's aliases, like `opus`, are listed after its other models.

A custom provider's list is its own model IDs. OpenCode and pi name a model with its protocol in front, like `anthropic/claude-opus-5-5`.

### Custom providers

In the console, open **Agents → Custom provider** and enter a name, protocol,
HTTPS base URL, and API key. Use the base URL for the protocol your agent speaks.

| Gateway | Anthropic base URL | OpenAI base URL |
| --- | --- | --- |
| OpenRouter | `https://openrouter.ai/api` | `https://openrouter.ai/api/v1` |
| Vercel AI Gateway | `https://ai-gateway.vercel.sh` | `https://ai-gateway.vercel.sh/v1` |
| DeepSeek | `https://api.deepseek.com/anthropic` | `https://api.deepseek.com` |

With `--provider`, Pi requires `--model` with an ID in the provider's format, such as `openai/gpt-4o-mini` for OpenRouter. Hutch adds a `hutch-<name>` entry to `~/.pi/agent/models.json` with the provider URL, selected model, and a keys-proxy placeholder. Pi's built-in provider settings stay intact. Antigravity talks only to Google and refuses custom providers before creating a box or starting a terminal.

### Which boxes get which logins

`credentials` decides which of its profile's logins a project's boxes get; `["*"]`, the default, means all of them. A project can ask for less in its `hutch.toml`; it can't grant itself more than your own config allows. See [configuration](configuration.md#grants).

## Bring your config

```sh
hutch user sync      # preview, then apply
hutch user status    # what boxes get now
```

Sync copies the following files and your Git name and email into every new box. It shows the changes before applying them. Running boxes keep their existing config.

| Agent | Paths synced |
| --- | --- |
| Claude Code | Under `~/.claude/`, `CLAUDE.md`, `settings.json`, `keybindings.json`, `skills/`, `agents/`, `commands/`, `rules/`, `output-styles/`, `themes/`, `workflows/`, and the plugin records `plugins/installed_plugins.json` and `plugins/known_marketplaces.json`. From `~/.claude.json`, only user-scoped `mcpServers`. |
| Codex | Under `~/.codex/`, `config.toml`, `AGENTS.md`, `AGENTS.override.md`, `hooks.json`, `rules/`, and `skills/`. |
| OpenCode | Under `~/.config/opencode/`, `opencode.json`, `opencode.jsonc`, `cli.json`, `AGENTS.md`, `skills/`, `plugins/`, `agents/`, `commands/`, legacy `command/`, and `themes/`. |
| Pi | Under `~/.pi/agent/`, `settings.json`, `AGENTS.md`, `AGENTS.override.md`, `SYSTEM.md`, `APPEND_SYSTEM.md`, `keybindings.json`, `mcp.json`, `skills/`, `prompts/`, `extensions/`, and `themes/`. |
| Antigravity | `theme`, `model`, and `effort` from `~/.gemini/antigravity-cli/settings.json`. User instructions in `~/.gemini/{AGENTS,GEMINI}.md` and `~/.gemini/config/{AGENTS,GEMINI}.md`. Under `~/.gemini/config/`, `rules/`, `agents/`, `hooks.json`, `skills.json`, `skills/`, and `mcp_config.json`. Also `~/.gemini/antigravity-cli/skills/` and `~/.gemini/skills/`. |
| Shared skills | `~/.agents/skills/` is copied once and available to agents that use it. |

The ordinary configuration layer is capped at 50 MiB. Sync skips `.trash/`, Claude's downloaded `skills/synced/`, and the Claude plugin cache. When a template builds, Hutch uses Claude Code to add the known marketplaces and install the user-scoped plugins listed in the synced records. Claude writes fresh records and caches for the box. A marketplace or plugin that fails to install produces a build warning. Provide local marketplace files and dependencies through `user-setup.sh`, which runs before plugin restoration. [Claude Code plugin loading reference](https://code.claude.com/docs/en/plugins/loading)

Credential files and runtime state stay on this computer. That includes Claude's `.credentials.json`, `history.jsonl`, `projects/`, `sessions/`, `file-history/`, and `backups/`; Codex's `auth.json`, SQLite databases, and `sessions/`; OpenCode's authentication and session data; Pi's `auth.json` and `models.json`; and Antigravity's OAuth token and installed plugin state. Hutch generates Pi's provider settings in the box when requested.

Sync copies the contents of symlinks that resolve inside your home to the link's path. It warns when it encounters a loop, a dangling link, or a link that leaves your home. For Claude command hooks and the status line, sync also copies literal file and directory paths under home, including paths written with `~/`, `$HOME/`, and `${HOME}/`. It warns when a referenced path is missing. Use `user-setup.sh` for interpreters, utilities, and files that commands find dynamically.

Paths under your home directory are rewritten to the box's. Sync warns about anything that can't work in a box, such as a macOS path in a config file. It leaves out an agent's gateway settings when the gateway is on this computer's loopback, like `ANTHROPIC_BASE_URL=http://127.0.0.1:8317`, and boxes use their own login instead. A remote HTTPS gateway's token, API key and credential headers (`ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_API_KEY`, `ANTHROPIC_CUSTOM_HEADERS`) stay on the machine: boxes get placeholders, which the keys proxy swaps for the real values only toward that gateway's host. A gateway over plain `http://` is left out, since the proxy can't protect it. Other secrets in the settings' `env`, named like `*_TOKEN`, `*_KEY`, `*_SECRET` or `*_PASSWORD`, are left out of boxes with a warning; use `hutch auth set` for those.

For tools of your own in every box, put a script at `~/.config/hutch/user-setup.sh`. It travels with sync and runs as `dev` in every template build, after the agents are installed. A project template with older agent installs, Claude plugin records, or a different `user-setup.sh` gets the current setup in the background: the next box from it starts as before, and the template is re-snapshotted with the agents installed, so the boxes after that have them.

## MCP servers

MCP servers configured in your agent's user config come with sync, and run inside the box, natively in the agent. Hutch doesn't need an agent SDK.

- **Remote HTTP servers** need a URL reachable from the box, and their own authentication.
- **Local (stdio) servers** need their command and runtime installed in the box, through the project's Dockerfile or `user-setup.sh`. A command on your computer isn't in the box.

Claude's project-local servers in `~/.claude.json` aren't copied. Use user-scoped servers, or a `.mcp.json` committed to the repository.

### Keys for MCP servers

Hutch seals MCP environment values and headers with the logins. This includes OpenCode's `environment` and `headers` fields in either config file and Pi's `env` and `headers` in `mcp.json`. Boxes get placeholders for credentials the proxy can swap. For a local server, tell Hutch which HTTPS hosts it sends its key to, so the proxy swaps the placeholder there:

```sh
hutch config set mcp_hosts.github api.github.com
hutch user sync
```

Bare host names mean port 443; `api.example.com:8443` names another. Without known hosts, the server's keys stay real in the box, and sync warns. Plain HTTP, other protocols, and short or non-token secrets also stay real.

The server's HTTP client must honor `HTTPS_PROXY` and trust the machine's CA. Hutch turns on Node 24's proxy support and sets the CA bundle for common Python clients. Older Node versions and libraries that ignore proxy settings need a proxy-aware wrapper.

Some fields are secret but can't be swapped, such as Codex's `oauth.client_secret`: an adapter lists them as `raw_secrets`. They're stored encrypted and sent only to granted boxes, but they're real there, and sync and doctor warn.

### MCP servers with OAuth

An MCP server's own OAuth sign-in is separate from the agent's login. Sign in with the agent inside the box; your computer's keychain and token caches aren't copied. The tokens stay in the box and its snapshots, so copying a signed-in box copies them too, which can break a server that rotates its refresh tokens: sign in separately in boxes that need to be independent.

A local AWS server like `mcp-proxy-for-aws` needs `uvx` and its own AWS sign-in inside the box; your computer's AWS profile doesn't come with it. Don't put long-lived AWS keys in agent config.

### Check

`hutch doctor` checks logins, their placeholders, and MCP key hosts, without waking boxes or contacting providers. `hutch doctor --template` also starts each MCP server in a fresh build and lists its tools. Neither proves a provider still accepts a login: the agent itself is the check.

## Another agent

An adapter is a TOML file describing an agent's CLI. Put yours in `~/.config/hutch/agents/<name>.toml`, then run `hutch user sync`. This example shows the fields for a made-up agent; check each against your agent's own documentation:

```toml
name    = "myagent"
install = "npm install -g myagent@1.4.0"     # runs as dev in template builds
start   = "myagent {prompt}"                  # split on spaces; use a wrapper script for shell syntax. "--prompt={prompt}" passes it as a flag, left out with no prompt
autonomy = { full = ["--yes"], ask = [] }     # flags for each autonomy setting
model   = "--model {model}"
models  = ["fast", "smart"]                   # offered when it has no list of its own; and its own aliases
list_models = "myagent models --plain"        # its own list, one ID a line, run in default template builds with no login
# models_from = { agents = ["pi"], prefix = "myagent/" }   # instead of list_models: the IDs these agents' own lists give under prefix
pick    = "myagent sessions"                  # its own picker, for a terminal whose agent exited
login   = "myagent login"
no_custom_providers = true                   # refuse --provider. Otherwise, omitted protocols allow any custom provider.

# Where its login lives, and which fields are secret: boxes get placeholders.
credentials = [{ file = "~/.myagent/auth.json", secrets = ["access_token", "refresh_token"] }]
hosts       = ["myagent.dev"]                 # where the proxy may use the real values, subdomains too
token_url   = "https://auth.myagent.dev/oauth/token"   # where its login refreshes: on one of its hosts

config = ["~/.myagent/config.toml"]           # copied by hutch user sync
```

Optional metadata returned by `GET /v1/agents`:

- `display_name` is the agent's user-facing name. `display_order` is a positive integer, with lower numbers first. The built-ins use 1–5.
- `providers` maps built-in provider IDs to the credential kinds the agent supports natively, for example `providers = { anthropic = ["key", "sign-in"] }`.
- `protocols` lists the wire protocols for generic endpoints, for example `protocols = ["anthropic", "openai"]`.

For an agent that accepts multiple API keys, add an `[api_keys.<slot>]` table for each key, with its `env` and `hosts`. The console shows slots in declaration order. A slot can set an optional `label` for its row and a `key_url` for the **Get a key** link. By default, the row uses the slot name and has no link.

A custom agent runs and signs in like a built-in one. Moving its conversation with `hutch cloud` and `hutch local` needs a transcript format Hutch reads: Claude Code's, Codex's, OpenCode's or pi's. OpenCode keeps sessions in a database, so they move through its own export and import: that needs `curl` and the same OpenCode major version on both sides, since OpenCode 1 and 2 can't import each other's sessions. Boxes install OpenCode 2.
