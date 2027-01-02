---
title: "What a new box gets"
description: "What a box starts with for each way of making it, and the rules that always hold."
---

There are five ways to make a box, and what it starts with depends on which you use. The CLI, the console, `/v1` and MCP all make it the same way.

| | From the template | Fork, or `--from` a box | From a snapshot | `--work-from` | From an image |
| --- | --- | --- | --- | --- | --- |
| Disk | The template version in use | The box's, as it is now | As saved | The template version in use | The image |
| Memory | Yes, if compatible | Yes, if compatible | Yes, if compatible | Yes, if compatible | The default image's, else none |
| Code | The latest base branch | The box's, uncommitted work too | As saved, uncommitted work too | The box's Git work | None |
| Branch | `hutch/<box>` | `hutch/<box>`, or `--branch` | `hutch/<box>`, or `--branch` | The one the other box is on | None |
| Secret files | The current ones | The box's | The current ones | The current ones | None |
| `on-create.sh` | Runs | Doesn't run | Doesn't run | Runs | None |
| Network, inbound lock, allowed addresses | The environment's, else your settings' | The stricter of the box's and what the environment allows now | The stricter of the box's when saved and what the environment allows now | The stricter of the box's and a new box of the environment's | Your settings' |
| Size and idle settings | The template's size, the environment's idle settings | The box's | As saved | The template's size, the environment's idle settings | Your settings' |
| Logins | The environment's profile | The box's | The box's when saved | No more than the other box has | Your default profile |
| GitHub account | The environment's | The box's | The box's when saved, or the environment's now | The environment's | The main one, unless you choose another or none |
| Lifetime (`--ttl`) | Only if you ask | Only if you ask: never the box's | Only if you ask | Only if you ask: never the box's | Only if you ask |

- **Memory.** A box that starts with memory has its programs already running. That takes a machine of the same [machine class](concepts.md#sleep-and-wake) and the same size; else the box boots from its disk.
- **Boxes outside an environment** have no branch, secret files or `on-create.sh`, however they are made.
- **The default image** (`--image base`, or no image and no environment) is a saved template with the agents installed. It has that template's size unless you set `size.cpu` or `size.memory`. Another image boots cold at your size settings.
- **Stricter** means `deny` before `allowlist` before `open`. Two allow lists give the domains both allow.

## Rules that always hold

- **A copy gets no more than its source.** Its network, logins and isolation come from the source. You can ask for less; asking for a looser network takes an `admin` token.
- **Hutch does what you asked, or fails and says why.** It doesn't ignore a field or fall back to something else. A box that is made without part of its setup, such as a failed `on-create.sh`, [says so](boxes.md#setup-problems).
- **A failed create leaves nothing behind.** One exception: a box whose VM didn't boot stays, `failed`, so you can read its console.
- **What Hutch reports is what is in force.** A network policy it shows is the one applied to the box.
- **Two operations on one box** end as if one ran after the other, or one is [refused with the reason](boxes.md#two-things-at-once).
- **A restart or a crash** leaves no half-made boxes or versions.
- **A template version can't be copied.** Make boxes of it by naming its environment, after putting it [in use](templates.md#go-back-to-an-earlier-version).
