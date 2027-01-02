---
title: "Recipe reference"
sidebarTitle: "Recipe"
description: "The exact behavior of each file in an environment's recipe."
---

An environment's recipe is the files its template is built from, kept by Hutch in numbered revisions. This page gives each file's exact behavior; for writing one, see [environments and templates](../templates.md).

## Files

| File | Required | Runs as | Where | When |
| --- | --- | --- | --- | --- |
| `Dockerfile` | no | the image build | on the machine, with the recipe as its context | Every build |
| `services` | no | `dev` | box init | From the build on, in every box |
| `on-create.sh` | no | `dev` | `/workspace` | Every build, and every box [made from the template](../how-boxes-are-made.md) or with `--work-from` |
| `verify.sh` | no, but recommended | `dev` | `/workspace` | Every build |
| `hutch.toml` | no | read by Hutch | | Every build, and commands for the environment |
| `fingerprint.sh` | no | `dev` | `/workspace` | `hutch doctor --template` only |
| anything else | no | copied by the Dockerfile | the image build | Every build |

A build uses the newest revision. A box has the recipe it was built with in `/var/lib/hutch/recipe/`, outside `/workspace`. A recipe is limited to 8 MB.

## Build order

`hutch template build` runs, in a fresh VM, stopping at the first step that fails:

1. **Image.** The published image named by `image` in `hutch.toml`, if set; else the `Dockerfile`, with the recipe as its context; else Hutch's default image. The machine caches layers, up to `machine.build_cache`.
2. **Boot** the template box from the image, with a `dev` user (uid 1000) added. An image's own uid-1000 user is taken over. Hutch then installs what the image lacks of bash, curl, ps, git and sudo, with `apt-get`, `apk`, `dnf` or `microdnf`, and gives `dev` passwordless sudo. The image needs `/bin/sh`. Without one of those package managers it needs bash, curl, ps and git too, and `dev` has sudo only if the image does.
3. **Checkout** of each repository under `/workspace`, owned by `dev`.
4. **Agents.** Each agent adapter's `install` command, as `dev` and all at once, skipped when the image already has the agent's command, or lacks what installing it needs (npm for pi, glibc for agy); then `gh`, agent-browser, Chrome for Testing and tuistory where the image lacks them, and their skills; then the desktop, with `desktop = true`; then your `~/.config/hutch/user-setup.sh`, if you have one.
5. **Secrets.** The environment's secret files, under `/workspace`, excluded from Git.
6. **Services.** `services` is installed and its commands start.
7. **`on-create.sh`**, with `bash -eo pipefail`.
8. **`verify.sh`**, with `bash -eo pipefail`. It must exit 0.
9. Processes `dev` left running outside the services and the desktop are stopped.

The build reports its peak memory and CPU use, and how long each step took. It must finish within `template.build_timeout` (1 hour). A failed build leaves the template box running for `hutch template shell`.

`hutch template publish` builds first unless the template box already holds a verified build of the same recipe, commits and secret files, waits up to `template.quiet_timeout` (2 minutes) for the services to be up, and saves the box. It then tries the saved box: it starts a box from it, with no network, and removes that box. Only if the box starts does it become the next template version; if it doesn't, the version in use stays, and so does the template box. The trial needs room for one box of the template's size. A publish that was cut off, by a restart or a power cut, is finished when the machine is back or leaves nothing. A second `hutch template publish` of an environment waits for the first.

## Dockerfile

Built on the machine, with BuildKit. Start from `ghcr.io/mouizahmed/hutch-default`, or any image. The build context is the recipe: `COPY` can reach other files in it but not your repositories, so install the code's own dependencies in `on-create.sh`.

`RUN` steps reach the internet but not your private network. `ADD` from a URL or a Git repository is refused, because BuildKit would download it from the machine's own network: use `RUN curl` or `RUN git clone`.

