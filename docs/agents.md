---
title: "Agents, logins, and MCPs"
description: "Sign agents in, choose providers and models, and bring your config and MCP servers into boxes."
---

Hutch runs each agent's own CLI in a box, as you would on your computer. This page covers signing agents in, and bringing your agent config and MCP servers into boxes. Antigravity CLI (`agy`), Claude Code, Codex, OpenCode, pi, and the GitHub CLI are built in.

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
| `deepseek` | OpenCode, pi | Claude |
| `openrouter` | OpenCode, pi | Claude, Codex |
| `opencode-go` (OpenCode Go) | OpenCode | Claude, Codex, pi |
| `vercel` (AI Gateway) | OpenCode | Claude, Codex, pi |

Native agents use their provider integration; endpoint agents use a compatible protocol and the provider's API key. OpenCode Go also accepts account sign-ins through its endpoints. Other subscription sign-ins are restricted to the agents above.

### OpenCode Go

[OpenCode Go](https://opencode.ai/docs/go/) is a monthly subscription to a set of coding models with one shared allowance. Sign in to your OpenCode account, then choose Go and a model:

```sh
hutch login opencode-go
hutch new --agent opencode --provider opencode-go --model kimi-k3 "Fix the flaky login test"
hutch new --agent claude --provider opencode-go --model kimi-k3 "Fix the flaky login test"
```

OpenCode, Claude Code, Codex and pi can use it; Antigravity accepts only Google. OpenCode uses its own `opencode-go` provider, the others Go's Anthropic or OpenAI endpoint. Name a model with `--model`: without one, Claude Code and Codex ask Go for their own default models, which it may not have. Claude Code also runs background tasks on a Claude Haiku model, which counts against the same allowance. On any provider but OpenAI, Codex runs without ChatGPT's apps, and sends the description of every MCP tool with each request: several MCP servers can add 100,000 tokens to each. You can also add an API key with `hutch auth set opencode-go`.

OpenCode also sells pay as you go, billed per request from a balance, with the same kind of key. Hutch supports only Go: the keys proxy puts the key only into requests to `opencode.ai/inference/go/`, so a box can't spend the balance with it. A box holding this key has it as `OPENCODE_API_KEY`, so OpenCode's `opencode/` models, free ones included, don't work there. When the Go allowance is used up, the agent shows OpenCode's error. If **Use balance** is on in the OpenCode Console, OpenCode itself charges further Go requests to your balance.

### GitHub accounts

You can sign in to several GitHub accounts. Each is known by its GitHub username, and each environment uses one of them:

```sh
hutch login gh                          # again for each account; or hutch github login --token-stdin
hutch github ls                         # * marks the main account
hutch github set octocat --git-name "Octo Cat" --git-email octo@work.example
hutch env github octocat                # the account this repository's environment uses
hutch github box <box> octocat          # the account of a box without an environment, or none
```

GitHub signs you in as whichever account your browser is signed in to, so switch there before adding another. Signing in to the same account again replaces its login. The first account is the main one, until `hutch github main <account>` chooses another.

An environment's boxes clone, build templates, push, run `gh` and commit as its account. Boxes without an environment use the main account, unless you choose another for them. The name and email for commits start as your global Git identity for the first account, and as the account's GitHub name and no-reply address for others; `hutch github set` changes them. Your global Git identity (from `hutch user sync`, or the console's Config tab) is used only by boxes without a GitHub account: when none is signed in, when a box's environment isn't linked to one, or when you chose none for the box.

A new environment uses the account you name, in the console's **Add environment** dialog or with `--github`, else the main one. The account has to be able to see every one of the environment's repositories. If it can't, Hutch makes nothing and says which of your accounts can. If it can read a repository but not push to it, as with someone else's public one, the environment is made and Hutch says so. An environment's boxes all use one account: for another account's repositories, use another environment, or invite the account to them on GitHub. In the console, each list of repositories says whose it is, one the account can't push to is marked read only, and choosing another account in **Add environment** drops what you picked from the first one's list. `hutch env ls` shows each environment's account. [Isolated environments](templates.md#isolated-environments) never have one.

With no account signed in, an environment has none, and its boxes can only read public repositories. The first account you sign in to is given to those environments, where it can see their repositories.

`hutch env github <account>`, or the environment's page in the console, changes it to another that can see its repositories; the console names the ones an account can't see or push to. Running boxes switch at once and sleeping ones when they wake, and the first account's login stops working in them. Hutch never changes an environment's account by itself or tries another when it fails. A repository's `hutch.toml` can't choose the account. `hutch github rm` signs out of an account, unless environments use it or boxes or snapshots were given it: it names them.

A box without an environment uses the main account, and follows it when you make another one the main. To choose another for it, or none, use `hutch new --github <account>` (or `none`) or the console's new-box dialog, and later `hutch github box <box> <account>` (or `none`) or the box's Settings. In the console, **Add repository** chooses it too: the box gets the account the dialog shows, and keeps the one it had if the repository can't be added. A running box switches at once and a sleeping one when it wakes, and nothing of the first account stays in it. An account that can't see a repository already in the box is refused; a sleeping box isn't woken to ask it which it has, so check that yourself. Forks and snapshots keep what you chose for the box. A box of an environment always uses the environment's.

To give a box no GitHub at all, leave `gh` out of the [`credentials` setting](configuration.md).

### Credential profiles

A credential profile holds provider sign-ins, API keys and custom providers, and optionally a default agent and each agent's default provider, model and [reasoning effort](#reasoning-effort). GitHub is apart from them, so an environment's profile and its GitHub account change independently. A machine starts with one, `default`. Make others for work and personal accounts, or for CI:

```sh
hutch auth profile new work                                # --copy-from default copies its API keys, providers and defaults
hutch login anthropic --profile work
hutch auth set openai --profile work
hutch auth profile set work --default-agent codex --model codex=gpt-6.1-sol --provider codex=openai
hutch auth profile list                                    # * marks the default profile
hutch new --profile work "Fix the flaky login test"
```

Every `hutch login` and `hutch auth` command takes `--profile`; without it, they use the default profile (`hutch auth profile default <name>` changes which). A box takes exactly one profile's logins, never a mix: a box in `work` gets work's Claude login, and none at all if work has none, rather than another profile's. When one combination of logins is needed often, make it a profile of its own.

A box takes the profile `--profile` names, else its fork source's, else its environment's (`hutch init --profile`, `hutch env profile work`, or the Environments page), else the default. `hutch env ls` says which profile an environment takes and where it comes from. The profile an environment's template was built in doesn't matter. `hutch env profile --unset` clears an environment's own; changing an environment's profile leaves its existing boxes on theirs (see [below](#move-a-box-to-another-profile)). With no `--agent` or `--model`, it runs its profile's default agent and that agent's model.

`--copy-from` never copies OAuth sign-ins, so two profiles don't share, and race to rotate, one refresh token. A box forked into another profile loses the login files of the first. `hutch auth profile rename` moves a profile's logins, boxes and environments together; `hutch auth profile rm` deletes a profile and its logins, but not the default one or one that boxes or environments still take.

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

The box keeps its name, files, branch and backups, and which logins it was granted; they now come from `work`. The first profile's logins stop working in it at once and their files are removed, so an agent `work` has no login for is signed out. A login you made by hand inside the box stays, until its new profile has one for that agent. A sleeping box isn't woken: it gets the new logins when it wakes. Its GitHub account is its environment's and doesn't change. The box's **Settings** tab in the console has the same choice.

An agent that's already running keeps the login it started with, and its requests fail from then on. Hutch names those terminals and offers to restart each one; it never restarts one unasked. A restarted agent opens its conversation picker in a new terminal, which replaces the old one, so the conversation goes on with the new login. `--restart` restarts them all. Codex and OpenCode each share one background server between their terminals in a box, so starting or restarting one terminal after a move restarts that agent's server for the others too. A shell that was open keeps the API keys in its environment too: open a new one.

If the move fails after the box has changed profile, nothing of the first profile works in it; run the command again, or let the box sleep and wake, to write its logins. A box made without logins has no profile to change. An environment's template box can't be moved: it takes its environment's profile when it's built.

Logins from before credential profiles, including `<agent>:<name>` ones like `claude:work`, aren't kept: sign in again into a profile. Neither are GitHub logins and Git identities that were part of a profile: run `hutch login gh`, and existing environments are linked as above.

### Antigravity CLI

Sign in with a Google account using `hutch login google`, or seal a Gemini API key with `hutch auth set google`. With a Google account, boxes get `~/.gemini/antigravity-cli/antigravity-oauth-token` with placeholders for both tokens, the proxy swaps the real access token only toward Antigravity's Google hosts (`daily-cloudcode-pa.googleapis.com`, `cloudcode-pa.googleapis.com`, `aicode.googleapis.com` for its settings, `oauth2.googleapis.com` for its refresh, and only `/oauth2/` on `www.googleapis.com` for its account lookup), and the machine refreshes the login. With an API key, boxes get a placeholder in `GEMINI_API_KEY` (swapped only toward `generativelanguage.googleapis.com`) and `modelProvider = "gemini"` in `settings.json`. Antigravity keeps conversations in SQLite databases, so they stay in the box: `hutch cloud` and `hutch local` don't move them. `hutch models` lists the IDs `--model` takes.

### Which models

`hutch models` lists the models each login and custom provider offers, and which agents can run each; `--json` prints them as `GET /v1/models` and the `hutch_list_models` MCP tool return them. The console's new-box form offers the same. Each list says where it came from:

- `agent`: the agent's own list (`agy models`, `codex debug models`, `opencode models`, `pi --list-models`), run in the machine's default template when it's built. The template has no sign-in, and Antigravity's and Codex's sign-ins offer other models than their API keys, so for those the list is replaced by the one the agent prints in a box with the profile's sign-in. That list is taken when a thread starts there, at most hourly, and is used until the first one runs.
- `catalog`: for Claude Code, which can't list all its models, the `anthropic/` IDs that both pi's and OpenCode's own lists name, without the prefix. hutchd never sends a subscription sign-in to Anthropic itself, so this is a Claude subscription's list. It isn't limited to what your plan offers, and it's only as new as the last default template build.
- `provider`: the provider's model list, which the machine fetches with the sealed key, for a Claude Code API key, custom providers, and built-in ones that an agent reaches through an endpoint, like OpenRouter. Only model IDs come back, kept for five minutes. If the fetch fails, Claude Code keeps its `catalog` list, with a note.
- `adapter`: the adapter's `models`, when none of these is there; a note says why. Claude Code's aliases, like `opus`, are listed after its other models.

A custom provider's list is its own model IDs. OpenCode and pi name a model with its protocol in front, like `anthropic/claude-opus-5-5`.

### Reasoning effort

Everywhere you can choose a model you can choose how hard it thinks: `--reasoning-effort` on `hutch new`, `hutch terminal` and `hutch run`, `reasoning_effort` in [`/v1` and MCP](api-and-mcp.md), and a picker beside the model in the console. A credential profile can save one per agent, which an explicit choice overrides:

```sh
hutch new --agent codex --model gpt-6.1-sol --reasoning-effort high "Fix the flaky login test"
hutch auth profile set work --reasoning-effort codex=high    # codex= removes it
```

The level goes to the agent unchanged: Codex's `model_reasoning_effort`, Claude Code's and Antigravity's `--effort`, pi's `--thinking`, and for OpenCode a variant of the model (`provider/model#high`). It applies to terminals, headless runs and resumed sessions, and can't be combined with `--cmd`.

Which levels a model takes comes from the agent or the provider, and `hutch models` lists them: Codex's, pi's and OpenCode's model lists, Claude Code for its aliases and the models they stand for, Anthropic's model list for an API key or an Anthropic endpoint, and Antigravity's model names. A level a model is known not to take, chosen or saved, is refused before anything starts, naming the levels it takes. Where a model's levels can't be read, such as most models of a custom provider, Hutch lists none and passes on what you ask for; the agent may then ignore or replace a level it doesn't know.

- Most Antigravity model names end in a level, like `gemini-4-neon-high`, and take only that one. Name the model without it, like `gemini-4-neon`, to choose.
- OpenCode takes an effort only as part of a model, so name one with `--model` or save one in the profile. Its resumed terminals keep the session's own.
- A resumed session's model is its own, so Hutch can't check a level against it.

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

`credentials` decides which logins an environment's boxes get; agent grants can also grant keys for their native providers, and custom providers use `provider/<name>`. Provider credentials come from the box's profile; `["*"]`, the default, means all of them. An environment can ask for less in its `hutch.toml`; it can't grant itself more than your own config allows. See [configuration](configuration.md#grants).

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

For tools of your own in every box, put a script at `~/.config/hutch/user-setup.sh`. It travels with sync and runs as `dev` in every template build, after the agents are installed. An environment's template with older agent installs, Claude plugin records, or a different `user-setup.sh` gets the current setup in the background: the next box from it starts as before, and the template is published again with the agents installed, so the boxes after that have them.

## MCP servers

MCP servers configured in your agent's user config come with sync, and run inside the box, natively in the agent. Hutch doesn't need an agent SDK.

- **Remote HTTP servers** need a URL reachable from the box, and their own authentication.
- **Local (stdio) servers** need their command and runtime installed in the box, through the recipe's Dockerfile or `user-setup.sh`. A command on your computer isn't in the box.

Claude's project-local servers in `~/.claude.json` aren't copied. Use user-scoped servers, or a `.mcp.json` committed to the repository.

### The desktop server

In a box with [a desktop](templates.md#a-desktop), Antigravity, Claude Code, Codex, OpenCode and pi each have an MCP server named `desktop`, with nothing to set up. It's [CUA's driver](https://github.com/trycua/cua) 0.91.1, and it runs in the box. Its two tools, `apps` and `computer`, let an agent choose a window, read its controls, see it, click and type: enough to open the program it just built and try it. A `desktop` skill for Claude Code, OpenCode and Codex tells them to use the command line first, agent-browser for web pages, and this for other windows.

- **It has no login** and sends nothing out of the box: CUA's telemetry is off. Boxes of an [isolated environment](templates.md#isolated-environments) have it too.
- **An agent that was already running** when the box [was given its desktop](boxes.md#add-a-desktop) has it from its next session.
- **A server of yours named `desktop`**, synced or shared with `hutch mcp add`, is kept instead.
- **It waits for you.** While you use the pointer or keyboard in [the desktop's page](networking.md#open-a-desktop), and for 5 seconds after, its clicks, typing and opening of programs are refused, with a text that says so. Nothing refused is done later: the agent looks again and goes on. What an agent does to the pointer another way, such as with `xdotool`, counts as you.
- **Some windows are refused**: those that don't say which process they belong to (`_NET_WM_PID`), such as a Tk program's.
- **An agent outside the box**, such as one on your laptop with `hutch mcp`, uses the same driver through [`hutch_desktop`](api-and-mcp.md#use-a-desktop).
- **What's on the screen reaches the agent's model**, and can [try to instruct it](security.md#the-desktop).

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

Sign in to OAuth MCP servers on `hutchd`, not inside boxes:

```sh
hutch mcp login https://mcp.example.com/mcp --name example
hutch mcp logout example
```

Signing in also adds the server to your shared MCP servers (`hutch mcp list`), if it isn't there already, so every agent in your boxes lists it. Signing out leaves it shared; remove it with `hutch mcp rm`.

`hutchd` acts as the OAuth client (RFC 9728 protected-resource discovery, RFC 8414 authorization-server discovery, dynamic client registration or `--client-id` / `--client-secret`, PKCE, and RFC 8707 `resource` parameter). The CLI listens on a loopback redirect URI (`http://127.0.0.1:<port>/callback`); the web console asks you to paste the redirect URL back.

Real access and refresh tokens stay on `hutchd` under `profile/<p>/mcp-oauth/<name>/primary/` and are never written into boxes, saves or backups. Copying a credential profile does not copy MCP sign-ins. When a box is granted `mcp/<name>` (included in the default `["*"]`), the keys proxy injects `Authorization: Bearer <token>` on matching requests—replacing any value the box sent—and scrubs the real token from responses. Requests match the server's published RFC 9728 resource URL with exact host matching (no subdomains) and whole-segment path boundaries (`/mcp` does not match `/mcp-other`).

`hutchd` refreshes tokens ahead of expiry (`min(10m, ttl/2)`) and once on a 401 through the lead machine, so forked boxes never race rotating refresh tokens. When a server returns `invalid_grant`, the proxy stops injecting the token and `hutch doctor`, `hutch auth status`, and the console prompt you to sign in again.

Servers `hutchd` can't sign in to (such as required DPoP or stdio servers with their own login) still sign in inside the box. A local AWS server like `mcp-proxy-for-aws` needs `uvx` and its own AWS sign-in inside the box; your computer's AWS profile doesn't come with it. Don't put long-lived AWS keys in agent config.

### Check

`hutch doctor` checks logins, their placeholders, and MCP key hosts, without waking boxes or contacting providers. `hutch doctor --template` also starts each MCP server in a fresh build and lists its tools. Neither proves a provider still accepts a login: the agent itself is the check.
