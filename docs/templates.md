---
title: "Environments and templates"
description: "Describe a box once, build it into a template, and start every box from it."
---

An environment is a reusable description of a box: the [repositories](#repositories) it checks out, its [recipe](#the-recipe), its [secret files](#files-outside-git), and its settings. Every new box of an environment starts from its template, or from a copy of such a box. The template is a saved VM where your environment is built, dependencies are installed, and services are running. This page covers setting up an environment, its recipe, and building, updating, and checking templates. For each recipe file's exact behavior, see the [recipe reference](reference/recipe.md).

## Set up an environment

The quickest way starts from a Git repository with an `origin` remote that the machine can clone. For a private GitHub repository, sign in to an account that can push to it with `hutch login gh`. `hutch init` uses your main [GitHub account](agents.md#github-accounts), or the one you name with `--github`. In your checkout:

```sh
hutch init
```

Init creates the environment and starts a template box named `<slug>-template` from Hutch's default image, with your default agent in it. The agent reads the code, tries out what it takes to build and test it, and writes a [recipe](#the-recipe). Watch it, or answer its questions, with the `hutch attach` command init prints. Nothing is written to your checkout.

When the agent is done, review what it wrote as you would any code, since the recipe runs with your environment's access, and save it to the environment:

```sh
hutch env recipe import <slug> --template-box
hutch template publish
```

The console does the same: **Add environment** with **Boot template box**, then **Save from template box** on the environment's page.

## Repositories

An environment has any number of repositories, each at a path under `/workspace`:

| Layout | Repositories |
| --- | --- |
| No repository | none; `/workspace` is an empty directory |
| One repository | it, at `.` (`/workspace` itself) |
| A repository with a companion inside it | `hutch` at `.` and another at `private` |
| Side by side | one at `frontend`, one at `backend`, none at `.` |

A repository nested in the one at `.` is added to the outer one's `.git/info/exclude`, so the outer `git status` stays clean. A path can't be one the outer repository already tracks, and only the repository at `.` can hold others. Each may have a `ref` to build from, else its default branch. In a box, each is on the branch `hutch/<box>`.

Two environments can share a repository, such as `myapp-dev` and `myapp-staging` with different recipes and secrets. Commands that take a repository URL to mean an environment then ask you to name one by its slug.

`hutch init` makes an environment with one repository. Add others, or make an environment without one, from the CLI, the console's **Environments** page or the [API](api-and-mcp.md#environments).

## Manage environments from the CLI

| Command | What it does |
| --- | --- |
| `hutch env create`, `ls`, `rm` | make, list and remove environments |
| `hutch env rename <environment> --name <name> --slug <slug>` | change the display name, the slug, or both |
| `hutch env repo ls`, `add`, `rm` | list and change its repositories |
| `hutch env recipe ls`, `get`, `set`, `rm` | work with its recipe files |
| `hutch env recipe import` | copy recipe files from a folder, a GitHub repository or the template box |
| `hutch env recipe history`, `restore` | list its revisions, and use an older one again |
| `hutch env secrets ls`, `set`, `rm` | work with its [secret files](#files-outside-git) |
| `hutch env profile`, `github` | its credential profile and GitHub account |
| `hutch env isolated` | turn [isolation](#isolated-environments) on or off |
| `hutch env apply` | [apply config](#after-a-change-to-an-environment) to running boxes |

`hutch new --env <slug>` and `hutch template ... --env <slug>` name the environment, which you need outside its checkout or when several share the repository. The [CLI reference](reference/cli.md) has each command's arguments and flags.

Remove the environment's boxes and [snapshots](boxes.md#snapshots) before changing its slug. The new slug determines the names Hutch gives future boxes and the name of its next template box.

## The recipe

An environment has one recipe, a small set of files that Hutch keeps. Builds read nothing from your repositories but their code. Edit the files on the environment's page, with `hutch env recipe set`, or through the [API or MCP](api-and-mcp.md#environments).

| File | What it does |
| --- | --- |
| `Dockerfile` | The environment: system packages, runtimes, databases. Built on the machine with the recipe as its context, so it can copy other files you add to the recipe. Start from `ghcr.io/mouizahmed/hutch-default`. |
| `services` | One command per line for services every box runs, started as `dev` and restarted if they exit. |
| `on-create.sh` | Runs as `dev` in `/workspace` after checkout, in the template and again in each box [made from the template](how-boxes-are-made.md): install the project's dependencies here. |
| `verify.sh` | Runs as `dev` after `on-create.sh` and must exit 0, or no template is made: build the project, run fast tests. Boxes run it again after an agent's turns too: see [checking an agent's work](#checking-agent-work). |
| `hutch.toml` | Environment settings: box size, disk, idle timeout, and requests like private network targets. |

None of them is required: without a Dockerfile, the default image is used. `image = "node:22"` in `hutch.toml` uses a published image instead, and takes the place of the Dockerfile. It needs `/bin/sh`; Hutch [installs](reference/recipe.md#build-order) the tools it lacks, sudo included.

The default image is Ubuntu 24.04 with Git, curl, tmux, the GitHub CLI, Node 24, uv, build-essential, an SSH server, and the tools in [seeing what agents build](#seeing-what-agents-build). Every template adds a `dev` user (uid 1000) with passwordless sudo, and the agents' CLIs. There's no systemd: long-running services go in `services`.

A typical `hutch.toml`:

```toml
version = 1
size = { cpu = 4, memory = "8G" }   # Next.js build + Postgres
disk.size = "50G"                   # node_modules and a seed database
idle_timeout = "10m"
```

Every box made from the template gets this size, so keep it modest. `hutch sizes` shows the options and how many of each fit on your machines. See [configuration](configuration.md) for the other settings.

### Revisions

Every change to the recipe makes a new revision: r1, r2, r3. The newest is the one builds use, and each template version says which it was built from. Pick an older revision on the environment's page to read it, and **Restore** to use it again, or:

```sh
hutch env recipe history <slug>
hutch env recipe restore <slug> r3
```

Restoring makes a new revision too, so nothing is lost. Hutch's database is the only place a recipe is kept: set up [backups](backups.md), or keep a copy elsewhere with `hutch env recipe get`.

### Import a recipe

Import copies files into the recipe once. Nothing stays linked to where they came from.

```sh
hutch env recipe import <slug> ./my-recipe                       # a folder on this computer
hutch env recipe import <slug> --repo github.com/me/app --ref dev   # its .hutch/ folder on GitHub
hutch env recipe import <slug> --template-box                    # what the setup agent wrote
```

It shows which files are new and which would replace yours, and asks before it replaces any. Files are copied whole, never merged, and the recipe's other files stay as they are.

### Several repositories

There is one recipe for all of an environment's repositories, so its scripts set up each one:

```sh
(cd frontend && npm install)
(cd backend && go mod download)
```

### Setup that differs by branch

A template is built from one recipe, and every new box runs that template's `on-create.sh`, whatever its branch. Commands like `npm install` still follow the branch, since they read its own files. For setup that has to change with the code, keep a script in the repository and call it from `on-create.sh`, like `./scripts/setup.sh`. For a branch that needs another Dockerfile for a while, make a second environment.

## Build and publish

```sh
hutch template build       # run the recipe in a fresh VM and verify it
hutch template publish     # freeze the build as the next template version
```

Before a version is put in use, Hutch starts a box from it and removes the box again. If that box doesn't start, nothing is published: new boxes keep coming from the version before, and the build stays in the template box.

Without `--env <slug>`, they build the environment of the repository you're in. A build clones each repository from its remote, at the branch the environment names or its default one; `--ref <branch>` builds another. Commits you haven't pushed aren't in it, and a build says so when your checkout has any. `--cpu`, `--memory`, and `--disk` override `hutch.toml` for one build. `hutch template publish` publishes a finished build in the template box as it is, so it refuses them then.

A build runs, in order: the image, the checkout, the agents' CLIs, [submodules](#new-boxes-start-on-the-latest-code), the environment's secret files, `services`, `on-create.sh`, and `verify.sh`. It then reports the peak memory and CPU it used, which helps with sizing, and how long each step took, as a failed one does too. A build that fails leaves the template box running so you can look: `hutch template shell`. If there was no template box before and the build stops before the checkout (a ref that isn't on the remote, a repository it can't clone), it leaves none.

`publish` builds first when needed, waits for the services to be up, and saves the next version. Building and publishing the same commit again reuses the build. Publishing puts the new version in use: new boxes start from it, and boxes that exist already keep their own environment.

```sh
hutch template versions
```

Hutch keeps the newest `retention.template_versions` versions (3 by default), the one in use, and any version a box was forked from.

### Go back to an earlier version

If a new version is bad, put an earlier kept one in use, with **Use this version** in the environment's **Template versions** card, or:

```sh
hutch template use v2                  # asks about the recipe at a terminal
hutch template use v2 --restore-recipe
```

New boxes start from it until the next publish, with the environment's current [secret files](#files-outside-git). Nothing is built, and no box or version changes. If the version was built from another [recipe](#the-recipe) than the current one, you can restore that revision too; otherwise the recipe stays, so the next build still uses it. `hutch template versions` marks the version in use, and it can't be removed. When Hutch [publishes it again](install.md#upgrading) for a newer guest, the copy takes its place.

### New boxes start on the latest code

A box made from the template fetches its repositories and checks out each one's base branch as it is on origin now, or its default branch, also after that was renamed. The checkout is forced: changes the build left to files Git tracks are dropped, so put what every box needs in `on-create.sh`, which runs after it. Repository hooks don't run. A base branch that's gone from origin fails the create.

Submodules are initialised in builds and new boxes, with the box's own GitHub login (their SSH addresses on GitHub are fetched over HTTPS) and under the box's network limit: in a `deny` or `allowlist` environment, list any other host they're on in `network.domains`. They're fetched over HTTPS or SSH only, and one that can't be fetched fails the build or the create.

### The network during a build

The image's build, including a Dockerfile's `RUN` steps, reaches the internet, but not your private network.

When the environment's `network.egress` is `deny` or `allowlist` (an [isolated environment's](#isolated-environments) is `deny` unless it says otherwise), the box is then online only while Hutch sets it up: missing tools, the clone, the agents' CLIs, agent-browser, tuistory, the [desktop](#a-desktop) and your `user-setup.sh`. The limit is in force before the environment's secret files are written and before `services`, `on-create.sh` and `verify.sh` run, and stays on a build that fails. Those can download only from hosts the policy allows, so put other downloads in the Dockerfile or list their hosts in `network.domains`.

A template like this keeps the agents' CLIs it was built with until you rebuild it.

## Checking agent work

When an agent finishes a turn (it rings the terminal bell, which Claude Code and Codex do as Hutch sets them up) and nobody is watching its terminal, the box runs the recipe's `verify.sh` in the agent's checkout (its worktree, if it has one). While it runs, the terminal shows as `verifying`. If it fails, the end of its output goes back to the agent as its next message, and the agent fixes it. That repeats up to `verify.attempts` times (3 by default). You're notified once: when `verify.sh` passes, or when the attempts run out. It doesn't run when nothing changed since it last passed, for an agent that asks before acting (whose stop may be a permission question), or while you're attached. A message you send starts a new count. `verify.attempts = 0` turns it off, and `verify.timeout` (10 minutes by default) bounds each run.

### Pull request checks

When the agent's branch has an open pull request, the round goes on after `verify.sh` passes (or straight away, in an environment without one): the box reads the pull request's checks with `gh`, under the box's GitHub login, and waits for them to finish, showing the terminal as `verifying` meanwhile. A failed check goes back to the agent with its name, its link and, for a GitHub Actions job, the end of its failed steps' log, and the agent fixes it, commits and pushes. CI failures and `verify.sh` failures draw on the same `verify.attempts`, and you're still told once: when `verify.sh` and the checks both pass, or when the attempts run out.

- **What starts a round** is the agent's turn ending, as for `verify.sh`, not a push: a box can't see pushes, and an agent pushes in the middle of turns. A round finds the pull request with `gh pr view` from the agent's checkout and waits on whatever commit its head is. If the head hasn't moved since a failure went back, the agent is told to push its fix.
- **How long it waits** is `verify.ci_timeout`, 30 minutes by default. Checks still running then end the round with a `ci_pending` notification instead of a verdict. A pull request with no checks after 90 seconds is taken to have no CI. Checks that already passed on the same head aren't waited on again. The box counts as in use while the round waits, so it doesn't sleep under it.
- **`verify.sh` gates the wait, not the push.** Hutch can't stop an agent's `git push`; it only waits for CI once `verify.sh` has passed, so a turn that breaks `verify.sh` goes back to the agent without anyone waiting on CI. Have your agent run `verify.sh` before it pushes if a failed CI run costs you something.

There's nothing to wait for, and the round ends as before, without an open pull request, or when the environment has no [GitHub account](agents.md#github-accounts). `verify.ci = false` turns this part off and keeps `verify.sh`. A message you send, or attaching to the terminal, ends the wait.

## Seeing what agents build

Agents in a box see web apps and terminal programs without a display. The default image has [agent-browser](https://github.com/vercel-labs/agent-browser) 0.45.0, a browser CLI for agents, with a headless Chrome for Testing 160, and [tuistory](https://github.com/remorses/tuistory) 0.12.0, which runs a terminal program in the background for an agent to type into, read, and screenshot. Where agents are installed in a box whose image lacks them, they're installed too, when the image has npm (and, for Chrome, `apt-get`). Each tool's skill goes into `~/.claude/skills` and `~/.codex/skills`; a skill of the same name from `hutch user sync` is kept instead. Chrome for Testing has no Linux arm64 build, so on an arm64 machine agent-browser has no browser unless the image brings one (`google-chrome` or `chromium` on `PATH`).

tuistory emulates its terminal. To show what a real terminal emulator receives and draws, add Factory's [true-input](https://github.com/factory-ai/factory-plugins/blob/e63e519a736140c86f37be95a529a0c44dc9a96e/plugins/droid-control/skills/droid-control/atoms/true-input/ATOM.md) to your Dockerfile. Its `tctl` runs kitty in a headless Wayland compositor (cage), types with wtype, and takes screenshots with grim, all rendered in software. Only its Linux mode works in a box: its macOS and Windows modes need nested virtualization. The Linux mode runs under gVisor.

```dockerfile
FROM ghcr.io/mouizahmed/hutch-default
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      cage wtype grim kitty libgl1-mesa-dri python3 \
 && rm -rf /var/lib/apt/lists/* \
 && install -d -m755 /usr/local/libexec \
 && curl -fsSL -o /usr/local/libexec/tctl \
      https://raw.githubusercontent.com/factory-ai/factory-plugins/e63e519a736140c86f37be95a529a0c44dc9a96e/plugins/droid-control/bin/tctl \
 && echo "47a3db3136e49f6c1563b22b06d19eeb654bca5280fc57f8f312eb71e48aba80  /usr/local/libexec/tctl" | sha256sum -c --quiet \
 && chmod 755 /usr/local/libexec/tctl
# Boxes have no /run/user, where tctl keeps the compositor's socket by default.
COPY --chmod=755 <<'EOF' /usr/local/bin/tctl
#!/bin/sh
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/tmp/runtime-$(id -u)}"
mkdir -p -m 700 "$XDG_RUNTIME_DIR"
exec /usr/local/libexec/tctl "$@"
EOF
```

In the box:

```sh
tctl launch "bash" -s demo --backend true-input
tctl -s demo type "echo hello" && tctl -s demo press enter
tctl -s demo screenshot -o /tmp/demo.png
tctl -s demo close
```

## A desktop

With `desktop = true` in `hutch.toml`, or the **Desktop** switch in the environment's settings, the next template and every box from it have a Linux desktop: XFCE, with [Selkies](https://github.com/selkies-project/selkies) to stream it. It's running when a box starts, and windows stay open through sleep, wake and a fork.

- **Programs** started in a terminal, by an agent or with `hutch exec` open on the desktop.
- **agent-browser** opens its Chrome there instead of hiding it, so you can watch it, or sign in to a site for the agent to carry on from. An agent can use whatever you sign in to in its browser.
- **Chrome** is also the desktop's own browser, for the dock and for links. Its logins are kept apart from agent-browser's, but not out of an agent's reach: both run as `dev`.
- **Agents** can use any other program on it, through [an MCP server they all have](agents.md#the-desktop-server). A few programs' windows, such as Tk's, are refused.
- **The screen** is 1280x960 until a viewer opens, then takes the size of the viewer's window, a phone held upright included. It never blanks.
- **To open it**, use the **Desktop** button on the box's page or `hutch desktop <box>`; see [Open a desktop](networking.md#open-a-desktop).

A box made without a desktop can [be given one](boxes.md#add-a-desktop) as it runs. That changes only the box: for every new one, set `desktop = true`.

It works on the default image and on any image with `apt-get`; the build fails on another. It adds about 200 MB to the template's disk, and as much to an idle box's memory before any program is opened. Selkies is served on port 6080 of the box's loopback, without a password, so anything in the box can see and control the desktop.

## Change the environment

Edit the recipe and run `hutch template publish` again. To have an agent make the change, start one on the template box:

```sh
hutch terminal template "Add Redis 7 and start it as a service"
```

It works in the template box, tries commands there, and changes the recipe in `/var/lib/hutch/recipe/`. Review it and save it with `hutch env recipe import <slug> --template-box`, then build. Anything else changed in the template box is thrown away at the build.

`on-create.sh` runs again in every new box made from the template, whose branch may be newer than it. Keep it incremental, like `npm install --prefer-offline` or pending migrations, so new boxes stay fast while the template does the slow first run. If it fails in a new box, the box is created anyway and [says so from then on](boxes.md#setup-problems).

## Files outside Git

Files that boxes need but Git must never have, like `.env.local`, are the environment's secret files. Add them on the environment's page, or by their path under `/workspace`:

```sh
hutch env secrets set <slug> .env.local .env.local     # path in the box, local file
hutch env secrets ls <slug>
```

They're stored encrypted on the machine, and written into each template build and each new box. Git is told to ignore them there, so an agent's `git add -A` can't commit them. They're in every box of the environment, and in its backups: treat them as visible to every agent in the environment.

A new box gets the secret files the environment has when it's made, whatever its template was built with, written before `on-create.sh`. A fork, or `--from` a box, keeps its source's instead: it counts as outdated when they are, and Apply config updates it. See [what a new box gets](how-boxes-are-made.md).

When the current files differ from the template's, Hutch also deletes the ones removed since and restarts the recipe's `services`, so none runs on old values. Containers or processes that `on-create.sh` or you started aren't restarted. If the files can't be written, the box isn't created. A template with other secrets still counts as out of date, since what its build made may hold old values: rebuild it to be rid of them.

An environment's secret files can be 1 MiB together, counting each file's path and 256 bytes of its own. One that would go over is refused when you add it.

A secret file is only written inside the checkout. If a folder in its path is a symlink in the box, the file is refused and named, and nothing is written where the link leads.

[Apply config](#after-a-change-to-an-environment) brings a running box's files up to date. It replaces and deletes files that still hold what Hutch wrote there. A file you've edited in the box, or one of your own at a secret's path, is left as it is: the result names it and the box stays outdated. Delete it in the box and apply again to get the environment's file, or nothing if it was removed. An edited file whose secret hasn't changed is left without a word. Renaming a secret removes the old path and writes the new one. A removed secret that had replaced a file in the repository leaves it deleted; `git checkout` brings the repository's back.

Removing or changing a secret doesn't take it out of template versions or a box's earlier backups, or out of what a build or a running service made of it. Revoke a key that leaked at its provider.

## Check a recipe

```sh
hutch doctor --template
```

This builds the environment from scratch in a temporary box, without the Dockerfile layer cache, and runs `verify.sh`. It takes as long as a first build. It also starts each MCP server, yours from `hutch user sync` and the repository's, and asks it for its tools, without running any. The temporary box is removed afterwards, and the working template is left as it was.

With `--twice` it builds a second time and compares the two: package and tool versions, and the environment's files that Git doesn't ignore. Builds that differ usually mean an unpinned dependency. Two builds minutes apart can also resolve "latest" to the same version, so a match doesn't prove everything is pinned. For your own checks, such as hashing generated files Git ignores, add a `fingerprint.sh` to the recipe.

## Past builds

The **History** card on the environment's page lists its last 20 setups, builds, publishes and doctor runs; click one for its log. In the CLI:

```sh
hutch operations --env <slug>
hutch operations <id> --log
```

Logs keep the last 256 KB of each run and are stored encrypted on the machine, since a build can print secrets.

## In the web console

The Environments page of [the web console](console.md) shows where each template stands: its template box, the peak use of the last build, and its versions. From there you can boot the template box, build, publish, and run the doctor. Booting a template box that didn't exist starts your default agent in it to write a recipe, when the environment has none and isn't isolated.

## Isolated environments

Mark an environment `isolated` (in the console's **Add environment** dialog, or `"isolated": true` in the API) for code you don't trust. Its boxes and template builds get no logins, no GitHub account or credential profile, and none of the config or MCP servers from `hutch user sync`, and reach no host unless its `hutch.toml` asks for egress or you pass it when making the box. Its builds have the network [as any limited environment's do](#the-network-during-a-build), and its Dockerfile's `RUN` steps never see your secret files or logins. Secret files you add are readable by the code in its boxes, so Hutch warns you when you add one. Its template keeps the agents' CLIs it was built with until you rebuild it. Boxes made before it was isolated may hold your files, so forking them is refused, as is making a box from a template built before: build a new one with `hutch template publish`. See [running untrusted code](security.md#running-untrusted-code).

## After a change to an environment

Each change to what boxes are set up with raises the environment's `config_version`. The template version in use is then `template_stale`, with `stale_reasons` (`repos`, `recipe`, `secrets`, `settings`), and boxes set up with older config are listed in `outdated_boxes`. **Apply config** on the environment's page (`POST /v1/environments/{id}/apply-config`) brings running boxes up to the current [secret files](#files-outside-git), logins and network policy without restarting them or their services. Sleeping boxes are reported and left alone. Changed repositories and recipes are on a box's disk: rebuild the template, and make new boxes from it.

## Remove an environment

```sh
hutch env rm <environment>
```

This removes the environment's template box and versions, its recipe with every revision, its secret files and its history. `hutch env rm` asks first. It stops what still runs in it and waits up to a minute for that to end: a build, a publish, a refresh, the doctor, a box that isn't set up yet. Nothing new starts in it meanwhile. It doesn't touch your repositories.

It's refused while it has boxes, also ones whose `on-create.sh` still runs, or [snapshots](boxes.md#snapshots): remove them first. A box whose create was cut off on a machine that's away counts too, since it may hold work: start that machine, or remove it with `hutch machine rm <name> --lost` if it's gone for good. The box is then kept if the bucket has a backup of it from after its create.
