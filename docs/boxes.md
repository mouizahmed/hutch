---
title: "Boxes and terminals"
description: "Make boxes, work in their terminals, and sleep, move, resize and remove them."
---

A box is one agent's computer: a copy of the environment's template with its own files, processes, services, and branch. This page covers making boxes, working in their terminals, and sleeping, moving, resizing, and removing them. Most of it is also in [the web console](console.md).

## Make a box

In a checkout of an environment's repository, once it has a template:

```sh
hutch new "Fix the flaky login test"
```

[What it gets](how-boxes-are-made.md) depends on how you make it. This one is a copy of the [template version in use](templates.md#go-back-to-an-earlier-version), on a new branch `hutch/<box>` from the repository's default branch (or `base` in `hutch.toml`). The agent starts in `/workspace` with your prompt. A box you don't name gets a free one like `quiet-fox`, and an unnamed copy `<source>-fork-` and four hex digits, however you make it: `hutch`, `/v1`, MCP or the console.

A box name has up to 63 lowercase letters, digits and hyphens, and starts with a letter or digit. An environment keeps some names for itself: with slug `app`, `app-template`, `app-resolve`, `app-v1`, `app-v2` and so on, and their `-refresh` and `-<six hex digits>[-build]` forms. A box can't be given one of those, and a new environment can't take a slug whose names a box already has. Where Hutch names a box after another (`-fork-1a2b`, `-returned`), it cuts the first name to keep within 63.

| Flag | |
| --- | --- |
| `--agent codex` | Run this agent instead of the environment's `default_agent` or the credential profile's default agent. |
| `--model opus` | The agent's model, in the agent's own names, instead of the credential profile's for that agent. |
| `--profile work` | Take this [credential profile](agents.md#credential-profiles)'s logins, default agent and model, instead of the environment's or the default one. |
| `--github octocat` | For a box without an environment: the [GitHub account](agents.md#github-accounts) it clones, pushes and commits as, or `none`. Without it, the main one. |
| `--cmd bash` | Run any command instead of an agent. |
| `--on <machine>` | Start it on this machine; it waits there while that machine is full. |
| `--from <box>` | Copy a box, running or asleep, as `hutch fork` does (below), and start an agent in the copy. Takes `--branch`, `--cpu` and `--memory` too. |
| `--cpu <n>`, `--memory <size>` | With `--image` or `--from`. A box of an environment is the size its template was built with: these are refused, so change `size.cpu` and `size.memory` in its `hutch.toml` and rebuild, or `hutch resize` the box. |
| `--ttl 2h` | Remove the box after this long, running or asleep, with its backups; `hutch ls` shows when. Unpushed work goes with it. [Change it later](#change-when-a-box-is-deleted). |
| `--dry-run` | Say which template, logins, and network access the box would get, and start nothing. |

Outside an environment, or with `--image`, a box has no template, checkout or secret files. See [what a new box gets](how-boxes-are-made.md).

`--image base`, the default outside an environment, is a fork of its machine's default template: the default image with the agents installed. Another image boots cold, and Hutch then installs the agents in it; one that lacks what an agent needs is made anyway and [says so](#setup-problems).

```sh
hutch new --image node:22 --cpu 1 --memory 1G --cmd bash --name scratch
```

A box outside an environment is backed up, moved and restored like any other. Its backups are sealed with a key of its own instead of an environment's, so a machine hosting it can't read another box's.

The default template has its own size, which a box starts at unless you [set `size.cpu` or `size.memory`](configuration.md#grants) in your config or ask for another. The first box that needs it builds it, as does the first after an upgrade or a change of agents; others wait for that same build, which `hutch operations` lists and `hutch operations cancel` stops. A stop of `hutchd` waits for the new boxes that need it, and a build that nobody waits for is cut short and started again later. A step of it that makes no progress for a few minutes fails the build, `hutch doctor` shows why, and the next box builds again.

If the machines are full, or `limits.awake_boxes` (8) boxes are already awake, a new box queues and starts when there's room. `hutch ls` shows why it's waiting.

### Several at once

```sh
hutch new --count 3 --name fix "Fix the flaky login test"   # fix-1, fix-2, fix-3
```

`--count` makes up to 20 boxes from one source (the environment's template, an `--image`, or a box or snapshot with `--from`, or `--work-from`), each on its own branch, with the same prompt. Without `--name`, each is named as a single `hutch new` would name it. Every name is checked first, and one that's taken refuses them all.

They are made one at a time, as one operation: `hutch operations` says how many are done. When the machines are full the rest queue, as one box does. A box that fails leaves the others, and the command lists each with its error. `hutch operations cancel` stops what hasn't been made and keeps what has; Ctrl-C does the same while the rest are queued, and otherwise leaves the operation running.

With `--from <box>` or `--work-from`, the source is read once for each box: a running source pauses each time, as it does for one fork, and a box made later has what the source holds by then. Save a [snapshot](#snapshots) and use that to start them all from the same moment.

The console has a count under "Name and lifetime" in New box; the API has `POST /v1/boxes/batch` and MCP `hutch_create_boxes`.

## Terminals

A box has one terminal to start with, and any number more:

```sh
hutch terminal <box> "Write tests for the parser"     # another agent
hutch terminal <box> --agent codex "Review the diff"  # a different one
hutch terminal <box> --cmd "npm run dev"              # any command
hutch shell <box>                                     # bash, and attach to it
```

Terminals in one box share its files and services. Each keeps running when nothing is attached to it.

```sh
hutch attach <box>        # its terminals; wakes it if it's asleep
hutch attach <box>/2      # one terminal
```

Attaching without a number opens the first terminal still running. Detach with `Ctrl-]`; everything keeps running.

To work with terminals without attaching:

```sh
hutch send <box>/1 "Also update the changelog"   # type a message into an agent
hutch terminal rename <box>/2 "dev server"       # your name, over the title its program sets
hutch terminal rm <box>/2                        # close it, and what runs in it
```

## Look inside

```sh
hutch ls                          # boxes, their terminals, and what each is doing
hutch status <box>                # one box: branch, machine, model usage, terminals
hutch exec <box> -- git status    # one command, as dev; its output and exit code
hutch exec <box> --user root -- apt-get install -y jq
hutch diff <box>                  # its changes against its base, committed or not
hutch console <box>               # its serial console, even when the box is broken
```

`hutch ls` shows each terminal's state: working, waiting for you, or exited. `hutch events` follows the same as things change. With `--json` it prints a stable JSON line per event for scripts: box and terminal state changes, `idle` when an agent finishes its turn, `finished` when its task ends (its turn ended and the verify loop settled, or it exited) with how verify went, and `attention` when it wants you, and `usage` when the box's model requests reach new totals (`hutch events --help` lists the fields).

Model requests from a box go through the keys proxy, which counts them per box and per login. `hutch status <box>` shows the counts, and `hutch status <box> --json` has them as `usage`: one entry per login with `requests`, `errors`, `input_tokens`, `output_tokens` and `last_used`. They count from when the machine started. `hutch auth usage` lists every box's.

## Add a repository

`hutch repo add <box> <repo>` clones another repository into a running box. See [add a repository to a box](git.md#add-a-repository-to-a-box).

## What a save or a sleep does to a command

A command belongs to its box, not to the connection that started it. It ends when it finishes, its time limit passes, or whoever ran it cancels it or goes away, and the processes it was running end with it. This covers `hutch exec` and `hutch run`, `/v1` and MCP, detached commands, agent runs, `on-create.sh` and template builds.

| While it runs | What happens |
| --- | --- |
| A save, a fork or a backup of the box, or an upgrade of a worker machine | It carries on; you get all its output, once and in order, and its exit code |
| The box sleeps | It waits with the box. After a warm wake it carries on, and you get the rest |
| A cold boot, as after a power cut, or a rollback to an earlier save | It's gone: you're told so, and a detached command shows `failed` |
| A copy is made (a fork, `--from`) | The copy runs it on as an ordinary program, with no caller; its time limit still applies |
| `hutchd` restarts on the lead (a restart, or `hutch machine upgrade` of the lead) | Your connection drops with it, and the command is ended a minute later; detached commands are forgotten |

Connections to a box's ports stay open through a save and a fork, with nothing lost: `hutch forward`, SSH and editors, port previews and shared links. A terminal you're attached to in a Firecracker box attaches again by itself and redraws.

## Sleep and wake

Boxes sleep on their own after `idle_timeout` without activity, and wake when you attach, exec, or connect to a forwarded port. To do it yourself:

```sh
hutch sleep <box>
hutch wake <box>
```

Waking a box that's already awake succeeds and says so.

A box with [a desktop](templates.md#a-desktop) can sleep with its viewer still open: the open tab isn't activity, but a key press, a click or a pointer move on the desktop is, whether yours or an agent's. A [screenshot](api-and-mcp.md#use-a-desktop) isn't either, however often it's taken. So are a busy CPU and an attached terminal, as in any box, but not the CPU the desktop spends drawing and streaming itself. The tab then turns into a page with a **Wake box** button, and waking brings back the same windows. This goes for the desktop opened from the console or with `hutch desktop`; one reached over `hutch forward` or a share link wakes the box again when the viewer reconnects.

A warm wake brings back memory too, so programs carry on mid-command; a cold one boots from the disk. Sleep also ends the connections to the box, and `hutch forward` and `ssh` say that it did: attach and connect again after waking. See [how Hutch works](concepts.md#sleep-and-wake) for when each happens. A box awake for `limits.box_max_awake` (8 hours) without a break is put to sleep even mid-task. To stop a box sleeping for a while, [keep it awake](#keep-a-box-awake).

## Add a desktop

A box whose template has no [desktop](templates.md#a-desktop) can be given one while it runs, with **⋯** → **Add a desktop** on its page in the console, or:

```sh
hutch desktop <box> --add
```

This usually takes less than a minute, then prints the link that [opens it](networking.md#open-a-desktop). Without `--add`, `hutch desktop` asks first in a terminal, and fails in a script. What runs in the box goes on, and from then on sleep, wake, a copy and a cold boot treat it as a desktop that came with the template.

- **Terminals that were open already** don't know of the desktop, nor do the agents in them. Open a new terminal, or run `export $(cat /etc/hutch/desktop)` in the old one.
- **The box needs** an image with `apt-get`, 2 GB of memory and 500 MB of free disk, of which the desktop keeps about 230 MB, and nothing on port 6080 or display `:1`.
- **Its network** must reach `github.com`, `release-assets.githubusercontent.com` and the image's package mirrors. Hutch never lifts a box's limit for this: when `network.egress` keeps it from one of them, as in most [isolated environments](templates.md#isolated-environments), adding one fails and says which. Open the box with `hutch network <box> --egress open`, add the desktop, and set the limit again the same way; everything in the box can get out meanwhile.
- **If it's cut off** by a sleep, a delete, `hutch operations cancel` or a `hutchd` restart, the box works as before, and you can add the desktop again. Package changes already begun are finished in the background. An `apt-get` of your own that is running is waited for, up to 4 minutes.

A template box is refused: set `desktop = true` and build the template.

## Setup problems

A box can be made without everything asked of it: its `on-create.sh` failed, an agent couldn't be installed (in an image of your own that lacks what it needs, say), or a repository was added after the template was built. The box is usable, and keeps a list of what went wrong:

- the create says so as it happens, `/v1` and MCP answer with `warnings`, and `/v1/events` sends the box with them;
- `hutch ls` marks the box `problem`, `hutch status <box>` lists them, the console shows them on the box's page, and `GET /v1/boxes/{id}` and `hutch_get_box` have `warnings`;
- a copy of the box, and a template version published from it, have them too, since they have its disk. A dry run lists the template's.

The list stays for as long as the box does, even after you fix the box by hand: it says how the box was made. A box made anew doesn't have them.

A box whose record on its machine can't be read, as after a disk error, is `failed` and has a warning in the same places, and in `hutch doctor`, that says where its files are.

## Two things at once

Operations on one box end as if they ran one after the other, or one is refused with the reason. `/v1`, the CLI, MCP and the console answer alike.

A box is **being created** until it's set up and its `on-create.sh` has ended. `hutch ls`, its record (`creating`: `setup`, then `on_create`) and the console say so.

| While | Asked for | What happens |
| --- | --- | --- |
| Hutch sets the box up | Delete, or its `--ttl` passes | The create is cancelled and says its box was deleted |
| | Anything else: sleep, resize, move, copy, publish, network change, command, terminal, files, ports | Refused: `<box> is still being created` |
| `on-create.sh` runs | Command, terminal, files, ports | Works |
| | Delete | As above; a box with unsaved work needs `--force` |
| | Sleep, resize, move, copy, publish, network change | Refused |
| Sleep | Command or wake that wakes | Runs after the sleep, waking the box |
| | Command that doesn't wake | Told the box is asleep |
| | Sleep | Both succeed |
| Resize or move | Command | Waits, then runs |
| | Sleep or delete, while it waits for room | Stops waiting: the box stays asleep, or goes. A move not yet restoring is cancelled, and says why |
| Fork, or a box from a snapshot, waits for room | Sleep or delete of what it copies | The new box is called off, and nothing is made |
| Wake, resize, move, copy, publish, network change, delete | Sleep, wake, resize, copy, network change, delete | Waits its turn, then runs if it still can. Output and `hutch operations` say what it waits for |
| | A second move | Refused |
| Delete | A command already running | Ends: its box was deleted |

A box that goes while something waits for it answers as any missing box. A caller that disconnects stops waiting. Idle sleep, periodic saves, `limits.box_max_awake` and memory moves leave a box being created alone. A machine that runs out of memory can still put one to sleep: it's woken again and its create goes on.

## Fork a box

```sh
hutch fork <box> [--name <name>] [--branch <branch>] [--cpu <n>] [--memory <size>] [--on <machine>] [--ttl <duration>]
```

A running box is checkpointed and forked with its memory as it is now, so the copy starts running mid-command and the original runs on. A sleeping box is copied as it was saved: one that would wake cold, as after a resize, has its copy boot from its disk. The copy is made on the machine the box is on, and queues like any new box while that machine or `limits.awake_boxes` is full. A size the machine can't hold fails and makes nothing. [What a new box gets](how-boxes-are-made.md) has what comes from the box: its files, logins, network policy and size.

A box made with `--work-from` instead starts from the template, with the other box's branch, uncommitted and untracked files, and any repository inside the checkout, whole. Linked worktrees and changes inside submodules aren't copied, and the create says so.

In an environment it starts a new branch, `hutch/<name>` unless `--branch` names one. `--ttl 2h` removes the copy after that long, as for `hutch new --ttl`; a copy never takes its box's ttl. `--json` prints the new box. `POST /v1/boxes/{id}/fork`, `POST /v1/boxes` with `from` and the MCP `hutch_fork_box` tool do the same and take the same options; `hutch new --from <box>` also starts an agent in the copy.

## Snapshots

Save a box under a name, to start others from later:

```sh
hutch snapshot save <box> <name>
hutch new --from <name>
hutch snapshot ls [--env <environment>] [--json]
hutch snapshot rm <name>
```

A running box is saved first and runs on; a sleeping one isn't woken. The snapshot holds its files, uncommitted changes included, and its memory if it had any, along with its size, logins, network policy and idle settings. It never holds a `--ttl`. A template box, a template version, another snapshot and a box still being created can't be saved.

A snapshot's name is one no box or other snapshot has. It stays until you delete it: it never runs, is never cleaned up, and doesn't go with its box. `ls` shows how much disk each one takes, counting what it shares with its box, and whether it's in the [bucket](backups.md), where it outlives its machine. There's no limit on how many you keep. An environment that has snapshots can't be deleted until they are.

A box started from one is a [copy](#fork-a-box), made on the machine the snapshot is on, except that it gets the environment's secret files as they are now ([what a new box gets](how-boxes-are-made.md)). `hutch new --from`, `hutch fork` and `hutch run --push --from` all take a snapshot's name.

Deleting a snapshot leaves the boxes started from it. `/v1/snapshots` and the MCP tools `hutch_save_snapshot`, `hutch_list_snapshots` and `hutch_remove_snapshot` do the same.

## Move and resize

```sh
hutch move <box> --to <machine>
hutch resize <box> --cpu 8 --memory 16G --disk 100G
```

A move is warm between machines of the same machine class, and cold otherwise. With one machine there is nowhere to move to, and it's refused. A resize is always a cold boot: running processes restart, and each agent's terminal waits at its session picker. CPU and memory can go up or down; the disk only grows. A box that no longer fits its machine moves to one that does.

Both run on `hutchd`, not your terminal. Ctrl-C stops following and the operation goes on; `hutch operations` lists what is running, `hutch operations <id>` shows one, and `hutch operations cancel <id>` cancels it. See [long operations](api-and-mcp.md#long-operations).

## Remove a box

```sh
hutch rm <box>
```

This deletes the box and all its backups. Its name is free at once. When its machine is offline or the bucket doesn't answer, the box is deleted all the same, and the answer says what is still to be freed: that is done when the machine connects again, and tried every minute otherwise. `hutch doctor` lists what is left after five minutes. A box with uncommitted files or unpushed commits is refused unless you confirm (on a terminal, `rm` asks) or pass `--force`; that work goes with the box. Push the branch first, or bring it to your checkout with `hutch local`; see [review and deliver work](git.md). `DELETE /v1/boxes/{id}` and the MCP `hutch_remove_box` tool refuse the same way unless forced. A box made with `--ttl` (or `ttl` in the API) is removed this way, forced, once it expires.

## Change when a box is deleted

```sh
hutch ttl <box>       # when it will be deleted, if ever
hutch ttl <box> 2d    # delete it two days from now
hutch ttl <box> off   # keep it until you delete it
```

Set, extend, shorten or remove the time of any box, made with `--ttl` or not, running or asleep; a sleeping box isn't woken. A time counts from now. The console has it under **Deletion** in the box's **Settings** tab. `PATCH /v1/boxes/{id}` with `{"ttl": "2d"}` (`""` removes it) and the MCP `hutch_update_box` tool do the same. Once the old time has passed the box is being deleted and the change is refused. Template boxes, versions and snapshots have no deletion time, and a box still being created can't be changed.

## Keep a box awake

```sh
hutch awake <box>        # whether it's kept awake, and until when
hutch awake <box> 4h     # don't let it sleep for four hours
hutch awake <box> on     # until you turn it off
hutch awake <box> off
```

Quiet work pauses when a box sleeps: a dev server nobody is using, a scheduled job, a script waiting on something outside. A box kept awake doesn't sleep for being idle, nor at `limits.box_max_awake`. When the time ends, or you turn it off, it sleeps after its usual idle time, counted from then. A sleeping box is woken. `hutch ls` and `hutch status` show it, and the console has it under **Keep awake** in the box's **Settings** tab. `PATCH /v1/boxes/{id}` with `{"keep_awake": "4h"}` (`"on"`, or `""` to turn it off) and the MCP `hutch_update_box` tool do the same.

It costs memory: a box kept awake holds its memory the whole time, and counts against `limits.awake_boxes`. If its machine runs short of memory, it is the last to be put to sleep; `hutch status` then says why, and it stays kept awake when it next wakes. Sleeping it by hand turns it off. A copy of the box (a fork or a snapshot) isn't kept awake. The setting survives a restart of Hutch and a move; after a machine reboots, it doesn't start the box again. Template boxes, versions and snapshots can't be kept awake.

## Name, branch, and base

| | |
| --- | --- |
| Branch | `hutch/<box>`, at `/workspace` |
| Base | The repository's default branch, or `base` in `hutch.toml`; `hutch diff` and the task diff compare against it. |
| User | `dev`, with passwordless sudo |
| Network | Outbound internet; inbound only through Hutch, with [forwarded ports and SSH](networking.md) |
