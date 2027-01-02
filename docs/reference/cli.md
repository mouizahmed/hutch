---
title: "CLI reference"
sidebarTitle: "CLI"
description: "Every hutch command and flag."
---

Every `hutch` command and flag, generated from the commands themselves. `hutch <command> --help` shows the same for the version you have installed.

## Boxes

### hutch attach

Attach to a box's terminals (wakes it if asleep).

```text
hutch attach <box>[/<terminal>]
```

### hutch awake

Keep a box awake though nothing uses it, or show until when it is.

A box sleeps once it has been idle for idle_timeout, which pauses quiet work like a dev server or a scheduled job. A duration like 4h counts from now and on lasts until you turn it off; limits.box_max_awake doesn't apply meanwhile. When the time ends, or with off, the box sleeps after its usual idle time. A sleeping box is woken.

A box kept awake holds its memory. If its machine runs short, it's the last to be put to sleep, and stays kept awake when it wakes. hutch sleep turns it off, and a copy of the box isn't kept awake.

```text
hutch awake <box> [<duration>|on|off]
```

### hutch cloud

Move this work and its agent session into a new box.

```text
hutch cloud [<dir>] [flags]
```

| Flag | |
| --- | --- |
| `--agent <string>` | only hand over this agent's session |
| `--env <string>` | environment to move into, ID or slug, when several share this repository |
| `--name <string>` | box name (default: generated) |
| `--no-session` | move only the code; start a new agent |
| `--profile <string>` | credential profile the box's logins, default agent and model come from (default: the environment's, else the default profile) |

### hutch command

Show the status of a command started with hutch exec `--detach`, and its output. Each stream keeps its first 1 MiB; the command stays readable after it ends, until the server restarts or newer commands push it out (the newest 256 are kept).

