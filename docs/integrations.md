---
title: "Use Hutch from your tools"
sidebarTitle: "Claude Code, Codex, T3, editors"
description: "Set up Claude Code, Codex, T3 Code and editors to work with boxes."
---

Hutch isn't somewhere you write code. It runs the tools you already use on boxes. Agents drive boxes through Hutch's MCP server, and editors and T3 Code open a box over SSH. This page explains how to set up Claude Code, Codex, T3 Code and remote editors, what each one can do, and where each stops. Every setup needs the `hutch` CLI connected to your machine first ([install](install.md)). Keep the CLI on the same version as `hutchd`: `hutch doctor` warns when they differ, and an older CLI offers older tools.

## Claude Code

```sh
claude mcp add --scope user hutch -- hutch mcp
```

Every Claude Code session now has Hutch's tools. A session can start boxes with an agent in them (`hutch_create_box`), wait for one to finish (`hutch_wait`), read its diff, run commands, fork it, and sleep or remove it. `hutch mcp` reaches your machine over the CLI's own connection, so it needs no token. The [MCP reference](api-and-mcp.md#3-mcp-server-hutch-mcp) lists every tool.

Two tools work on the checkout Claude Code is running in:

- `hutch_move_to_box` does what [`hutch cloud`](handoff.md#send-your-work-to-a-box) does. It moves the checkout's branch, uncommitted work and newest agent conversation into a new box, and the conversation carries on there.
- `hutch_bring_back` does what [`hutch local`](handoff.md#bring-work-back-from-a-box) does. It brings a box's branch and conversations back into the checkout.

Only `hutch mcp` over stdio has these two tools. `hutch mcp --url` and `hutchd`'s `/mcp` endpoint don't, because they can't see your checkout.

**Limits:** the agent in a box runs in a Hutch terminal, not in your Claude Code session. Watch it with `hutch attach <box>`, the [web console](console.md) or `ssh <box>.hutch`, or bring its work back with `hutch_bring_back`.

This setup is separate from `hutch user sync`, which copies *your* MCP servers into boxes so agents there can use them ([MCP servers](agents.md#mcp-servers)). Boxes don't get Hutch's own MCP server.

## Codex

```sh
codex mcp add hutch -- hutch mcp
```

Codex gets the same tools as Claude Code, including `hutch_move_to_box` and `hutch_bring_back`. Codex asks before each tool call. `codex exec` can't ask, so it rejects Hutch's tools until you approve them in `~/.codex/config.toml`:

```toml
[mcp_servers.hutch]
command = "hutch"
args = ["mcp"]
default_tools_approval_mode = "approve"
```

**Limits:** the same as for Claude Code.

## T3 Code

T3 Code reaches Hutch in two ways. Its agents drive boxes through MCP, and a box opens in T3 as an SSH environment.

"Environment" means two things here. A [Hutch environment](templates.md) is the reusable definition boxes are made from: repositories, recipe, secrets and settings. A T3 Code SSH environment is one running box, `<box>.hutch`, added to T3. Adding a box to T3 doesn't create or change a Hutch environment.

### Give T3's agents Hutch's tools

1. In T3 Code, turn on **Settings → Labs → MCP gateway**. Until it's on, there's no MCP servers page.
2. Go to **Settings → Agents → Tools → MCP servers** and click **Add server**. Name it `hutch`, choose **Command**, enter `hutch` as the command and `mcp` as the argument, then click **Add server**.

Every T3 agent can now use Hutch's tools, as in [Claude Code](#claude-code). T3 runs the `hutch` it finds on your login shell's `PATH`. If you have more than one, enter the full path as the command.

### Open a box as an SSH environment

1. Run `hutch ssh-config` once, so every box answers as `<box>.hutch` ([SSH](networking.md#ssh)).
2. In T3 Code's desktop app, go to **Settings → Connections → Environments**, click **Add environment**, then **SSH**.
3. Enter `<box>.hutch` as the SSH host. Leave the username and port empty, since the SSH config supplies them. Click **Add environment**.

T3 connects through Hutch, installs its own server in the box under `~/.t3` the first time (about 25 seconds), starts it, and reaches it over an SSH tunnel. It starts that server each time it connects, since it isn't one of the box's `services`. While T3 is connected, its tunnel keeps the box awake, as any open SSH connection does. Threads you start in that environment run in the box, on its files.

SSH environments exist only in T3's desktop app, not in its web or mobile app. On Linux, the desktop app saves SSH environments in the system's Secret Service (gnome-keyring, or KWallet with a wallet). Without one it reports "Desktop secure storage is unavailable".

Agents T3 starts in the box have the machine's logins, as agents in a Hutch terminal do. Every SSH session in a box, login or `ssh <box>.hutch <command>`, gets the keys proxy's environment (`HTTPS_PROXY`, `NODE_EXTRA_CA_CERTS` and the rest) from `/etc/hutch/env`, so `claude` and `codex` send the box's placeholders through the proxy, which swaps in the real values. A change to the machine's logins reaches new SSH sessions, not ones already open.

**Limits:**

- **One box at a time, by hand.** Hutch doesn't link boxes to T3 when it creates them. Add each box you want to open, and remove it in T3 after `hutch rm`.
- **Moving a thread to or from a box** works through `hutch_move_to_box` and `hutch_bring_back`, which move the code and the agent's conversation into a Hutch terminal. T3's own **Continue on another machine** isn't wired to Hutch.
- **Agents started in a Hutch terminal aren't T3 threads.** That includes agents started by `hutch_create_box` or `hutch new`. Opening their box in T3 shows its files and diff, but their conversation stays in the box's terminal. Follow it with `hutch attach <box>` or the console.

## Remote editors

Run `hutch ssh-config`, then connect to `<box>.hutch` and open `/workspace` in VS Code or Cursor (Remote-SSH) or in Zed (remote projects). The editor's server runs in the box, and an open editor keeps the box awake. About one idle timeout after you close it, the box sleeps. [Editors](networking.md#editors) lists the versions this was checked against and what the first connection downloads.

**Limits:** JetBrains Gateway isn't supported. Each editor downloads its own server into each box the first time it connects (about 570 MB for VS Code).

The editor's terminals and tasks, and any agent started from them, get the machine's logins the same way as in [T3 Code](#open-a-box-as-an-ssh-environment): SSH sessions read the keys proxy's environment from `/etc/hutch/env`. A box whose `hutch-guest` predates this gets it as [a guest fix](install.md#upgrading) does.
