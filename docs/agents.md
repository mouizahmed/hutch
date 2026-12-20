# Agents, logins, and MCPs

Hutch runs each agent's own CLI in a box, as you would on your computer. This page covers signing agents in, bringing your agent config and MCP servers into boxes, and adding an agent Hutch doesn't know. Antigravity CLI (`agy`), Claude Code, Codex, OpenCode, pi, and the GitHub CLI are built in.

## Log in

```sh
hutch login anthropic       # Claude subscription; openai for ChatGPT, google for Antigravity
hutch auth set openrouter   # enter one provider API key
hutch auth status           # providers, credentials, accounts and agents
```

A provider is where model requests go. Its API key is stored once per credential profile and shared by agents that can use it. Sign-ins belong to providers too: Anthropic's Claude sign-in is for Claude and OpenCode, OpenAI's ChatGPT sign-in is shared by Codex and OpenCode, and Google's sign-in is for Antigravity. Agent names such as `claude`, `codex`, `opencode` and `agy` are sign-in aliases. `hutch login gh` manages [GitHub accounts](#github-accounts) separately.

The machine performs sign-in and seals credentials. Granted boxes receive placeholders, and the keys proxy substitutes the real credentials only toward their allowed hosts. Refreshes happen on the machine. See [security](security.md#credentials) for the limits of this protection. The console's Agents page manages the same credentials under **Providers**.

| Provider | Native agents | Agents using an endpoint |
| --- | --- | --- |
| `anthropic` | Claude, OpenCode, pi | — |
| `openai` | Codex, OpenCode, pi | — |
| `google` | Antigravity, OpenCode, pi | Codex |
| `openrouter` | OpenCode, pi | Claude, Codex |
| `xai` | OpenCode, pi | Codex |
| `mistral` | OpenCode, pi | Codex |

Native agents use their provider integration; endpoint agents use a compatible protocol and the provider's API key. Subscription sign-ins are restricted to the agents above, even when another agent can use the provider's endpoint.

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

A credential profile holds provider sign-ins, API keys and custom providers, and optionally a default agent and each agent's default provider and model. GitHub is apart from them, so a project's profile and its GitHub account change independently. A machine starts with one, `default`. Make others for work and personal accounts, or for CI:

```sh
hutch auth profile new work                                # --copy-from default copies its API keys, providers and defaults
hutch login anthropic --profile work
hutch auth set openai --profile work
hutch auth profile set work --default-agent codex --model codex=gpt-6.1-sol --provider codex=openai
hutch auth profile list                                    # * marks the default profile
hutch new --profile work "Fix the flaky login test"
```

Every `hutch login` and `hutch auth` command takes `--profile`; without it, they use the default profile (`hutch auth profile default <name>` changes which). A box takes exactly one profile's logins, never a mix: a box in `work` gets work's Claude login, and none at all if work has none, rather than another profile's. When one combination of logins is needed often, make it a profile of its own.

A box takes the profile `--profile` names, else its fork source's, else its project's (`hutch init --profile`, `hutch project profile work`, or the Projects page), else its GitHub account's (`hutch github set octocat --profile work`), else the default. A box without a project goes by the main GitHub account. `hutch project ls` says which profile a project takes and where it comes from. The profile a project's template was built in doesn't matter. `hutch project profile --unset` clears a project's own; changing a project's profile leaves its existing boxes on theirs (see [below](#move-a-box-to-another-profile)). With no `--agent` or `--model`, it runs its profile's default agent and that agent's model.

`--copy-from` never copies OAuth sign-ins, so two profiles don't share, and race to rotate, one refresh token. A box forked into another profile loses the login files of the first. `hutch auth profile rename` moves a profile's logins, boxes, projects and GitHub accounts together; `hutch auth profile rm` deletes a profile and its logins, but not the default one or one that boxes, projects or GitHub accounts still take.

#### Choose a provider and account

Each agent has a default provider in a profile. Set it with `hutch auth profile set work --provider claude=openrouter`, or choose one for a thread or run with `--provider openrouter`. Hutch uses a native integration or a compatible endpoint and rejects unsupported combinations. When multiple endpoint protocols match, Claude-family models use Anthropic's protocol and other models use OpenAI's. Without a model, Hutch uses the adapter's protocol order. For pi and OpenCode, a provider prefix in `--model` implies the provider and must agree with an explicit native `--provider`. Through OpenRouter or a custom provider the whole model ID is the gateway's, so `--provider openrouter --model google/gemma-4-31b-it:free` works. Without either choice Hutch uses the profile's agent default; if it no longer resolves, the agent uses its own credentials. OpenCode with no model runs its adapter's model for the provider (`openai/gpt-6.1-sol`, `anthropic/claude-sonnet-5-5`); other providers need `--model`.

A provider may have both an API key and sign-ins. The key is shared by supported agents; subscriptions are used only by their supported agents. Set the credential explicitly with `hutch auth profile set work --provider claude=anthropic:sign-in` or `--provider claude=anthropic:key`. A plain provider name keeps its current credential kind. Sealing a key or adding an account keeps the current kind when a credential is already available. `hutch auth status` and the console show each agent's credential and the wire protocol for endpoint routes.

OpenCode uses the Claude sign-in through its own `claude-agent` integration, which runs Claude Code in the box, so it's Claude Code's sign-in: offered once Claude Code has a sign-in, even while Claude Code itself uses the key, and used by OpenCode when it's chosen (`--provider opencode=anthropic:sign-in`) or when there's no Anthropic key. Its threads then run without `ANTHROPIC_API_KEY`, on their own OpenCode server rather than the box's shared one, and take Claude Code's model aliases: `anthropic/claude-sonnet-5-5` runs as `claude-agent/sonnet`, and a model without one of `fable`, `opus`, `sonnet` or `haiku` is refused. Switching the Claude account switches it for both. A box whose OpenCode has no `claude-agent` refuses the thread and says so, rather than falling back to the key.

Sign in again to add another account, or update an existing one. Select or remove an account by its displayed identity:

```sh
hutch login anthropic --profile work
hutch auth use anthropic work@example.com --profile work
hutch auth rm anthropic --account me@example.com --profile work
hutch auth rm anthropic --api-key --profile work
```

A provider can hold several API keys in a profile, told apart by their last four characters. `hutch auth set` adds a key and makes it the one in use; the earlier keys stay. Boxes keep the same placeholder, so switching changes which real key the proxy sends and no box needs restarting:

```sh
hutch auth set anthropic --profile work
hutch auth use anthropic --key a1b2 --profile work
hutch auth rm anthropic --api-key --hint a1b2 --profile work   # without --hint, the key in use
```

Two different keys can't end in the same four characters. Removing the key in use switches to another, if one is left.

Switching accounts updates running boxes. Claude, Codex and OpenCode can switch live; Antigravity may need its terminal restarted. Hutch reports affected terminals and `--restart` restarts them on their conversation picker. Open shells retain their original environment; sleeping boxes pick up changes on wake. The console's Providers section also manages accounts and keys.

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

Sign in with a Google account using `hutch login google`, or seal a Gemini API key with `hutch auth set google`. With a Google account, boxes get `~/.gemini/antigravity-cli/antigravity-oauth-token` with placeholders for both tokens, the proxy swaps the real access token only toward Antigravity's Google hosts (`daily-cloudcode-pa.googleapis.com`, `cloudcode-pa.googleapis.com`, `aicode.googleapis.com` for its settings, `oauth2.googleapis.com` for its refresh, and only `/oauth2/` on `www.googleapis.com` for its account lookup), and the machine refreshes the login. With an API key, boxes get a placeholder in `GEMINI_API_KEY` (swapped only toward `generativelanguage.googleapis.com`) and `modelProvider = "gemini"` in `settings.json`. Antigravity keeps conversations in SQLite databases, so they stay in the box: `hutch cloud` and `hutch local` don't move them. `hutch models` lists the IDs `--model` takes.

### Which models

`hutch models` lists the models each login and custom provider offers, and which agents can run each; `--json` prints them as `GET /v1/models` and the `hutch_list_models` MCP tool return them. The console's new-box form offers the same. Each list says where it came from:

- `agent`: the agent's own list (`agy models`, `codex debug models`, `opencode models`, `pi --list-models`), run in the machine's default template when it's built. The template has no sign-in, and Antigravity's and Codex's sign-ins offer other models than their API keys, so for those the list is replaced by the one the agent prints in a box with the profile's sign-in. That list is taken when a thread starts there, at most hourly, and is used until the first one runs.
- `catalog`: for Claude Code, which can't list its models, the `anthropic/` IDs that both pi's and OpenCode's own lists name, without the prefix. hutchd never sends a subscription sign-in to Anthropic itself, so this is a Claude subscription's list. It isn't limited to what your plan offers, and it's only as new as the last default template build.
- `provider`: the provider's model list, which the machine fetches with the sealed key, for a Claude Code API key and custom providers. Only model IDs come back, kept for five minutes. If the fetch fails, Claude Code keeps its `catalog` list, with a note.
- `adapter`: the adapter's `models`, when none of these is there; a note says why. Claude Code's aliases, like `opus`, are listed after its other models.

A custom provider's list is its own model IDs. OpenCode and pi name a model with its protocol in front, like `anthropic/claude-opus-5-5`.

### Custom providers

In the console, open **Agents → Providers** and add a custom provider with a name, protocol, HTTPS base URL and API key. Or use the CLI:

```sh
hutch auth provider add gateway --protocol openai --base-url https://ai-gateway.vercel.sh/v1
hutch auth provider ls
hutch new --agent codex --provider gateway "Review this change"
hutch auth provider rm gateway
```

Vercel AI Gateway, DeepSeek and LiteLLM can be configured as custom providers. OpenRouter is built in. Choose a base URL for a protocol the agent supports. Pi requires `--model` with a custom provider; Hutch adds a `hutch-<name>` entry to `~/.pi/agent/models.json`. Antigravity accepts only Google and refuses custom providers.

### HTTP APIs (`protocol: http`)

Seal keys for non-LLM HTTPS APIs (such as Stripe, Resend, or Linear REST) as custom providers with `--protocol http`:

```sh
hutch auth provider add stripe --protocol http --base-url https://api.stripe.com [--header Authorization] [--env STRIPE_API_KEY] [--profile work]
hutch auth provider ls --profile work
hutch auth set stripe --profile work          # rotate key (existing keys stay for auth use --key)
hutch auth provider rm stripe --profile work
```

Running boxes granted the provider (for example via `work:*` or `work:provider/stripe`) receive `<ENV>=<placeholder>` and `<NAME>_BASE_URL=<base url>` in `/etc/hutch/env`. `--env` defaults to `<NAME>_API_KEY` with the name upper-cased (`-` and `.` become `_`). Adding, rotating, or removing a key updates `/etc/hutch/env` on running boxes without a restart. The keys proxy swaps the placeholder only on requests to the base URL's host, in the configured header (`Authorization: Bearer` by default).

`http` providers are never agent providers: they are rejected by `--provider` and agent defaults, and they do not appear in any agent's usable-provider list or model lists. They appear in their own **HTTP APIs** group on **Agents → Providers** in the console, in `GET /v1/providers` (with `protocol`, `hosts`, and `key_env`, never the key), and in `hutch_list_providers` in MCP.

### Which boxes get which logins

`credentials` decides which logins a project's boxes get; agent grants can also grant keys for their native providers, and custom providers use `provider/<name>`. Provider credentials come from the box's profile; `["*"]`, the default, means all of them. A project can ask for less in its `hutch.toml`; it can't grant itself more than your own config allows. See [configuration](configuration.md#grants).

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
# sign_in_list_models = "myagent models"     # its list as its sign-in offers it, run in a box with the sign-in when a thread starts
# models_from = { agents = ["pi"], prefix = "myagent/" }   # instead of list_models: the IDs these agents' own lists give under prefix
pick    = "myagent sessions"                  # its own picker, for a terminal whose agent exited
login   = "myagent login"
no_custom_providers = true                   # refuse --provider. Otherwise, omitted protocols allow any custom provider.
provider_needs_model = true                  # --provider without --model is an error: the agent can't pick a model from the endpoint.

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

Declare native providers in `providers` and compatible endpoint protocols in `protocols`. Hutch shares each built-in provider key across the agents that support it.

A custom agent runs and signs in like a built-in one. Moving its conversation with `hutch cloud` and `hutch local` needs a transcript format Hutch reads: Claude Code's, Codex's, OpenCode's or pi's. OpenCode keeps sessions in a database, so they move through its own export and import: that needs `curl` and the same OpenCode major version on both sides, since OpenCode 1 and 2 can't import each other's sessions. Boxes install OpenCode 2.
