---
title: "Review and deliver work"
sidebarTitle: "Review and deliver"
description: "Review an agent's changes, then push them, open a pull request or check them out."
---

An agent's work stays in its box until you decide where it goes: a pull request, a push, or your own checkout. This page covers the box's branch, reviewing changes, and getting them out.

## The box's branch

Every box of an environment works on its own branch, `hutch/<box>`, checked out at `/workspace`. It starts from the environment's **base**: the repository's default branch, or `base` in `hutch.toml`. Agents commit as they go, with the name and email of the environment's [GitHub account](agents.md#github-accounts), or without one, yours from `hutch user sync` (an [isolated environment](templates.md#isolated-environments) gets neither).

With [several repositories](templates.md#repositories), each is on `hutch/<box>` at its own path. The console's Git view and the [Git API](api-and-mcp.md#environments) pick one by that path, and `hutch pr <box> --repo <path>` opens that repository's pull request.

Nothing leaves the box on its own. Pushing, fetching, and opening pull requests are each something you do; looking at the work never contacts a remote.

## Review

```sh
hutch diff <box>          # everything since the base, committed or not, and untracked files
hutch diff <box> --stat   # a summary per file
```

The web console's Git tab goes further: each file's lines, the commits not yet pushed, every file's diff, and the task diff against the base. From there you can stage or unstage whole files or single hunks, and commit what's staged. See [the web console](console.md).

To look around the box yourself:

```sh
hutch exec <box> -- git log --oneline origin/main..HEAD
hutch shell <box>
```

## Open a pull request

```sh
hutch pr <box>
hutch pr <box> -- --draft --title "Fix the flaky login test"
```

This pushes the box's branch to `origin` and runs `gh pr create` inside the box, against the base, with the commits' messages as the description. Arguments after `--` go to `gh pr create`. It needs the environment's [GitHub account](agents.md#github-accounts).

It's refused, with the reason, if the box has uncommitted changes (commit them, or ask the agent to), if its `HEAD` is detached, or if it's on the base branch itself. Uncommitted work would otherwise be left out without a word.

## Push without a pull request

The web console's Git tab can fetch, pull, and push the box's branch. From the command line:

```sh
hutch exec <box> -- git push -u origin HEAD
```

## Carry on locally

To bring the branch, and the agents' conversations, into your own checkout:

```sh
hutch local <box>
```

See [move between local and cloud](handoff.md).

## Before removing a box

`hutch rm` deletes the box and everything only in it: unpushed commits and uncommitted changes. The sidebar shows a box's unpushed lines, like `+17 −1`, and the Git view lists its unpushed commits; push them, or bring them home with `hutch local`, first.
