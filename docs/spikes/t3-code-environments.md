---
title: "Spike: a box as a T3 Code environment (HUTCH-12)"
description: "Notes from a spike."
---

Question: can Hutch link a box to T3 Code as an environment without the user confirming each link, hand a thread to it and back, and survive the client disconnecting and the box sleeping?

> **Since this spike:** HUTCH-13 was cancelled on 2026-12-11. Hutch doesn't link boxes to T3 Code automatically or drive T3's handoff. T3 Code reaches boxes through Hutch's MCP server and SSH environments added by hand: see [T3 Code](../integrations.md#t3-code).

**Result: go for HUTCH-13, with the hand-back route still to design.** Linking can be automated: T3's server-to-server link takes a pairing code, and Hutch can mint that code inside the box. Thread moves both ways kept the conversation and uncommitted work. A linked box sleeps on its idle timeout and wakes on T3's next request.

Tested 2026-12-10 with T3 Code `v0.1.16-nightly.20261209.5980` (desktop app and the release archive in the box), against homelab's hutchd `v0.2.6-0.20261210124513-b07fde1b2ca6`, with a 2-minute box idle timeout.

## Setup

- **Box side:** a `base` box running T3's release archive (installed with `https://t3.codes/install.sh`, `T3CODE_VERSION` pinned), started over `ssh <box>.hutch` as `t3 serve --host 127.0.0.1 --port 3773`, with `linkedEnvironmentsEnabled` on. Nothing T3 ran on the homelab host.
- **Laptop side:** a separate T3 server on the laptop (`t3 serve --base-dir <scratch>`) stood in for the user's desktop app, so the user's own T3 state wasn't touched.
- **Transport:** `hutch forward <box> 3773:3791` put the box's T3 on the laptop's `127.0.0.1:3791`.

## Results

| # | Check | Result | Notes |
|---|---|---|---|
| 1 | Link a box as a T3 environment through Hutch, with no prompt per link | **Pass** | `ssh <box>.hutch t3 auth pairing create --json` mints a one-time code in the box; `t3 environment link http://127.0.0.1:3791 --pairing-code <code> --access full-access` on the laptop links it. No prompt or card on either side. |
| 2 | Hand a thread to the box and back | **Pass** | The thread menu's **Continue on another machine** moved a thread with one Claude turn and an uncommitted file to the box, and moved it back. Both the conversation and `SPIKE.txt` arrived each way. The box had to have a project with the same remote first; `t3 project add` there did it. The box's arrival turn failed because the box's Claude login had expired; that's unrelated to the move. |
| 3 | Close the laptop (drop the connection) and reopen | **Pass** | With the forward stopped, `t3 environment list` showed the box `unreachable`; restarting the forward on the same port made it `reachable` again, with no new link. |
| 4 | Sleep and wake the box while linked | **Pass** | With the forward up and the laptop's T3 running, the box slept on its idle timeout: the laptop's T3 holds no connection to a linked environment between requests. After `hutch sleep`, the laptop's next `t3 environment list` woke the box through the forward and answered `reachable` in 1.6 s. The T3 server in the box survived the warm sleep. |

## What constrains HUTCH-13

- **Two kinds of "environment".** `t3 environment link` is a server-to-server link: the laptop's agents can delegate to the box and threads can move to it, and the app shows the box's threads read-only. Adding the box as a *client* environment, where the user works in its threads directly, can't be done silently: a `t3code://pair` link always asks "Add the backend at …?", and **Settings → Environments → Add environment → SSH** is manual. The docs say **Connect to interact** on a linked thread is one click when the link has full access; not tried here.
- **The link URL is a loopback port.** T3 stores `http://127.0.0.1:<port>`, so Hutch needs a stable local port for each box and a forward that's up whenever the user's T3 runs. HUTCH-13 should allocate the port at link time and keep the forward running, for example from a long-lived `hutch` process, not a foreground `hutch forward`.
- **Moving a thread back needs the box to reach the laptop.** A move is run by the machine that has the thread, so the box needs its own link to the laptop's T3. Here that went over `ssh -R 3792:127.0.0.1:3790 <box>.hutch`, which the box's sshd allows. A full-access link from the box gives the box's agents control of the laptop's T3, which runs next to the user's credentials. A lower access level limits what a moved-back thread can do until the user makes it a normal thread. Ask T3 upstream for a pull-based move, where the laptop fetches a thread from a box it has linked, so boxes never need a route to the laptop.
- **Unlink on rm:** `t3 environment unlink <id>` on the laptop forgets the link, and ends its session in the box if the box answers. Not exercised here.
- **Install:** the box downloads T3's release archive from GitHub, so it belongs in a template layer, pinned to the laptop's T3 version. The desktop's own SSH flow checks for that same version.

## Not verified

- **Connect to interact** from the laptop's app on a linked box's thread.
- A link at an access level below full access.
- `delegate_task` to the box, and a move after a cold boot (a server not in `.hutch/services` is gone after one).
- A move at T3's limits (Git LFS, submodules, over 50 MB).
