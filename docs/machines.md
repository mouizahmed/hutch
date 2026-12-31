---
title: "Several machines"
description: "Add workers, place and move boxes, and handle a lead that is unreachable."
---

See [Sandbox benchmarks and soak](sandbox-benchmarks.md) for create-to-first-exec timings, placement density, and lifecycle leak checks.

One machine leads: it keeps the state, places boxes, backs up, and answers the CLI. Other machines run boxes as its workers. Every machine runs `hutchd`; your computer talks only to the lead, over SSH.

## Add a machine

The lead needs a backup bucket (`hutch machine bucket`), since workers write their boxes' backups to it. To [change the bucket](backups.md#change-or-disconnect-the-bucket), every machine has to be connected; to disconnect it, remove every other machine first. Then, for a machine set up like the first ([prerequisites](quickstart.md#prepare-the-machine)):

```sh
hutch machine add <ssh-host>
hutch machine
```

The new machine dials the lead over mutual TLS on port 7443 (`machine.link_port`), so only the lead needs that port open to the others; a worker needs no inbound port. If the lead's address isn't its SSH host, set `machine.address`.

Machines are named by the SSH host you set them up or add them as, like `hutch-vps2`; for an IP address, by their hostname. `--name` chooses another for an added machine.

### When a worker loses the lead

`hutch machine add` installs the worker, then waits for it to connect. If it can't, it says so: the lead's port 7443 isn't reachable from the worker.

- **Cloud firewalls and security groups:** allow TCP 7443 into the lead from each worker's address. Workers need no inbound rule.
- **The lead's own firewall:** `ufw`, `firewalld`, or `nftables` on the lead must allow it too, like `sudo ufw allow 7443/tcp`.
- **The address:** workers dial the lead's SSH host. If that's an alias or an address the workers can't use, set the one they can before adding them: `hutch config set --on <lead> machine.address <host>`. Setting it later moves where workers dial. Machines in one private network usually want the private address.

`hutch doctor` tries the link port from each worker over SSH, so a blocked port shows as such. A worker's own log is `hutch machine logs <name>`.

## Placing boxes

A new box goes to a machine that fits it, preferring one that already has its template version. `placement.order` chooses between filling the fullest machine (`fill`, the default) and spreading to the emptiest (`spread`).

```sh
hutch new --on <machine>                         # place it there, or queue there
hutch move <box> --to <machine>                  # warm within a machine class, else cold
hutch config set --on <machine> machine.max_boxes 4
hutch config set --on <machine> machine.run_boxes false   # coordinate only
```

A lead that only coordinates needn't meet the box requirements (KVM, kernel 6.1, XFS): set it up with `hutch setup <ssh-host> --no-boxes`, then add machines that run the boxes.

Machine-layer keys set with `--machine` apply to every machine; `--on` overrides one. A box waking on a machine at `machine.max_boxes` moves to another of its class after `placement.move_queued_after`. `hutch ls` shows each box's machine. A move without `--to` is refused when no other machine runs boxes.

A box that is moving can still be used. Until the destination starts restoring it, `wake`, `sleep`, `rm` (and a `--ttl` running out) cancel the move, and the box stays where it was; anything that wakes it, like a shell, does the same. After that they wait for the move to finish. A resize, a copy and a drain wait for it, and a second move is refused.

When a machine connects, or an environment is built, published, or removed, Hutch reclaims storage from images it built for environments that no longer need them.

## Memory

On a Firecracker machine, by default, every awake box reserves its full size, so a machine runs only as many boxes as fit in its memory, less `machine.memory_margin` for the machine itself. Boxes that don't fit queue until one sleeps. A gVisor box takes memory only as it uses it, so a gVisor machine admits boxes by their use, counting a starting box as `machine.sandbox_start` (1 GB) until its use shows, and always handles memory pressure as below.

On a Firecracker machine, with `machine.overcommit` above 1, boxes are placed by their measured peak use instead, so more fit: `1.5` lets a machine run boxes whose sizes add up to one and a half times its memory. In return, under memory pressure the machine sleeps idle boxes, moves working ones to another machine, and as a last resort sleeps the least recently active working box and notifies you. `machine.memory_high`, `machine.memory_critical`, and `machine.peak_window` tune when; see the [settings reference](reference/settings.md).

## Logins on workers

The keys proxy's CA key, the identity signing key, and the master key stay on the lead. A worker gets only the logins granted to the boxes it runs, held in memory, and certificates and identity tokens the lead signs. Token refreshes go through the lead, one at a time per login. The bucket's key stays on the lead too: a worker reads and writes the bucket through URLs the lead signs for the boxes it runs, and can't replace or delete anything ([backups](backups.md)).

After a handover, the old lead keeps its own copies of the master key and the bucket's key, in its `state/stale-lead-N` folder, until you remove them with `hutch machine forget-stale <ssh-host>`; see [changing the lead](#changing-the-lead).

## Use the machine from another computer

Your setup lives on the machine, so a second computer only needs to be let in:

```sh
hutch machine join <ssh-host>          # on the new computer
```

If the new computer can't SSH in yet, `join` prints its public key. On a computer that already works, let that key in, which also prints the command to run on the new one:

```sh
hutch machine add-computer "<public key>"
```