```text
hutch command <box> <id> [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch console

Show a box's serial console (works when the guest is broken).

```text
hutch console <box> [flags]
```

| Flag | |
| --- | --- |
| `-f`, `--follow` | keep printing new output |
| `-i`, `--interactive` | type into the console of a running box (root shell) |

### hutch cp

Copy one file between this machine and a box, byte for byte, so binaries and archives work. Give the box side as `<box>`:`<path>`: as the destination to upload (hutch cp ./data.tar.gz misty-owl:data/) or as the source to download (hutch cp misty-owl:out.bin ./out.bin).

A relative box path is under /workspace. A destination that is a folder, or ends in /, gets the file's own name. Uploading creates missing folders and replaces the file if it exists. The copy streams, with no size limit.

```text
hutch cp <local> <box>:<path>
```

### hutch desktop

Print a one-time link that opens a box's desktop in your own browser, to watch it or take over. The link expires in two minutes, and opening it wakes the box. A box has a desktop when its environment's hutch.toml had desktop = true as its template was built, or once `--add` has installed one in it: that leaves what runs in the box alone, and takes about a minute and 230 MB of its disk. Browsers show a desktop only over HTTPS or on localhost: the link is on the machine's tailnet name when that has HTTPS.

`--screenshot` saves a picture of the whole screen instead. It doesn't wake the box.

```text
hutch desktop <box> [flags]
```

| Flag | |
| --- | --- |
| `--add` | install a desktop first, in a box without one |
| `--json` | print as JSON |
| `--screenshot <string>` | save a PNG of the screen to this file, and print no link |

### hutch diff

Show a box's changes against its base, committed or not.

```text
hutch diff <box> [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON: files with lines added and removed, untracked files, and the patch (not with `--stat`) |
| `--repo <string>` | path of the repository under /workspace, in a box with several (default: the one at /workspace, else the first) |
| `--stat` | only a summary per file |

### hutch events

Follow boxes and agents as they change: first every box and terminal as it is now, then each change as it happens, until interrupted.

`--json` prints a stable stream for scripts: one JSON object per line, with "v": 1, "type", "time" (RFC 3339) and, except for synced, "box". Fields may be added; existing ones keep their meaning while "v" is 1.

The types: box, a box appeared or changed state ("state", "machine"); thread, a terminal appeared or changed state ("n", "agent", empty for a command, "title", and "state": working, verifying, waiting or exited); idle, an agent finished its turn and waits for you ("n", "agent"); finished, an agent's task ended, from the machine: it ended a turn and the verify loop, if it checked the turn, settled, or it exited ("n", "agent", "verify": passed, failed, pending when CI was still running at verify.ci_timeout, or none when nothing was checked, and "attempts", how many times the checks ran); attention, an agent wants you: it rang the bell, a verify round ended, or it exited while nobody was looking ("n", "agent", and "reason": waiting or exited); usage, a box's model requests through the keys proxy came to new totals for one login ("login", "requests", "errors", "input_tokens", "output_tokens"; at most every 10 seconds per box); removed, a box was removed, or with "n" one of its terminals; synced, the current state has been sent and changes follow.

`--raw` prints the machine's own stream, whole box, thread and worker objects, for tools that mirror its state.

```text
hutch events [flags]
```

| Flag | |
| --- | --- |
| `--json` | a stable JSON line per event, for scripts |
| `--raw` | the machine's stream of whole box, thread and worker objects |

### hutch exec

Run one command in a box and print its output and exit code. Input piped to hutch exec reaches the command's stdin.

`--timeout` kills the command's process group when it expires and exits 124. `--env` sets a variable for the command only; KEY alone takes the value from your own environment, so a secret stays off the command line. Env and stdin are never stored or logged.

`--detach` starts the command and prints its ID at once; read it with hutch command. The server keeps detached commands in memory, so a restart loses them.

```text
hutch exec <box> -- <command> [args...] [flags]
```

| Flag | |
| --- | --- |
| `--detach` | start the command, print its ID and return; read it with hutch command |
| `-e`, `--env <stringArray>` | set KEY=VALUE for the command; KEY alone takes it from your environment (repeatable) |
| `--timeout <duration>` | kill the command after this long, such as 30s or 5m; 0 is no limit (default `0s`) |
| `--user <string>` | user to run as (default `dev`) |

### hutch fork

Copy a box into a new one. A running box is checkpointed and forked with its memory as it is now, and runs on; a sleeping box is copied as it was saved. The copy is named `--name` (default: the box's name, cut to fit 63 characters, -fork-, and four hex digits); in an environment it starts a new branch, `--branch` (default: hutch/ and the copy's name). The copy is made on the machine the box is on. A snapshot is copied the same way: the new box has what the snapshot's box held when it was saved, with the environment's secret files as they are now.

```text
hutch fork <box or snapshot> [flags]
```

| Flag | |
| --- | --- |
| `--branch <string>` | a copy's branch in an environment (default: hutch/ and its name) |
| `--cpu <int>` | vCPUs (default: a copy's source's; with `--image`, your size.cpu, else the default template's or 4) |
| `--detach` | print the operation's ID and don't wait for it |
| `--json` | print as JSON |
| `--memory <string>` | memory, like 8G (default: a copy's source's; with `--image`, your size.memory, else the default template's or 8G) |
| `--name <string>` | the new box's name (default: a copy has its source's plus -fork- and four hex digits; others are generated, like quiet-fox) |
| `--on <string>` | the machine to make it on (hutch machine lists them), where it queues while that machine is full; a copy is made only where its source is |
| `--profile <string>` | credential profile of the new box's logins, default agent and model (default: a copy's source's, else the environment's, else the default profile) |
| `--ttl <string>` | remove the new box after this long, running or asleep, with its backups (like 1h or 2d); a copy never takes its source's |

### hutch forward

Reach a box's ports on localhost; with no ports, each port it listens on.

```text
hutch forward <box> [<port>[:<local port>]...]
```

### hutch local

Bring a box's branch and agent sessions into this checkout; the box sleeps.

```text
hutch local <box> [flags]
```

| Flag | |
| --- | --- |
| `--repo <string>` | path of the repository under /workspace, in a box with several (default: the one at /workspace, else the first) |

### hutch ls

List boxes.

```text
hutch ls [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch move

Move a box to another machine (warm when it can, else cold).

```text
hutch move <box> [flags]
```

| Flag | |
| --- | --- |
| `--detach` | print the operation's ID and don't wait for it |
| `--to <string>` | machine to move to (default: the scheduler's choice) |

### hutch network

Show or change a box's network policy.

```text
hutch network <box> [flags]
```

| Flag | |
| --- | --- |
| `--domains <stringSlice>` | comma-separated allowed domains (empty clears the list) |
| `--egress <string>` | outbound policy (open, allowlist or deny) |
| `--inbound <string>` | inbound policy (proxy or locked) |
| `--json` | print as JSON |

### hutch new

Create a box and start an agent in it.

With `--count`, make several boxes from one source, each with its own name and branch and the same prompt. They are made one at a time as one operation (hutch operations says how many are done). One that fails leaves the others, and Ctrl-C does what it does for one box.

With `--work-from`, start from the running source box's environment template. The new box gets the source's checked-out branch, commits, staged and unstaged changes, and untracked files that Git doesn't ignore. The source stays running and its checkout is unchanged.

```text
hutch new ["<prompt>"] [flags]
```

| Flag | |
| --- | --- |
| `--agent <string>` | agent to run: agy, claude, codex, opencode, pi (default: the environment's default_agent, else the credential profile's) |
| `--branch <string>` | a copy's branch in an environment (default: hutch/ and its name) |
| `--cmd <string>` | run any terminal command instead of an agent |
| `--count <int>` | make this many boxes, at most 20; with `--name` x they are x-1, x-2 and so on (default `1`) |
| `--cpu <int>` | vCPUs (default: a copy's source's; with `--image`, your size.cpu, else the default template's or 4) |
| `--detach` | print the operation's ID and don't wait for it |
| `--dry-run` | print what would happen (template, logins, network) and start nothing |
| `--env <string>` | environment to create the box in, ID or slug (default: this checkout's) |
| `--from <string>` | box to copy, running or asleep, as hutch fork does, or snapshot to start from (default: this environment's template; outside an environment, the base image) |
| `--from-worktree <string>` | with `--work-from`, take the work from that box's worktree with this branch checked out |
| `--github <string>` | GitHub account of a box without an environment, or none (default: the main one); a box of an environment uses its environment's, and a copy its source's |
| `--image <string>` | cold boot from this image on the machine instead of forking |
| `--memory <string>` | memory, like 8G (default: a copy's source's; with `--image`, your size.memory, else the default template's or 8G) |
| `--model <string>` | the agent's model, like opus or gpt-6.1-sol (default: the credential profile's for the agent, else the agent's own) |
| `--name <string>` | the new box's name (default: a copy has its source's plus -fork- and four hex digits; others are generated, like quiet-fox) |
| `--on <string>` | the machine to make it on (hutch machine lists them), where it queues while that machine is full; a copy is made only where its source is |
| `--profile <string>` | credential profile of the new box's logins, default agent and model (default: a copy's source's, else the environment's, else the default profile) |
| `--provider <string>` | built-in or custom provider (see hutch auth status) |
| `--reasoning-effort <string>` | how hard the model thinks, as hutch models lists its levels (default: the credential profile's for the agent, else the agent's own) |
| `--ttl <string>` | remove the new box after this long, running or asleep, with its backups (like 1h or 2d); a copy never takes its source's |
| `--work-from <string>` | running environment box whose branch and uncommitted Git work the new box starts with |

### hutch operations

List the long operations hutchd is running: moves, resizes, template builds and new boxes. They run on hutchd, not on your terminal: Ctrl-C stops following one, and cancels only a new box that still waits for room. hutchd stopping waits for them. `--all` adds the ended ones still kept: 24 hours of them. `--env` lists the last 20 setups, builds, publishes and doctor runs of an environment's template, however old. With an operation's ID, show it, or with `--log` what it printed.

```text
hutch operations [id] [flags]
```

| Flag | |
| --- | --- |
| `--all` | include the ended ones still kept |
| `--env <string>` | list the history of an environment's template, by ID or slug |
| `--json` | print as JSON |
| `--log` | with an ID, print its output first, following it while it runs |

### hutch operations cancel

Cancel a running operation through its own cancel path, as hutchd's stop does for those still running after five minutes: a move gives its box back to where it was.

```text
hutch operations cancel <id>
```

### hutch pr

Push a box's branch and open a pull request from it.

```text
hutch pr <box> [-- <gh pr create flags>] [flags]
```

| Flag | |
| --- | --- |
| `--repo <string>` | path of the repository under /workspace, in a box with several (default: the one at /workspace, else the first) |

### hutch preview

Print a one-time preview link to a box's port for your own browser. The link expires in two minutes. Use hutch share to give someone else access.

```text
hutch preview <box> <port> [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch profile

Show a box's credential profile, or move the box to another.

The box keeps its name, files, branch and backups. The first profile's logins stop working in it at once, and it gets the new one's; a sleeping box isn't woken, and gets them when it wakes. Its GitHub account doesn't change: see hutch github box.

An agent that's already running keeps the login it started with, which no longer works, until it's restarted. Those terminals are listed, and you're asked whether to restart each one on its agent's conversation picker. `--restart` restarts them all without asking, waking a sleeping box.

```text
hutch profile <box> [<profile>] [flags]
```

| Flag | |
| --- | --- |
| `--restart` | restart the agents running in the box without asking |

### hutch repo

Add a repository to a box.

### hutch repo add

Clone a repository into a box, on its branch hutch/`<box>.` Nothing in the box is overwritten.

A repository is written `<url>`[:`<path>`][@`<ref>`]. The URL is any remote one: github.com/owner/repo, https://github.com/owner/repo.git or git@host:owner/repo. :`<path>` is its directory under /workspace, with . for /workspace itself, and @`<ref>` a branch, tag or commit instead of the default branch. For example, github.com/owner/repo:api@release/v2 checks that branch out at /workspace/api.

Without a path it goes to /workspace if that is empty, or to a directory named after it. `--path` and `--ref` say the same as :`<path>` and @`<ref>`.

```text
hutch repo add <box> <repo> [flags]
```

| Flag | |
| --- | --- |
| `--add-to-environment` | add it to the box's environment too, for boxes made once its template is rebuilt |
| `--detach` | print the operation's ID and don't wait for it |
| `--path <string>` | directory under /workspace |
| `--ref <string>` | branch, tag or commit to start from (default: the default branch) |

### hutch resize

Change one box's size. It applies with a cold boot: running processes restart, and each agent's thread waits at its exit, a key from its conversation picker. CPU and memory can go up or down; the disk only grows. If the box no longer fits its worker, it moves to one that fits.

```text
hutch resize <box> [flags]
```

| Flag | |
| --- | --- |
| `--cpu <int>` | vCPUs |
| `--detach` | print the operation's ID and don't wait for it |
| `--disk <string>` | disk, like 100G (only grows) |
| `--memory <string>` | memory, like 16G |

### hutch rm

Delete a box and its backups. Confirm loss of work that exists only in the box, or pass `--force`. With `--force`, a sleep, wake or save under way is cut short.

```text
hutch rm <box> [flags]
```

| Flag | |
| --- | --- |
| `-f`, `--force` | remove it even with work that exists only in the box |

### hutch run

Run a coding agent headlessly in a box and stream structured output.

With `--push`, run a command in a new box instead: create the box, copy `<dir>` into /workspace (in a Git checkout, only the files .gitignore keeps; elsewhere all but .git), run the command there with its output streamed, exit with its exit code, and remove the box. `--keep` leaves the box. Ctrl-C stops the command and removes the box too.

hutch run `--push` . -- make test.

```text
hutch run <box> "<prompt>" | run --push <dir> [flags] -- <command> [args...]
```

| Flag | |
| --- | --- |
| `--agent <string>` | agent to run: agy, claude, codex, opencode, pi (default: the environment's default_agent, else the credential profile's) |
| `--attach <stringArray>` | copy this file into the box for the agent to read with the prompt, like a screenshot (repeatable, at most 10, 32 MiB each) |
| `--autonomy <string>` | agent autonomy mode: full or ask (default: your autonomy setting and the environment's) |
| `--cpu <int>` | with `--push` and `--image` or `--from`: vCPUs (default: the source's; with `--image`, as for hutch new) |
| `--detach` | print the run's ID and don't wait for it |
| `--dir <string>` | subdirectory inside /workspace to run in (with `--push`, of the copied folder) |
| `--from <string>` | with `--push`: box to copy, running or asleep, or snapshot to start from (default: the base image) |
| `--image <string>` | with `--push`: cold boot from this image on the machine instead |
| `--json` | emit newline-delimited JSON of each headless event on stdout |
| `--keep` | with `--push`: leave the box when the command ends |
| `--memory <string>` | with `--push` and `--image` or `--from`: memory, like 8G (default: the source's; with `--image`, as for hutch new) |
| `--model <string>` | the agent's model (default: the box's credential profile's for the agent, else the agent's own) |
| `--name <string>` | with `--push`: the box's name (default: generated) |
| `--on <string>` | with `--push`: the machine to start the box on |
| `--profile <string>` | with `--push`: credential profile the box's logins come from (default: the default profile) |
| `--provider <string>` | built-in or custom provider (see hutch auth status) |
| `--push <string>` | run the command after -- in a new box with this folder copied into /workspace, then remove the box |
| `--reasoning-effort <string>` | how hard the model thinks, as hutch models lists its levels (default: the box's credential profile's for the agent, else the agent's own) |
| `--resume <string>` | resume an existing headless agent session ID (hutch runs lists them) |

### hutch runs

List the prompts sent to a box's agents with hutch run, the console, the API or MCP, newest first: the last 100, whether the box is awake or not. With a run's ID, print what the agent said and did, following it while it runs; Ctrl-C stops following it. Continue one with hutch run `<box>` "`<prompt>`" `--resume` `<session>`.

```text
hutch runs <box> [run] [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON; one run has its events |
| `--stop` | stop the run and the commands it's running |

### hutch send

Type a message into an agent's terminal.

```text
hutch send <box>/<terminal> "<message>"
```

### hutch share

Share a box's port: print a link that opens that one port, and nothing else, for whoever has it: no console, no /v1, no other port or box. A request through it wakes the box if it sleeps.

The link is shown only now. It works until `--expires` passes (at most 30d) or hutch share rm revokes it, which also ends every browser it was opened in. For your own browser, use hutch preview. Shares are refused while the box's inbound is locked.

Each shared port has a port of its own on the machine, from api.preview_ports, for as long as the share lasts. Making that reachable from outside your network is up to you: point a tunnel or proxy at it, one for each app you share. See docs/networking.md.

```text
hutch share <box> <port> [flags]
```

| Flag | |
| --- | --- |
| `--expires <string>` | how long the link works, such as 1h, 24h or 7d (at most 30d) (default `24h`) |
| `--json` | print as JSON |

### hutch share ls

List a box's share links.

```text
hutch share ls <box> [flags]
```

Also: `list`.

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch share rm

Revoke a share link, and end every browser it was opened in.

```text
hutch share rm <box> <share>
```

Also: `revoke`.

### hutch shell

Open a terminal running bash in a box, and attach to it.

```text
hutch shell <box>
```

### hutch sleep

Save a box and stop its VM.

```text
hutch sleep <box>
```

### hutch snapshot

Keep copies of boxes by name, to start others from.

A snapshot holds a box's files and, if it was running, its memory, as they were when it was saved. It stays until you delete it, after the box changes or is gone too. Start a box from it with hutch new `--from` `<name>`.

### hutch snapshot ls

List snapshots.

```text
hutch snapshot ls [flags]
```

| Flag | |
| --- | --- |
| `--env <string>` | only those of this environment, ID or slug |
| `--json` | print as JSON |

### hutch snapshot rm

Delete a snapshot and its backup; boxes started from it stay.

```text
hutch snapshot rm <name>
```

### hutch snapshot save

Save a box as it is now; a running one runs on.

```text
hutch snapshot save <box> <name> [flags]
```

| Flag | |
| --- | --- |
| `--detach` | print the operation's ID and don't wait for it |

### hutch status

Show a box, its branch, its model usage and its terminals.

`--json` prints the box as the API has it. Its "usage" lists, per login, what the box's model requests through the keys proxy came to since the machine started: "requests", "errors", "input_tokens", "output_tokens" and "last_used".

```text
hutch status <box> [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch terminal

Start another terminal in a box: an agent, a shell (`--cmd` bash), or a command.

```text
hutch terminal <box> ["<prompt>"] [flags]
```

Also: `thread`.

| Flag | |
| --- | --- |
| `--agent <string>` | agent to run: agy, claude, codex, opencode, pi (default: the environment's default_agent, else the credential profile's) |
| `--cmd <string>` | run any terminal command instead of an agent |
| `--model <string>` | the agent's model, like opus or gpt-6.1-sol (default: the credential profile's for the agent, else the agent's own) |
| `--provider <string>` | built-in or custom provider (see hutch auth status) |
| `--reasoning-effort <string>` | how hard the model thinks, as hutch models lists its levels (default: the credential profile's for the agent, else the agent's own) |

### hutch terminal rename

Give a terminal your own name, over the title its program sets.

```text
hutch terminal rename <box>/<terminal> "<name>"
```

### hutch terminal rm

Close a terminal, and what runs in it.

```text
hutch terminal rm <box>/<terminal>
```

### hutch ttl

Show when a box will be deleted, or change or remove that time.

A duration like 8h or 2d counts from now: the box is then removed, running or asleep, with its backups and any work not pushed. off removes the time, so the box stays until you delete it. A sleeping box isn't woken. Once the old time has passed the box is being deleted, and the change is refused.

```text
hutch ttl <box> [<duration>|off]
```

### hutch wake

Restore a sleeping box.

```text
hutch wake <box>
```

## Environments and templates

### hutch env

Manage environments on the machine.

### hutch env apply

Bring running boxes up to their environment's secrets, logins and network: the boxes named, else every one with older config. What is on a box's disk from the template stays.

```text
hutch env apply <environment> [<box>...] [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch env create

Create an environment with no, one or several repositories (`--repo`, repeatable).

A repository is written `<url>`[:`<path>`][@`<ref>`]. The URL is any remote one: github.com/owner/repo, https://github.com/owner/repo.git or git@host:owner/repo. :`<path>` is its directory under /workspace, with . for /workspace itself, and @`<ref>` a branch, tag or commit instead of the default branch. For example, github.com/owner/repo:api@release/v2 checks that branch out at /workspace/api.

A lone repository is checked out at /workspace. Of several, one without a path goes to /workspace if it is the first, else to a directory named after it.

`--image` starts its recipe with a hutch.toml that names the image.

```text
hutch env create <name> [flags]
```

| Flag | |
| --- | --- |
| `--github <string>` | GitHub account its boxes use (default: the main one) |
| `--image <string>` | image its template is built from |
| `--isolated` | for untrusted code: no logins or accounts, and no network unless its hutch.toml says so |
| `--json` | print as JSON |
| `--profile <string>` | credential profile its boxes take |
| `--repo <stringArray>` | a repository to check out, `<url>`[:`<path>`][@`<ref>`] (repeatable) |
| `--slug <string>` | handle that names its boxes (default: from the name) |

### hutch env github

Show or set the GitHub account an environment's boxes use (default: this repository).

They clone, push, run gh and commit as that account. Running boxes switch at once, and sleeping ones when they wake. `--unset` leaves the environment without one.

```text
hutch env github [<account>] [flags]
```

| Flag | |
| --- | --- |
| `--env <string>` | environment ID or slug (default: this repository) |
| `--unset` | leave the environment without a GitHub account |

### hutch env isolated

An isolated environment is for untrusted code: its boxes get no logins, user layer, GitHub account or credential profile, and reach nothing unless its hutch.toml says so. Running boxes keep what they have until hutch env apply.

```text
hutch env isolated <environment> on|off [flags]
```

| Flag | |
| --- | --- |
| `--yes` | turn off isolation without asking |

### hutch env ls

List environments on the machine.

```text
hutch env ls [flags]
```

Also: `list`.

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch env profile

Show or set the credential profile an environment's boxes take (default: this repository).

New boxes and template builds use the change; existing boxes keep the profile they have (hutch profile moves one). `--unset` makes the environment follow the default profile, whichever that is.

```text
hutch env profile [<profile>] [flags]
```

| Flag | |
| --- | --- |
| `--env <string>` | environment ID or slug (default: this repository) |
| `--unset` | follow the default one |

### hutch env recipe

Read and change an environment's recipe: Dockerfile, services, on-create.sh, verify.sh, hutch.toml, and any files the Dockerfile copies. Every change is a revision, which history lists and restore brings back.

### hutch env recipe get

Print a recipe file.

```text
hutch env recipe get <environment> <file> [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON, with the sha to save over it |
| `--revision <int>` | the revision to read (default: the newest) |

### hutch env recipe history

List the recipe's revisions, newest first.

```text
hutch env recipe history <environment> [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch env recipe import

Copy recipe files into an environment's recipe: those in a local folder, in the .hutch/ folder of a GitHub repository (`--repo`), or in the template box, where the setup agent writes them (`--template-box`). Whole files are added or replaced; it asks before it replaces any, and leaves the recipe's other files as they are.

```text
hutch env recipe import <environment> [<folder>] [flags]
```

| Flag | |
| --- | --- |
| `--ref <string>` | with `--repo`, the branch, tag or commit to read (default: the default branch) |
| `--repo <string>` | the GitHub repository whose .hutch/ to copy |
| `--template-box` | copy the recipe in the environment's template box |
| `--yes` | replace changed files without asking |

### hutch env recipe ls

List the recipe's files.

```text
hutch env recipe ls <environment> [flags]
```

Also: `list`.

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch env recipe restore

Use an older revision again, as a new one.

```text
hutch env recipe restore <environment> <revision>
```

### hutch env recipe rm

Delete a recipe file.

```text
hutch env recipe rm <environment> <file>
```

### hutch env recipe set

Save a recipe file from a local file, or from stdin with -. A file changed since it was read is refused; `--sha` is the version your edit started from (hutch env recipe get `--json`), else the one there now.

```text
hutch env recipe set <environment> <file> <local-file> [flags]
```

| Flag | |
| --- | --- |
| `--sha <string>` | the version the edit started from |

### hutch env rename

Change an environment's name or slug. The slug names its future boxes and template. Remove the environment's existing boxes before changing its slug.

```text
hutch env rename <environment> [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |
| `--name <string>` | display name (empty uses the slug) |
| `--slug <string>` | handle used to name its boxes and template |

### hutch env repo

Show or change an environment's repositories.

### hutch env repo add

Add a repository to an environment. Rebuild its template for boxes to have it.

A repository is written `<url>`[:`<path>`][@`<ref>`]. The URL is any remote one: github.com/owner/repo, https://github.com/owner/repo.git or git@host:owner/repo. :`<path>` is its directory under /workspace, with . for /workspace itself, and @`<ref>` a branch, tag or commit instead of the default branch. For example, github.com/owner/repo:api@release/v2 checks that branch out at /workspace/api.

Without a path it goes to a directory named after it, or to /workspace if it is the only one. `--path` and `--ref` say the same as :`<path>` and @`<ref>`.

```text
hutch env repo add <environment> <repo> [flags]
```

| Flag | |
| --- | --- |
| `--path <string>` | directory under /workspace |
| `--ref <string>` | branch, tag or commit (default: the default branch) |

### hutch env repo ls

List an environment's repositories.

```text
hutch env repo ls <environment> [flags]
```

Also: `list`.

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch env repo rm

Remove the repository at a path from an environment.

```text
hutch env repo rm <environment> <path>
```

### hutch env rm

Remove an environment's templates, recipe and secrets, stopping what runs in it (default: this repository).

```text
hutch env rm [<environment>] [flags]
```

| Flag | |
| --- | --- |
| `--yes` | don't ask |

### hutch env secrets

List and change an environment's secret files, such as .env.local: files its boxes need under /workspace but Git must never have. They are encrypted on the machine.

### hutch env secrets ls

List the secret files.

```text
hutch env secrets ls <environment>
```

Also: `list`.

### hutch env secrets rm

Delete a secret file.

```text
hutch env secrets rm <environment> <path>
```

### hutch env secrets set

Save the secret file at a path under /workspace from a local file, or from stdin with -. New boxes have it; hutch env apply gives it to running ones.

```text
hutch env secrets set <environment> <path> <local-file>
```

### hutch init

Make an environment of this repository and boot its template box, where your default agent writes and tries out a recipe. Nothing is written to the checkout, and nothing is saved until you import the recipe.

```text
hutch init [flags]
```

| Flag | |
| --- | --- |
| `--github <string>` | GitHub account the environment's boxes use (default: the main one) |
| `--profile <string>` | credential profile the environment's boxes take (default: the default profile) |

### hutch sizes

Box size options and how many more fit on each machine.

```text
hutch sizes [flags]
```

| Flag | |
| --- | --- |
| `--json` | machine-readable output |

### hutch template

Build and manage an environment's template.

### hutch template build

Run the environment's recipe in a fresh VM and verify it.

```text
hutch template build [flags]
```

| Flag | |
| --- | --- |
| `--cpu <int>` | vCPUs of the template and its boxes, instead of hutch.toml's |
| `--detach` | print the operation's ID and don't wait for it |
| `--disk <string>` | disk of the template and its boxes, like 50G, instead of hutch.toml's |
| `--env <string>` | environment ID or slug (default: this repository) |
| `--memory <string>` | memory of the template and its boxes, like 8G, instead of hutch.toml's |
| `--ref <string>` | branch, tag or commit of the repository at /workspace to build (default: the environment's) |

### hutch template publish

Freeze the environment as a new template version (builds it if needed).

```text
hutch template publish [flags]
```

| Flag | |
| --- | --- |
| `--cpu <int>` | vCPUs of the template and its boxes, instead of hutch.toml's |
| `--detach` | print the operation's ID and don't wait for it |
| `--disk <string>` | disk of the template and its boxes, like 50G, instead of hutch.toml's |
| `--env <string>` | environment ID or slug (default: this repository) |
| `--memory <string>` | memory of the template and its boxes, like 8G, instead of hutch.toml's |
| `--ref <string>` | branch, tag or commit of the repository at /workspace to build (default: the environment's) |

### hutch template rm

Remove an old template version (v2 or 2): its box for each class and its record, as pruning does. It refuses the version in use, which new boxes start from, and a version boxes were forked from, since moving or handing those boxes off later builds on it; `--force` removes that anyway.

```text
hutch template rm <version> [flags]
```

| Flag | |
| --- | --- |
| `--env <string>` | environment ID or slug (default: this repository) |
| `--force` | remove it even if boxes were forked from it |

### hutch template shell

Open a shell on the template box.

```text
hutch template shell [flags]
```

| Flag | |
| --- | --- |
| `--env <string>` | environment ID or slug (default: this repository) |

### hutch template use

Put a kept template version (v2 or 2) in use: new boxes start from it until the next publish. It builds nothing and changes no box and no version. When the version was built from another recipe than the current one, it asks whether to restore that revision; `--restore-recipe` does so without asking.

```text
hutch template use <version> [flags]
```

| Flag | |
| --- | --- |
| `--env <string>` | environment ID or slug (default: this repository) |
| `--restore-recipe` | also restore the recipe revision the version was built from |

### hutch template versions

List template versions.

```text
hutch template versions [flags]
```

Also: `ls`, `list`.

| Flag | |
| --- | --- |
| `--env <string>` | environment ID or slug (default: this repository) |
| `--json` | print as JSON, newest first; in_use marks the one new boxes start from |

## Setup

### hutch api

Manage the HTTP API and scoped bearer tokens.

### hutch api session

List and sign out the browsers signed in to the console.

### hutch api session ls

List signed-in browsers.

```text
hutch api session ls [flags]
```

Also: `list`.

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch api session rm

Sign a browser out, or all of them.

```text
hutch api session rm <id> | --all [flags]
```

Also: `delete`.

| Flag | |
| --- | --- |
| `--all` | sign every browser out |

### hutch api status

Show whether the HTTP API is active and its listen address.

```text
hutch api status [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch api token

Create, list, and revoke HTTP API bearer tokens.

### hutch api token create

Create a scoped HTTP API bearer token.

```text
hutch api token create <name> [flags]
```

| Flag | |
| --- | --- |
| `--boxes <stringSlice>` | optional box ID allowlist (default: all boxes) |
| `--env <string>` | optional environment slug or repo (default: all environments) |
| `--json` | print as JSON |
| `--profiles <stringSlice>` | optional credential profiles whose logins it may give boxes; not for admin tokens (default: all profiles) |
| `--scopes <stringSlice>` | comma-separated scopes: admin, boxes:read, boxes:write, exec, run, events, logins (default `[admin]`) |
| `--ttl <string>` | optional expiration duration, like 24h or 720h |

### hutch api token ls

List HTTP API bearer tokens.

```text
hutch api token ls [flags]
```

Also: `list`.

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch api token rm

Revoke an HTTP API bearer token.

```text
hutch api token rm <id>
```

Also: `delete`.

### hutch auth

Manage credential profiles and the logins in them.

A credential profile (default, work, ci, ...) holds a whole set of agent logins, API keys and custom providers, with its own default agent and models. A box takes one profile's logins, never a mix: hutch new `--profile` work. `--profile` here picks the profile to change or show; without it, the default profile. GitHub accounts are apart from profiles: see hutch github.

| Flag | |
| --- | --- |
| `--profile <string>` | credential profile (default: the default profile) |

### hutch auth import

Import non-rotating local API keys and GitHub tokens into hutchd (skips rotating OAuth).

```text
hutch auth import [flags]
```

| Flag | |
| --- | --- |
| `--yes` | import without asking |

### hutch auth profile

Manage credential profiles.

Each profile holds its own agent logins, API keys and custom providers, and optionally a default agent and models. A box takes exactly one profile (hutch new `--profile` work); the starred one is the default. GitHub is apart from them: see hutch github.

### hutch auth profile default

Make a credential profile the default, for boxes and environments that name none.

```text
hutch auth profile default <name>
```

### hutch auth profile list

List credential profiles; * marks the default.

```text
hutch auth profile list [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch auth profile new

Create a credential profile.

`--copy-from` copies another profile's API keys, custom providers, default agent, models and reasoning efforts. OAuth logins are never copied, so two profiles don't share a refresh token: sign in to them with hutch login `<agent>` `--profile` `<name>`.

```text
hutch auth profile new <name> [flags]
```

| Flag | |
| --- | --- |
| `--copy-from <string>` | copy this profile's API keys, custom providers, default agent, models and reasoning efforts (not its OAuth logins) |
| `--default-agent <string>` | agent its boxes run when a thread names none (empty: claude) |
| `--model <stringArray>` | an agent's model when a thread names none, as agent=model; agent= removes it (repeatable) |
| `--reasoning-effort <stringArray>` | an agent's reasoning effort when a thread names none, as agent=level; agent= removes it (repeatable) |

### hutch auth profile rename

Rename a credential profile; boxes and environments that take it move with it.

```text
hutch auth profile rename <name> <new-name>
```

### hutch auth profile rm

Delete a credential profile and every login in it. The default profile, and one boxes or environments still take, can't be deleted.

```text
hutch auth profile rm <name>
```

### hutch auth profile set

Set a credential profile's default agent, models or reasoning efforts.

```text
hutch auth profile set <name> [flags]
```

| Flag | |
| --- | --- |
| `--default-agent <string>` | agent its boxes run when a thread names none (empty: claude) |
| `--model <stringArray>` | an agent's model when a thread names none, as agent=model; agent= removes it (repeatable) |
| `--provider <stringArray>` | an agent default provider, as agent=provider[:sign-in\|:key] (repeatable) |
| `--reasoning-effort <stringArray>` | an agent's reasoning effort when a thread names none, as agent=level; agent= removes it (repeatable) |

### hutch auth provider

Configure custom LLM providers and HTTP APIs.

### hutch auth provider add

Add a sealed custom provider or HTTP API.

```text
hutch auth provider add <name> [flags]
```

| Flag | |
| --- | --- |
| `--api-key-stdin` | read the API key from stdin |
| `--base-url <string>` | provider HTTPS base URL (required) |
| `--env <string>` | env var holding the placeholder for protocol http (default: `<NAME>_API_KEY`) |
| `--header <string>` | auth header name to substitute (default: Authorization: Bearer for http, X-Api-Key for anthropic) |
| `--protocol <string>` | wire protocol: anthropic, openai, or http (required) |

### hutch auth provider ls

List configured custom providers.

```text
hutch auth provider ls [flags]
```

Also: `list`.

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch auth provider rm

Remove a custom provider.

```text
hutch auth provider rm <name>
```

### hutch auth rm

Remove a provider key or sign-in.

```text
hutch auth rm <provider> [flags]
```

| Flag | |
| --- | --- |
| `--account <string>` | remove this sign-in account |
| `--api-key` | remove the provider's API key |
| `--hint <string>` | with `--api-key`, remove the key ending in these four characters; empty is the one in use |

### hutch auth set

Seal an API key for a provider on hutchd and use it; earlier keys stay for `auth use `--key``.

```text
hutch auth set <provider> [flags]
```

| Flag | |
| --- | --- |
| `--api-key-stdin` | read the API key from stdin |

### hutch auth status

Show credentials and agents by provider.

```text
hutch auth status [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch auth usage

Show per-box, per-login proxied requests and token counts.

```text
hutch auth usage [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch auth use

Select a provider's active sign-in, or with `--key` its active API key.

```text
hutch auth use <provider> [account] [flags]
```

| Flag | |
| --- | --- |
| `--key <string>` | select the API key ending in these four characters |
| `--restart` | restart affected running terminals |

### hutch config

Show and change settings.

### hutch config edit

Edit one layer in your editor.

```text
hutch config edit [flags]
```

| Flag | |
| --- | --- |
| `--env` | hutch.toml in the recipe of this repository's environment |
| `--machine` | the machine config, for every machine |
| `--on <string>` | one machine's own machine config, over every machine's |
| `--user` | your config (the default) |

### hutch config explain

Print the effective config for this environment, with sources.

```text
hutch config explain [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |
| `--on <string>` | as one machine has it |

### hutch config get

Print a setting's effective value and where it comes from.

```text
hutch config get <key> [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON: the value, and the layer and file it comes from |
| `--on <string>` | as one machine has it |

### hutch config grants

Show what you've granted environments, or revoke it.

```text
hutch config grants [<environment>] [flags]
```

| Flag | |
| --- | --- |
| `--revoke` | remove everything granted to the environment |

### hutch config set

Change a setting in one layer (lists are comma-separated).

```text
hutch config set <key> <value> [flags]
```

| Flag | |
| --- | --- |
| `--env` | hutch.toml in the recipe of this repository's environment |
| `--machine` | the machine config, for every machine |
| `--on <string>` | one machine's own machine config, over every machine's |
| `--user` | your config (the default) |

### hutch config sync

Sync your config with the machine's copy (runs before every command).

```text
hutch config sync [flags]
```

| Flag | |
| --- | --- |
| `--mine` | replace the machine's copy with this computer's |
| `--theirs` | replace this computer's copy with the machine's |

### hutch config unset

Remove a setting from one layer, so the layers below it apply.

```text
hutch config unset <key> [flags]
```

| Flag | |
| --- | --- |
| `--env` | hutch.toml in the recipe of this repository's environment |
| `--machine` | the machine config, for every machine |
| `--on <string>` | one machine's own machine config, over every machine's |
| `--user` | your config (the default) |

### hutch config validate

Check every layer against the schema.

```text
hutch config validate
```

### hutch doctor

Check this computer, the machine, its bucket, boxes, and config, with a fix for each problem.

```text
hutch doctor [flags]
```

| Flag | |
| --- | --- |
| `--env <string>` | with `--template`, the environment to check, ID or slug (default: this repository) |
| `--template` | build the environment from scratch in a temporary box, run its verify.sh and check its MCP servers |
| `--twice` | do `--template` twice and compare the builds, to find what isn't pinned |

### hutch github

Manage the GitHub accounts your environments and boxes use.

Each account is known by its GitHub username, and holds a login and the name and email its commits carry. An environment is linked to one account (hutch env github), and its boxes clone, push, run gh and commit as that account. Boxes without an environment use the main account, starred in the list, unless you choose another or none (hutch new `--github`, hutch github box).

### hutch github box

Show or set the GitHub account of a box without an environment.

The box clones, pushes, runs gh and commits as that account; none leaves it without one. Until you choose, it uses the main account, whichever that is. A running box switches at once, and the first account's login stops working in it. A sleeping box isn't woken, and switches when it wakes. The account has to see the repositories in a running box. A box of an environment uses its environment's account: see hutch env github.

```text
hutch github box <box> [<account>|none]
```

### hutch github login

Sign in to a GitHub account, or replace its login (same as hutch login gh).

It opens GitHub's own sign-in, so sign in there as the account you want first. Environments without an account are linked to this one if it can push to them.

```text
hutch github login [flags]
```

| Flag | |
| --- | --- |
| `--token-stdin` | read a GitHub token from stdin instead of signing in with a code |

### hutch github ls

List GitHub accounts; * marks the main one.

```text
hutch github ls [flags]
```

Also: `list`.

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch github main

Make an account the main one, which boxes without an environment use unless you choose another.

```text
hutch github main <account>
```

### hutch github rm

Sign out of a GitHub account. One that environments use or boxes were given can't be removed, nor the main one while there are others.

```text
hutch github rm <account>
```

### hutch github set

Set the name and email of an account's commits.

```text
hutch github set <account> [flags]
```

| Flag | |
| --- | --- |
| `--git-email <string>` | author email of commits in its boxes |
| `--git-name <string>` | author name of commits in its boxes |

### hutch login

Sign in to anthropic, openai, google, opencode-go or gh.

```text
hutch login <provider> [flags]
```

| Flag | |
| --- | --- |
| `--profile <string>` | credential profile (default: the default profile) |

### hutch machine

Your machines: what they run and how full they are.

```text
hutch machine [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch machine add

Add another machine you reach over SSH. It gets hutchd and the machine checks, then dials this machine (the lead) on its link port, so it needs no open port of its own. Several machines need a bucket.

```text
hutch machine add <ssh-host> [flags]
```

| Flag | |
| --- | --- |
| `--disk <string>` | blank disk to format for /var/lib/hutch (default: the only blank disk that isn't a cloud VM's temporary disk; none: an image file) |
| `--force` | install even when the machine runs this or a newer hutchd |
| `--hutchd <string>` | local hutchd binary for the machine (default: download the matching release, or use build output) |
| `--image-size <int64>` | size in GB of /var/lib/hutch.img when there's no blank disk (default: 80% of free space) |
| `--images <string>` | local directory with `vmlinux-<arch>` and terminfo.tar |
| `--name <string>` | the machine's name (default: the SSH host, else its hostname) |
| `--yes` | take every recommended answer without asking |

### hutch machine add-computer

Prints the command to run on another computer to use this machine from it. Given that computer's SSH public key (hutch machine join prints it when it can't connect), it first lets the key in on the machine.

```text
hutch machine add-computer [<public key>]
```

### hutch machine bucket

Back the machine up to a bucket, and set the recovery passphrase.

```text
hutch machine bucket [flags]
```

| Flag | |
| --- | --- |
| `--change` | move the backups to another bucket: every box is uploaded again |
| `--check-passphrase` | check that you have the right recovery passphrase |
| `--disconnect` | stop backing up to the bucket; nothing in it is deleted |
| `--json` | print the bucket status as JSON |
| `--key` | give the machine a new access key for its bucket, then revoke the old one at your provider |
| `--passphrase` | change the recovery passphrase |
| `--status` | show the machine's backup bucket status |

### hutch machine drain

Stop placing new boxes on a machine; its boxes stay where they are.

```text
hutch machine drain <name>
```

### hutch machine forget-stale

Delete the lead state an old lead kept aside, once you've checked the new lead.

```text
hutch machine forget-stale <ssh-host>
```

### hutch machine gc

Delete old box backups and bucket chunks nothing uses.

```text
hutch machine gc
```

### hutch machine identity

Print the machine's issuer and public keys for verifying box identities.

```text
hutch machine identity
```

### hutch machine join

Use a machine that another of your computers set up.

```text
hutch machine join <ssh-host>
```

### hutch machine lead

Make another machine the lead.

`<machine>` is a connected worker's name: changes and login refreshes stop for seconds, the lead hands it the database and master key, and the old lead becomes its worker. Boxes keep running; nothing is lost.

With `--from-backup`, for a lead that's dead, `<machine>` is the SSH host of a worker to promote: it restores the lead's newest backup from the bucket, with your recovery passphrase, and leads. Up to backup.interval of changes can be lost. The old lead is fenced over SSH first, so it can't keep leading; if it can't be reached, `--down` confirms it's off or cut off from the bucket and the other machines. Its boxes come back elsewhere when used, and it rejoins as a worker with hutch machine add.

```text
hutch machine lead <machine> [flags]
```

| Flag | |
| --- | --- |
| `--down` | with `--from-backup`: go on when the old lead can't be fenced over SSH, as it's off |
| `--from-backup` | the lead is dead: promote `<machine>` (its SSH host) from the bucket's newest backup |

### hutch machine logs

Show a machine's recent hutchd log, with secrets redacted: the last 200 lines of its hutchd unit's journal, read by the machine itself. It reads nothing else.

```text
hutch machine logs <name> [flags]
```

| Flag | |
| --- | --- |
| `-f`, `--follow` | keep printing new lines |

### hutch machine reset

Delete every local box, backup, environment, login, setting, and machine identity on the SSH host. This permanently deletes work kept only there. Installed runtimes, images, build cache, and the storage mount are kept; the bucket is untouched. The daemon is stopped and disabled until setup runs again.

Remove a worker with hutch machine rm first. A lead with enrolled workers must hand over the lead or remove its workers before it can be reset. Requires `--yes`; the SSH host is always explicit, even for your configured machine.

```text
hutch machine reset <ssh-host> [flags]
```

| Flag | |
| --- | --- |
| `--yes` | permanently delete the machine's boxes and setup state |

### hutch machine restore

Set up a new machine and restore your old machine's state onto it from the bucket, with your recovery passphrase. Boxes come back from their newest backups the first time you use them. Then the new machine is your machine.

```text
hutch machine restore <ssh-host> [flags]
```

| Flag | |
| --- | --- |
| `--disk <string>` | blank disk to format for /var/lib/hutch (default: the only blank disk that isn't a cloud VM's temporary disk; none: an image file) |
| `--force` | install even when the machine runs this or a newer hutchd |
| `--hutchd <string>` | local hutchd binary for the machine (default: download the matching release, or use build output) |
| `--image-size <int64>` | size in GB of /var/lib/hutch.img when there's no blank disk (default: 80% of free space) |
| `--images <string>` | local directory with `vmlinux-<arch>` and terminfo.tar |
| `--yes` | take every recommended answer without asking |

### hutch machine rm

Move a machine's boxes to the others, then remove it; it's refused from then on.

With `--lost`, for a machine that's gone: its boxes come back elsewhere from their newest backups in the bucket (work since then is lost). First the machine is fenced over SSH, so it can't keep running its copies: its hutchd restarts with every box asleep. If it can't be reached, `--down` confirms it's off or cut off from the bucket and the other machines (stopped, unplugged, firewalled); Hutch can't check that for you, and a machine that's still running its boxes would keep two copies of each working.

```text
hutch machine rm <name> [flags]
```

| Flag | |
| --- | --- |
| `--down` | with `--lost`: go on when the machine can't be fenced over SSH, as it's off |
| `--lost` | the machine is gone: bring its boxes back elsewhere from the bucket |

### hutch machine tailnet

The lead can join your tailnet itself, as an embedded Tailscale node named `hutch-<machine>`, with no tailscaled installed: the console, /v1 and box previews are then reachable from your laptop or phone on the tailnet, alongside api.listen. You still sign in to the console (hutch web prints a link).

hutch machine tailnet its state and URL hutch machine tailnet up join, approving the node in a browser hutch machine tailnet up `--auth-key` - join with an auth key read from stdin hutch machine tailnet down leave: the node logs out and its listeners close.

The node's state stays in the lead's database, so after hutch machine lead the new lead is the same node, under the same name.

```text
hutch machine tailnet [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch machine tailnet down

Leave the tailnet: the node logs out, its listeners close, and its state is deleted.

```text
hutch machine tailnet down
```

### hutch machine tailnet up

Join the lead to your tailnet, with an auth key or by approving it in a browser.

```text
hutch machine tailnet up [flags]
```

| Flag | |
| --- | --- |
| `--auth-key <string>` | a Tailscale or Headscale auth key, or - to read it from stdin; stored sealed on the lead |
| `--control-url <string>` | the coordination server, for Headscale (default: Tailscale's) |
| `--wait <duration>` | how long to wait for the node to join, or for you to approve it (default `5m0s`) |

### hutch machine undrain

Let a draining machine take new boxes again.

```text
hutch machine undrain <name>
```

### hutch machine upgrade

Install this version of hutchd on the lead, then on every other machine, and restart them. Running boxes are checkpointed first and keep running; each worker reconnects within seconds. A worker that can't be reached over SSH is skipped and named. Before it restarts a machine it waits for the operations running (moves, resizes, template builds), and says which; Ctrl-C stops waiting and restarts nothing. It lists the commands a lead restart will end and asks before proceeding. Terminals and agents carry on.

```text
hutch machine upgrade [flags]
```

| Flag | |
| --- | --- |
| `--disk <string>` | blank disk to format for /var/lib/hutch (default: the only blank disk that isn't a cloud VM's temporary disk; none: an image file) |
| `--force` | install even when the machine runs this or a newer hutchd |
| `--hutchd <string>` | local hutchd binary for the machine (default: download the matching release, or use build output) |
| `--image-size <int64>` | size in GB of /var/lib/hutch.img when there's no blank disk (default: 80% of free space) |
| `--images <string>` | local directory with `vmlinux-<arch>` and terminfo.tar |
| `--yes` | take every recommended answer without asking |

### hutch mcp

Start the Hutch Model Context Protocol (MCP) server so coding agents and ADEs can manage Hutch sandboxes and run headless tasks as MCP tools.

By default, serves MCP over stdio using your local or SSH Hutch connection. Set `--url` (or HUTCH_API_URL) to connect via the HTTP API instead, or `--http` to serve MCP over Streamable HTTP.

```text
hutch mcp [flags]
```

| Flag | |
| --- | --- |
| `--http <string>` | serve MCP over Streamable HTTP on this address (e.g. 127.0.0.1:7422) instead of stdio; clients need the bearer token it prints, or HUTCH_MCP_TOKEN |
| `--token <string>` | Hutch HTTP API bearer token (default: HUTCH_API_TOKEN) |
| `--url <string>` | Hutch HTTP API base URL (default: HUTCH_API_URL; if empty, uses local/SSH RPC) |

### hutch mcp add

Add or update a shared MCP server across all MCP-capable agents.

```text
hutch mcp add <name> [flags]
```

| Flag | |
| --- | --- |
| `--arg <stringArray>` | argument for local stdio command (repeatable) |
| `--command <string>` | local stdio MCP server command |
| `--env <stringArray>` | sealed env var KEY=VALUE for stdio (repeatable) |
| `--environment <string>` | optional environment scope (default: all environments) |
| `--header <stringArray>` | sealed HTTP header KEY=VALUE (repeatable) |
| `--key-header <stringArray>` | HTTP header a stdio server sends its keys in (repeatable) |
| `--key-host <stringArray>` | HTTPS host[:port] a stdio server sends its keys to (repeatable) |
| `--profile <string>` | credential profile (default: the default profile) |
| `--transport <string>` | transport: http, sse, or stdio (default: inferred from `--url` or `--command`) |
| `--url <string>` | remote MCP server URL (http:// or https://) |

### hutch mcp import

List or promote MCP servers found in synced agent configs.

```text
hutch mcp import [flags]
```

| Flag | |
| --- | --- |
| `--agent <string>` | filter to servers from this agent |
| `--all` | promote all found servers not yet added |
| `--environment <string>` | optional environment scope for promoted server(s) |
| `--json` | output JSON when listing |
| `--name <string>` | promote the named server |
| `--profile <string>` | credential profile (default: the default profile) |

### hutch mcp list

List shared MCP servers configured on hutchd.

```text
hutch mcp list [flags]
```

| Flag | |
| --- | --- |
| `--environment <string>` | filter to servers applying to this environment |
| `--json` | output JSON |
| `--profile <string>` | credential profile (default: the default profile) |

### hutch mcp login

Sign in to an OAuth MCP server on hutchd (tokens never enter boxes).

```text
hutch mcp login <url> [flags]
```

| Flag | |
| --- | --- |
| `--client-id <string>` | pre-registered OAuth client ID (skips dynamic client registration) |
| `--client-secret <string>` | pre-registered OAuth client secret |
| `--name <string>` | server name for grants (default: derived from URL host) |
| `--no-browser` | print the sign-in URL without opening a browser |
| `--profile <string>` | credential profile (default: the default profile) |
| `--scope <string>` | OAuth scopes to request (default: server metadata scopes_supported) |

### hutch mcp logout

Sign out of an OAuth MCP server on hutchd and revoke its tokens.

```text
hutch mcp logout <name> [flags]
```

| Flag | |
| --- | --- |
| `--profile <string>` | credential profile (default: the default profile) |

### hutch mcp rm

Remove a shared MCP server from a profile.

```text
hutch mcp rm <name> [flags]
```

| Flag | |
| --- | --- |
| `--profile <string>` | credential profile (default: the default profile) |

### hutch models

List models by provider and the agents that can run them.

```text
hutch models [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |
| `--profile <string>` | credential profile whose providers to list (default: the default profile) |

### hutch notify

Test desktop or phone notifications.

### hutch notify test

Send a test notification: notify.command and Web Push to subscribed devices.

```text
hutch notify test [flags]
```

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch setup

Set up a machine you reach over SSH to run your boxes. It checks the machine, installs what's missing (packages, Firecracker, gVisor, BuildKit, hutchd as a service, the default image), makes it your machine, offers a bucket, and ends with hutch doctor. Run it again to update hutchd; boxes and state are kept.

```text
hutch setup <ssh-host> [flags]
```

| Flag | |
| --- | --- |
| `--disk <string>` | blank disk to format for /var/lib/hutch (default: the only blank disk that isn't a cloud VM's temporary disk; none: an image file) |
| `--force` | install even when the machine runs this or a newer hutchd |
| `--hutchd <string>` | local hutchd binary for the machine (default: download the matching release, or use build output) |
| `--image-size <int64>` | size in GB of /var/lib/hutch.img when there's no blank disk (default: 80% of free space) |
| `--images <string>` | local directory with `vmlinux-<arch>` and terminfo.tar |
| `--no-boxes` | a machine that only coordinates (machine.run_boxes = false): no KVM, XFS, or box runtimes needed |
| `--no-bucket` | no bucket for now (add one later with hutch machine bucket) |
| `--yes` | take every recommended answer without asking |

### hutch ssh-config

Add `<box>.hutch` hosts to ~/.ssh/config, for ssh and SSH editors (VS Code, Cursor, Zed).

```text
hutch ssh-config [flags]
```

| Flag | |
| --- | --- |
| `--print` | print the entry instead of writing it |
| `--yes` | write without asking |

### hutch user

Your agent config, MCP servers, and logins for every box.

### hutch user status

Show what the user layer holds.

```text
hutch user status
```

### hutch user sync

Copy agent config and MCP servers from this computer into the user layer.

```text
hutch user sync [flags]
```

| Flag | |
| --- | --- |
| `--yes` | apply without asking |

### hutch web

Print a one-time signed-in URL for the Hutch Web Console.

```text
hutch web
```

### hutch webhook

Send box events to URLs: each delivery is a POST of one hutch events `--json` line, with the headers Hutch-Event (the event below it matched), Hutch-Delivery (the same on each retry) and Hutch-Signature: "t=`<unix time>`,v1=`<hex HMAC-SHA256 of the time, a dot and the body, keyed with the endpoint's secret>`".

The events: created, asleep, awake, removed (a box), failed (a box failed or crashed), attention and finished. A delivery that doesn't get a 2xx answer is tried 5 times over about 7 minutes; a hutchd restart drops the ones still waiting.

### hutch webhook add

Add an endpoint, and print its secret once.

```text
hutch webhook add <url> [flags]
```

| Flag | |
| --- | --- |
| `--events <stringSlice>` | comma-separated events to send: created, asleep, awake, removed, failed, attention, finished (default: all) |
| `--json` | print as JSON |
| `--secret <string>` | the secret to sign with (default: a new one) |

### hutch webhook ls

List endpoints and their last delivery.

```text
hutch webhook ls [flags]
```

Also: `list`.

| Flag | |
| --- | --- |
| `--json` | print as JSON |

### hutch webhook rm

Remove an endpoint.

```text
hutch webhook rm <id>
```

Also: `delete`.

### hutch webhook test

Send an endpoint a "test" event now, once.

```text
hutch webhook test <id>
```
