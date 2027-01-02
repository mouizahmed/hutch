---
title: "First box"
description: "Set up one machine, build your environment, and start an agent."
---

This guide goes from an empty Linux machine to an agent working in a box on your project. You'll need the `hutch` CLI on your computer ([install](install.md)) and a Git repository with an `origin` remote.

Commands run on your computer unless they say otherwise.

## Prepare the machine

Use an x86_64 Linux machine with systemd and kernel 6.1 or newer; an Ubuntu VPS with 8 GB of memory is a good start. See [requirements](install.md#the-machine) for the details, including Firecracker and gVisor.

Make `ssh <ssh-host>` work with a key, as a user with passwordless sudo. Check:

```sh
ssh <ssh-host> sudo -n true && echo ready
```

## Set it up

```sh
hutch setup <ssh-host>
```

Setup checks the machine, installs the runtimes and `hutchd`, and downloads the [default image](reference/recipe.md#the-default-image) from GitHub's registry and Chrome for Testing from Google. The whole setup takes one to two minutes on a machine with 2 vCPUs and a fast connection, and downloads about 900 MB. When the image can't be downloaded, the machine builds its own, which takes a few minutes more. `/var/lib/hutch` must be XFS with reflink: setup proposes a blank disk to format, or an image file, and asks before it formats anything. Read that prompt carefully.

It then offers a backup bucket. Without one, losing the machine loses its boxes; with one, save the recovery passphrase somewhere you can reach without the machine. You can add one later with `hutch machine bucket`; see [backups and recovery](backups.md).

Setup ends with `hutch doctor`. Every line should pass, or say how to fix it.

## Sign in

```sh
hutch login anthropic      # or: hutch login openai
hutch login gh
hutch user sync            # review, then apply
```

Each login opens the tool's own sign-in. `gh` lets boxes clone private GitHub repositories and push; run it again to add another [GitHub account](agents.md#github-accounts). Sync copies your agent config, like `CLAUDE.md` and MCP servers, and your Git name and email, into every new box; read its preview before applying. Without that Git identity, a commit in a box fails with `Author identity unknown`. See [agents, logins, and MCPs](agents.md).

Check: `hutch auth status` shows provider credentials and accounts.

## Set up your environment

In your checkout:

```sh
hutch init
```

Init creates an [environment](templates.md) for the repository and starts its template box, where your default agent writes a recipe: a Dockerfile, the services, and scripts that install dependencies and check the project works. Follow it with the `hutch attach` command init prints. When it's done, review the recipe like any code you'd run and save it, then build and publish it, with the environment's name in place of `my-app`:

```sh
hutch env recipe import my-app --template-box
hutch template publish
```

The build shows each step, then `Built and verified …` and `Template v1`. A failing step leaves the template box running so you can look: `hutch template shell`. See [environments and templates](templates.md).

## Start an agent

```sh
hutch new "Run the tests and fix any that fail"
```

The box starts in seconds, as a copy of the template on its own branch, and the agent starts with your prompt. Attach to its terminal to watch it:

```sh
hutch attach <box>   # ctrl+] gives the keys back
```

To watch every box and terminal in the [web console](console.md), and to get [preview links](networking.md#forward-a-port) for a box's ports, first turn on Hutch's HTTP API. It's off by default, and listens only on the machine's loopback:

```sh
hutch config set --machine api.listen 127.0.0.1:7420
ssh <ssh-host> sudo systemctl restart hutchd   # running boxes keep running
```

Then `hutch web` prints a sign-in link, and the SSH command that forwards the console to your computer.

## Review the work

When the agent is done:

```sh
hutch diff <box>
hutch pr <box>       # push its branch and open a pull request
```

Or open the box's Git tab in the web console. To carry on in your own checkout instead, `hutch local <box>` brings its branch and the agent's conversation back. See [review and deliver work](git.md).

Boxes sleep on their own after 10 minutes without activity, and wake when you come back to them. Remove one when its work is pushed:

```sh
hutch rm <box>
```

## Next

- [Boxes and terminals](boxes.md): more terminals, shells, sleep and wake, and resizing.
- [Ports, SSH, and editors](networking.md): reach a box's dev server, or open it in your editor.
- [Several machines](machines.md): add more machines for more boxes.
- [Troubleshooting](troubleshooting.md), when something doesn't work.