Your user config [syncs between the two](configuration.md#your-config-on-several-computers).

## When the lead is unreachable

Boxes keep running. Pointed at a worker (`HUTCH_MACHINE=<worker>`), the CLI can list, attach to, exec in, forward ports of, sleep, and wake that worker's boxes until the lead is back. Anything else waits for the lead.

## Removing and losing machines

```sh
hutch machine rm <machine>          # moves its boxes to the others, then removes it
hutch machine rm --lost <machine>   # it's gone: its boxes come back elsewhere from the bucket
```

The first moves every box off the machine, warm where it can, then removes it; it's refused from then on. Go on working meanwhile: boxes copied or created there until the last one has moved are moved too. The second is for a machine that's gone, and is covered in [backups and recovery](backups.md#a-lost-worker). In short: `--lost` first fences the machine over SSH, so it stops running its copies. When it can't be reached, add `--down` only if you know it's off or cut off from the bucket and the other machines: otherwise two copies of its boxes keep working. Every machine writes a heartbeat to the bucket each `machines.lead_check`, and `--down` is refused while a machine's is recent. Boxes come back from their newest backup (`checkpoint.interval`); work since then is lost. Hutch never restores them on its own; it notifies you after `machines.lost_notify_after`. A lost machine added back keeps its stale copies asleep as `<box>-returned`, but for those of boxes you deleted meanwhile, which are removed.

## Drain a machine

```sh
hutch machine drain <machine>      # no new boxes are placed on it; its boxes stay
hutch machine undrain <machine>    # takes boxes again
```

Use it before maintenance. A draining machine is marked in `hutch machine`, and a box asked for on it by name is refused. Move its boxes off with `hutch move`.

## Reset a machine

```sh
hutch machine reset <ssh-host> --yes
```

This permanently deletes every local box and backup, environment, login, setting, and the machine's identity. Copy work you want to keep elsewhere first. Installed runtimes, images, build cache, the storage mount, and the bucket are kept.

Remove a worker with `hutch machine rm` first. A lead with enrolled workers refuses a reset: hand over the lead or remove its workers first. Reset requires the SSH host and `--yes` explicitly, stops and disables hutchd, and leaves it stopped. Run `hutch setup <ssh-host>` to start fresh. This also works when the daemon cannot start.

## Changing the lead

```sh
hutch machine lead <machine>                      # planned: nothing is lost
hutch machine lead <ssh-host> --from-backup       # the lead is dead
```

A planned handover pauses changes for seconds, waits for login refreshes in flight, and hands the database and master key to the other machine; the old lead becomes its worker. Promoting from the backup is a disaster procedure; see [backups and recovery](backups.md#a-lost-lead). It asks for the recovery passphrase, fences the old lead (or needs `--down`), and loses up to `backup.interval` of changes; boxes made or moved in that window are recovered from the workers' reports. Leads are numbered by term in a lead record signed in the bucket; a lead that finds a higher term stops leading and keeps its old state aside until `hutch machine forget-stale <ssh-host>`. Add it back with `hutch machine add`.

Either way, the old lead keeps its state in `/var/lib/hutch/state/stale-lead-N`: its database, its master key and the bucket's key. Those copies still open the bucket and the logins until you delete them. Once the new lead is working, run `hutch machine forget-stale <old-lead-ssh-host>` to delete that folder.

The console's Machines page has **Make lead** in each connected worker's ⋯ menu for the planned handover, for admins; the API is `POST /v1/workers/{id}/lead`. Promoting from a backup stays in the CLI: the console is served by the lead, so it can't reach a dead one. After a handover the console reconnects to the new lead by itself when you reach it over the lead's tailnet node (`hutch machine tailnet up`), which moves to the new lead under the same name and addresses. Otherwise it opens the new lead's own `api.listen`, where you sign in again, since the browser's session belongs to the old address. Over an SSH tunnel, run `hutch web` again.

The other machines dial the new lead at its own `machine.address` (`--on <machine>`), else its SSH host (from the console or the API: its SSH host when that resolves on the lead, else the address its link connection comes from); a handover to an address only that machine can reach, like `localhost`, is refused before anything changes. Settings naming one machine's address, `api.listen` and `api.preview_listen`, belong in each machine's own config for the same reason: a lead without its address listens on `127.0.0.1` instead, and `hutch doctor` says so.

## Machine logs

```sh
hutch machine logs <machine>        # the last 200 lines of that machine's hutchd log
hutch machine logs <machine> -f     # and new lines as they come
```

The machine itself reads its `hutchd` unit's journal and nothing else, and sends it to the lead over its existing connection; the lead's own log works the same. Values that look like credentials (tokens, keys, passwords, auth headers) are replaced with `[redacted]`, as a best effort on patterns, not a guarantee. The console's Machines page has a Logs panel on each connected machine, and the API serves `GET /v1/workers/{id}/logs` (`lines`, `since`, `follow=true` for server-sent events). All three need an admin token, and MCP doesn't offer it. A machine whose hutchd is older than this feature can't answer: upgrade it first.

## Upgrades and checks

```sh
hutch machine upgrade    # the lead, then every worker
hutch doctor             # each machine's checks, its link, and its view of the bucket
```

Install the new CLI first: an upgrade installs the CLI's own version on every machine. Running boxes are checkpointed and keep running, and each worker reconnects within seconds. Workers already on the new version are skipped, and one that can't be reached over SSH is named. When a version changes the bucket's format, which older versions can't read, the upgrade asks once before the lead is upgraded. Before it restarts a machine it waits for the operations running (moves, resizes, template builds), naming each; Ctrl-C stops waiting and restarts nothing. A `hutchd` that is stopped some other way waits up to 5 minutes for running operations, refusing new ones meanwhile, then cancels what is left.

`hutch machine upgrade` lists any running exec commands by box before asking to restart the lead, including detached commands. With `--yes` it prints the list and proceeds. A lead restart drops the exec connections, and the guest ends those commands a minute later. Terminals and agents keep running.