The default image is Ubuntu 24.04 with Git, curl, tmux, the GitHub CLI, Node 24 with npm, uv, build-essential, an SSH server, agent-browser with a headless Chrome for Testing, and tuistory: see [seeing what agents build](../templates.md#seeing-what-agents-build). There's no systemd in a box: Hutch's own init runs it.

Files a service writes should be owned by `1000:1000`.

### The default image

Each release publishes its default image, without Chrome, as `ghcr.io/mouizahmed/hutch-default`. A machine downloads it at setup and upgrade, by the digest built into `hutchd`, and adds Chrome for Testing straight from Google. When that fails, it builds the image itself. Your Dockerfile's `FROM` always uses the machine's own copy.

The published image holds Ubuntu 24.04's packages, each with its licence in `/usr/share/doc/<package>/copyright` and its source in Ubuntu's archive, and:

| Part | Licence | Its text in the image |
|---|---|---|
| [Node.js](https://github.com/nodejs/node), with npm and corepack | MIT, and those of what it bundles | `/usr/local/share/doc/node/LICENSE`, and beside each package in `/usr/local/lib/node_modules` |
| [uv](https://github.com/astral-sh/uv) | Apache 2.0 or MIT | `/usr/share/common-licenses/Apache-2.0` |
| [GitHub CLI](https://github.com/cli/cli) | MIT | `/usr/local/share/doc/gh/LICENSE`; `gh licenses` lists what it bundles |
| [agent-browser](https://github.com/vercel-labs/agent-browser) and its skill | Apache 2.0 | `/usr/local/lib/node_modules/agent-browser/LICENSE` |
| [tuistory](https://github.com/remorses/tuistory) and its skill | MIT | Its README; its dependencies', beside each in `/usr/local/lib/node_modules/tuistory/node_modules` |
| [resvg-wasm](https://github.com/thx/resvg-js), which tuistory uses | MPL 2.0 | `/usr/share/common-licenses/MPL-2.0` |

## services

One shell command per line, run by `/bin/sh -c` as `dev`. Blank lines and lines starting with `#` are skipped. Each service is restarted if it exits, and logs to `/var/log/hutch/service-<n>.log`.

```text
postgres -D /var/lib/postgresql/data
redis-server --save ""
```

Services are running in the template version, so every box starts with them up. After a box's cold boot, they start again.

## on-create.sh

Runs after checkout: in the build, where a failure fails the build, and again in every box made from the template or with `--work-from`, on the box's own branch, which may be newer than the template. A copy of a box doesn't run it. In a new box, a failure is reported and the box is created anyway.

Keep it incremental, so the template does the slow first run and boxes are quick: `npm install --prefer-offline`, pending migrations.

## verify.sh

Runs after `on-create.sh` in the build only, and must exit 0, or no template is made. Prove the project works: build it, run a fast subset of the tests, or start the server and request a health endpoint. Stop whatever it starts before it exits; anything it leaves running is stopped.

Without one, a build says nothing checked the project builds or runs, and `hutch doctor --template` warns.

## hutch.toml

The environment's settings, starting with `version = 1`. It sets `size`, `disk.size`, `idle_timeout`, `idle.cpu_threshold`, `base`, `default_agent`, `image`, `desktop`, and `template` settings, and can request `autonomy`, `credentials`, `network.allow`, and `network.egress`, which you [grant](../configuration.md#grants). See the [settings reference](settings.md) for which settings it can hold.

```toml
version = 1
size = { cpu = 4, memory = "8G" }
disk.size = "50G"
idle_timeout = "10m"
# network.allow = ["10.0.5.20:5432"]
```

### desktop

`desktop = true` installs XFCE, Selkies and CUA's driver in the template, at the versions of the image's distribution for XFCE and at pinned versions, checked by SHA-256, for the other two. It needs `apt-get` in the image. Init runs them as `dev` beside your `services`, restarts them if they exit, and logs to `/var/log/hutch/desktop-<name>.log`; publishing waits for them too. Every process in the box gets `DISPLAY=:1`, `DBUS_SESSION_BUS_ADDRESS` and `AGENT_BROWSER_HEADED=true`. Your services start beside the desktop, not after it: one that draws on it should wait until `xset q` succeeds. See [a desktop](../templates.md#a-desktop), and [adding one to a running box](../boxes.md#add-a-desktop).

## fingerprint.sh

Used only by `hutch doctor --twice`, which builds the recipe twice from scratch and compares: installed packages, the versions of `go`, `node`, `npm`, `python3`, `rustc`, and `cargo`, and the project's files that Git doesn't ignore. `fingerprint.sh`'s output is compared too, so print anything else that should be the same in every build, like a hash of generated files Git ignores. It runs with `bash -eo pipefail`, and its output is limited to 2 MB.
