---
title: "Configuration"
description: "Where settings live, which one wins, and what an environment may ask for."
---

Hutch's settings live in TOML files at a few layers, and each setting resolves from the most specific layer that sets it. This page covers the layers, the `hutch config` commands, and what an environment may ask for. Every setting is listed in the [settings reference](reference/settings.md).

## Layers

| Layer | File | Holds |
| --- | --- | --- |
| Defaults | built in | A value for every setting |
| Machine | on the machine; `hutch config set --machine` | Settings for every machine, like `placement.order` |
| One machine | on the machine; `--on <machine>` | One machine's own value, over every machine's |
| User | `~/.config/hutch/config.toml` | Yours, like `autonomy`, on every computer you use |
| Environment | `hutch.toml` in its [recipe](templates.md#the-recipe); `hutch config set --env` | The environment's box size, idle timeout, and requests |
| Flags | the command line | One command's value, like `hutch new --agent codex` |

Each file starts with `version = 1`. The schema rejects unknown keys, a setting at a layer that can't hold it, wrong types, and out-of-range values. `$XDG_CONFIG_HOME/hutch` replaces `~/.config/hutch` when set.

## Commands

```sh
hutch config explain                   # every setting for this environment, and where it comes from
hutch config get idle_timeout
hutch config set autonomy ask          # your config; --env, --machine, or --on <machine> for others
hutch config unset autonomy            # back to the layers below
hutch config edit                      # your config in $EDITOR; --env for the environment's hutch.toml
hutch config validate                  # check every layer against the schema
```

## Common settings

| Key | Layer | Default | |
| --- | --- | --- | --- |
| `default_agent` | environment | the credential profile's | Agent for the environment's new terminals |
| `size.cpu`, `size.memory` | user, environment | `4`, `8G` | vCPUs and memory of a template and its boxes, and of a box from an image |
| `disk.size` | environment | `50G` | Disk of a template and its boxes, allocated as it's used |
| `idle_timeout` | environment | `10m` | A box sleeps after this long without activity |
| `base` | environment | the default branch | Branch new boxes start from |
| `autonomy` | user, environment request | `full` | `full`: agents run without asking permission; `ask`: they ask |
| `credentials` | user, environment request | `["*"]` | Which of its credential profile's logins a box gets, and with `gh`, its GitHub account's |
| `network.allow` | environment request | none | Private `host:port` targets boxes may reach |
| `network.egress` | user, environment request | `open` | `open`: any public address; `allowlist`: only `network.domains`, granted login hosts (including granted `mcp/<name>` hosts) and `network.allow`, through the proxy; `deny`: only granted login hosts (including granted `mcp/<name>` hosts) and `network.allow` |
| `network.domains` | user, environment request | none | Domains (and their subdomains) boxes may reach when `network.egress` is `allowlist` |
| `limits.awake_boxes` | machine, user | `8` | Boxes awake at once; more queue |
| `machine.registry_mirrors` | machine | none | Docker Hub mirror hosts tried before Docker Hub |
| `notify.command` | user | none | A command run on events, like an agent waiting for you |

Each agent's default model and your default agent are a [credential profile](agents.md#credential-profiles)'s: `hutch auth profile set <name> --default-agent codex --model codex=gpt-6.1-sol`. The `models.<agent>` setting and `default_agent` in your own config, from before profiles, are ignored.

### Where they apply

The server resolves these settings, so a box or terminal gets the same ones whether the CLI, the console, `/v1`, MCP or a schedule asks for it. What you pass in a request or a flag wins.

- A box from an environment's template, or with another box's Git work (`--work-from`), takes the environment's `idle_timeout`, `idle.cpu_threshold`, `network.*` and `autonomy` as its `hutch.toml` is now, and `base` when it starts from the template.
- A copy of a box (fork, `--from`) keeps its source's size, idle settings, logins and allowed addresses; its network is never looser than its environment asks now.
- A box outside an environment takes your settings. A box from an image takes your `size.cpu` and `size.memory`. If you set none, the default image's box has its template's size, and another image's `4` and `8G`; `disk.size` keeps its default.
- Every new terminal and headless run takes `autonomy` and `default_agent` from your settings and the box's environment as they are then.

The [settings reference](reference/settings.md) has the rest, including the machine's memory, placement, and backup settings.

Use `hutch config set --machine machine.registry_mirrors '["mirror.gcr.io"]'` on shared IPs that hit Docker Hub's anonymous pull limit. BuildKit tries the mirrors first and falls back to Docker Hub on a miss; the default is unchanged. Images pinned with `@sha256:` must still match that digest, so a mirror cannot change a pinned image. The agent writes the resolved hosts, one per line, to `/var/lib/hutch/buildkit/registry-mirrors` (or removes it when unset); both daemon and standalone setup/upgrade builds read that file, and BuildKit restarts before the next build if its configuration changed.

## Your config on several computers

Your user config lives on the machine as well as on each computer, and every `hutch` command syncs the two first, so a setting you change on one computer reaches the others. The one exception is `machine`, the SSH target, which stays on each computer; `HUTCH_MACHINE` overrides it for one command.

If both sides changed since they last matched, the command stops and says so. Choose one:

```sh
hutch config sync --mine     # this computer's copy wins
hutch config sync --theirs   # the machine's copy wins
```

## Grants

A repository is code you may not have written, so its `hutch.toml` can only *request* the settings that give boxes access: `autonomy`, `credentials`, `network.allow`, `network.egress`, and `network.domains`. An environment gets what it asks for up to your own value, plus whatever you've granted it. `network.egress` runs from `deny`, the strictest, through `allowlist` to `open`, so an environment can always ask for a stricter one. While your own `network.egress` is `allowlist`, an environment's `network.domains` can narrow your list (a subdomain of one of yours counts) but not add to it without a grant; while it's `open`, it picks its own. `credentials` lists logins (`gh`, `claude`), never a [credential profile](agents.md#credential-profiles): which profile an environment takes is yours to choose, with `hutch env profile`, and so is its GitHub account, with `hutch env github`.

When an environment asks for more, the box is made with what's granted, and the answer says what was withheld: the `withheld` field of `/v1` and MCP, the console, and `hutch new --dry-run`. A template build prints it too. `hutch new` and `hutch cloud`, at a terminal, show the difference before making the box and ask whether to grant it. A grant is written to your user config, under `grants.<repository>` (like `github.com/me/app`), and applies to that repository only.

```sh
hutch config grants                    # what you've granted each environment
hutch config grants <repository> --revoke
```

## Scheduled tasks

The lead can start tasks on a schedule, such as a nightly dependency bump. Each one is a table under `schedules.<name>` in your config:

```toml
[schedules.nightly-deps]
cron = "0 2 * * *"              # 02:00 every day, in the lead's local time
environment = "my-app"          # its slug or ID, as hutch env ls lists them
agent = "codex"                 # optional; otherwise the default agent of the environment's credential profile
prompt = "Update the dependencies, run the tests, and open a pull request."
```

`cron` takes five fields (minute, hour, day of month, month, day of week) with `*`, lists, ranges, steps and names (`30 9 * * mon-fri`, `*/15 * * * *`), or one of `@hourly`, `@daily`, `@weekly`, `@monthly` and `@yearly`. As in cron, when both day fields are set, a day that matches either one counts. Set it with `hutch config edit`, or one key at a time:

```sh
hutch config set schedules.nightly-deps.cron '0 2 * * *'
```

At each tick the lead starts a box from the environment's template, named after the task and the tick (`nightly-deps-1211-0200`), and starts the agent in it with the prompt, as `POST /v1/boxes` does with a terminal. From there it's like any other task. The [verification loop](reference/settings.md#verification) checks each turn, and you're notified once, with `verified` or `verify_failed`. A tick that can't start its box sends `schedule_failed` instead. Each tick starts a new box, even while the previous one is still working.

The lead keeps each schedule's next tick only in memory. Ticks missed while it was down, or more than a minute late, are skipped, not replayed. A schedule without an `environment` or `prompt` doesn't run, and `hutchd` logs why.

## Notifications

`notify.command` runs on the machine when something needs you. `HUTCH_EVENT` says what: `bell` (an agent wants you), `verified` (an agent's turn passed `verify.sh` and its pull request's checks), `verify_failed` (they still fail after `verify.attempts` fixes), `ci_pending` (its pull request's checks were still running at `verify.ci_timeout`), `exited` (an agent exited), `crashed` (a box's VM died; the message says whether it kept its files, went back to its last save or was lost), `woke-cold` (a box restarted its processes from disk because the machine refused its saved memory; the message gives the reason and machine), `queued`, `force-slept` (a box slept for memory or `limits.box_max_awake`), `disk-paused` (a machine's disk is nearly full, so its running boxes were paused; `disk-resumed` when space returns), `moved`, `returned` (a machine came back with an old copy of a box, kept aside), `unreachable` (a machine), `backup-failing` (the bucket has taken no write for `backup.warn_after`; `backup-restored` when it takes one again), `lead` (a machine stopped leading), `login` (a login needs signing in again), or `schedule_failed` (a [scheduled task](#scheduled-tasks) couldn't start its box). It also gets `HUTCH_BOX`, `HUTCH_TITLE`, and `HUTCH_MESSAGE`. For example, with [ntfy](https://ntfy.sh):

```sh
hutch config set notify.command 'curl -s -d "$HUTCH_TITLE: $HUTCH_MESSAGE" ntfy.sh/my-hutch-topic'
```

`hutch notify test` (or **Send test** on the console's Access page) runs it once with `HUTCH_EVENT=test` and shows how it went. Without a script, the console can push an agent's `bell` and `exited` alerts to your phone and other browsers itself: see [Notifications on your phone](console.md#notifications-on-your-phone).

## Moved

Agent logins, `hutch user sync`, and MCP servers are in [agents, logins, and MCPs](agents.md). Box identity is in the [security model](security.md#box-identity).
