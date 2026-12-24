# Projects and templates

Every box in a project starts from the project's template: a snapshot of a VM where your environment is built, dependencies are installed, and services are running. This page covers setting up a project, the recipe in `.hutch/`, and building, updating, and checking templates. For each recipe file's exact behavior, see the [recipe reference](reference/recipe.md).

## Set up a project

A project is a Git repository with an `origin` remote that the machine can clone. For a private GitHub repository, sign in to an account that can push to it with `hutch login gh`; `hutch init` links the project to that [account](agents.md#github-accounts). In your checkout:

```sh
hutch init
```

Init registers the project, starts a template box named `<project>-template` from Hutch's default image, and writes `.hutch/SETUP_PROMPT.md`. Give that prompt to Claude Code or Codex in your checkout: it explains the recipe and has the agent try each command in the template box before writing it down.

```sh
claude "$(cat .hutch/SETUP_PROMPT.md)"
```

When the agent is done, review what it wrote in `.hutch/` as you would any code: the recipe runs with your project's access.

## The recipe

| File | What it does |
| --- | --- |
| `Dockerfile` | The environment: system packages, runtimes, databases. Built on the machine with `.hutch/` as its context. Start from `ghcr.io/mouizahmed/hutch-default`. |
| `services` | One command per line for services every box runs, started as `dev` and restarted if they exit. |
| `on-create.sh` | Runs as `dev` in `/workspace` after checkout, in the template and again in each new box: install the project's dependencies here. |
| `verify.sh` | Runs as `dev` after `on-create.sh` and must exit 0, or no template is made: build the project, run fast tests. Boxes run it again after an agent's turns too: see [checking an agent's work](#checking-an-agents-work). |
| `uploads.txt` | Files from your checkout that boxes need but Git must never have, like `.env.local`. |
| `hutch.toml` | Project settings: box size, disk, idle timeout, and requests like private network targets. |

None of them is required: without a Dockerfile, the default image is used. `image = "node:22"` in `hutch.toml` uses a published image instead, and takes the place of the Dockerfile.

The default image is Ubuntu 24.04 with Git, curl, tmux, the GitHub CLI, Node 24, uv, build-essential, an SSH server, and the tools in [seeing what agents build](#seeing-what-agents-build). Every box adds a `dev` user (uid 1000) with passwordless sudo and the agents' CLIs. There's no systemd: long-running services go in `services`.

`hutch.toml` is the one recipe file read on your computer rather than in the VM. A typical one:

```toml
version = 1
size = { cpu = 4, memory = "8G" }   # Next.js build + Postgres
disk.size = "50G"                   # node_modules and a seed database
idle_timeout = "10m"
```

Every box in the project gets this size, so keep it modest. `hutch sizes` shows the options and how many of each fit on your machines. See [configuration](configuration.md) for the other settings.

## Build and snapshot

```sh
hutch template build       # run the recipe in a fresh VM and verify it
hutch template snapshot    # freeze the build as the next template version
```

A build clones the commit at your checkout's `HEAD`, so the recipe must be committed and pushed. If it isn't, the build says what's missing (uncommitted `.hutch/` changes, unpushed commits) and offers to commit and push before it starts; `--commit` does that without asking. `hutch.toml` can stay uncommitted.

The first build of a project, and the first after its settings change, opens the project form to confirm the box size, disk, and idle timeout. `--cpu`, `--memory`, `--disk`, and `--idle` set them directly, and `--yes` accepts them as they are.

A build runs, in order: the image, the checkout, your files from `uploads.txt`, the agents' CLIs, `services`, `on-create.sh`, and `verify.sh`. It then reports the peak memory and CPU it used, which helps with sizing. A build that fails leaves the template box running so you can look: `hutch template shell`.

## Checking an agent's work

When an agent finishes a turn (it rings the terminal bell, which Claude Code and Codex do as Hutch sets them up) and nobody is watching its terminal, the box runs `.hutch/verify.sh` in the agent's checkout (its worktree, if it has one). While it runs, the terminal shows as `verifying`. If it fails, the end of its output goes back to the agent as its next message, and the agent fixes it. That repeats up to `verify.attempts` times (3 by default). You're notified once: when `verify.sh` passes, or when the attempts run out. It doesn't run when nothing changed since it last passed, for an agent that asks before acting (whose stop may be a permission question), or while you're attached. A message you send starts a new count. `verify.attempts = 0` turns it off, and `verify.timeout` (10 minutes by default) bounds each run.

### Pull request checks

When the agent's branch has an open pull request, the round goes on after `verify.sh` passes (or straight away, in a project without one): the box reads the pull request's checks with `gh`, under the box's GitHub login, and waits for them to finish, showing the terminal as `verifying` meanwhile. A failed check goes back to the agent with its name, its link and, for a GitHub Actions job, the end of its failed steps' log, and the agent fixes it, commits and pushes. CI failures and `verify.sh` failures draw on the same `verify.attempts`, and you're still told once: when `verify.sh` and the checks both pass, or when the attempts run out.

- **What starts a round** is the agent's turn ending, as for `verify.sh`, not a push: a box can't see pushes, and an agent pushes in the middle of turns. A round finds the pull request with `gh pr view` from the agent's checkout and waits on whatever commit its head is. If the head hasn't moved since a failure went back, the agent is told to push its fix.
- **How long it waits** is `verify.ci_timeout`, 30 minutes by default. Checks still running then end the round with a `ci_pending` notification instead of a verdict. A pull request with no checks after 90 seconds is taken to have no CI. Checks that already passed on the same head aren't waited on again. The box counts as in use while the round waits, so it doesn't sleep under it.
- **`verify.sh` gates the wait, not the push.** Hutch can't stop an agent's `git push`; it only waits for CI once `verify.sh` has passed, so a turn that breaks `verify.sh` goes back to the agent without anyone waiting on CI. Have your agent run `verify.sh` before it pushes if a failed CI run costs you something.

There's nothing to wait for, and the round ends as before, without an open pull request, or when the project has no [GitHub account](agents.md#github-accounts). `verify.ci = false` turns this part off and keeps `verify.sh`. A message you send, or attaching to the terminal, ends the wait.

`snapshot` builds first when needed, waits for the services to be up, and saves the next version. Building and snapshotting the same commit again reuses the build. New boxes start from the newest version; boxes that exist already keep their own environment.

```sh
hutch template versions
```

Hutch keeps the newest `retention.template_versions` versions (2 by default), and any version a box was forked from.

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

## Change the environment

Edit `.hutch/` in your checkout, commit, and run `hutch template snapshot` again. To have an agent make the change, start one on the template box:

```sh
hutch terminal template "Add Redis 7 and start it as a service"
```

It works in the template box, tries commands there, and commits its recipe changes inside the box. The next build brings that work into your checkout on a branch named `hutch/template`, shows the commits, and merges them into your branch after you confirm. A merge that conflicts is undone and the template box keeps its work, so you can merge `hutch/template` yourself. Anything changed in the template box outside `.hutch/` is thrown away at the build.

`on-create.sh` runs again in every new box, whose branch may be newer than the template. Keep it incremental, like `npm install --prefer-offline` or pending migrations, so new boxes stay fast while the template does the slow first run. If it fails in a new box, the box is created anyway with a warning.

## Files that aren't in Git

List them in `.hutch/uploads.txt`, one path per line, relative to the repository:

```text
.env.local
fixtures/seed.sql
```

At each build, Hutch uploads them from your checkout to the machine, encrypted, and writes them into the template box's checkout. Git is told to ignore them there, so an agent's `git add -A` can't commit them. They're in every box made from that template, and in its snapshots: treat them as visible to every agent in the project. Removing `uploads.txt` removes them from the next build.

## Check a recipe

```sh
hutch doctor --template
```

This builds the committed, pushed recipe twice from scratch in temporary boxes, without the Dockerfile layer cache, and compares the two: package and tool versions, and the project's files that Git doesn't ignore. It also starts each MCP server, yours from `hutch user sync` and the repository's, and asks it for its tools, without running any. Two builds that differ usually mean an unpinned dependency. For your own checks, such as hashing generated files Git ignores, add `.hutch/fingerprint.sh`. The temporary boxes are removed afterwards, and the working template is left as it was.

## In the web console

The Projects page of [the web console](console.md) shows where each template stands: its template box, the peak use of the last build, and its versions. From there you can boot the template box, build, snapshot, and run the doctor. Booting a template box that didn't exist writes the same setup prompt into it, as `.hutch/SETUP_PROMPT.md`, and starts your default agent on it, so a new project can be set up without the CLI. The project's uploaded files are written into it as in a build. **Add project** suggests this for a GitHub repository with no recipe (`GET /v1/projects/recipe` is the check). `hutch template box` doesn't start an agent.

## Remove a project

```sh
hutch project rm
```

This removes the project's template versions and uploaded files from the machine. It's refused while the project has boxes: remove them first. It doesn't touch your repository.
