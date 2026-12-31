---
title: "Backups and recovery"
description: "What is backed up and when, and how to bring boxes back on a new machine."
---

Without a backup bucket, a machine's boxes exist only on that machine: lose it, and they're gone. With one, Hutch keeps encrypted copies of every box and of the lead's own state, and can bring them back on a new machine. This page covers setting up a bucket, what's in it, and what to do when a machine is lost.

Stopping or crashing Hutch loses nothing. A power cut or a kernel crash of the lead's machine keeps its logins, secrets and settings, but can lose its other changes from up to about the last 30 seconds, for example an environment you had just made.

A running box starts again with its files as they were, and its agents' conversations among them. Its programs end: open an agent's terminal to resume its conversation. A cut takes what programs wrote in about the last 10 seconds, or longer on a slow disk that is still writing, but not what they asked the disk to keep, as databases do, and Git does in a box. The same goes for a box whose VM dies on its own, which loses less.

A sleeping box stays as it was. One that fell asleep in the last seconds may lose its running programs, but not its files. A box goes back to its last checkpoint only when its disk can't be repaired after the cut.

## Add a bucket

Setup offers one; to add it later:

```sh
hutch machine bucket
```

Or use **Set up backups** on the **Backups** tab of the console's [Machines page](console.md#backups). A browser can't save the bucket's details for a restore, so afterwards run `hutch machine bucket` once on your computer.

You need an empty S3-compatible bucket and a key that can read, write, list, and delete in it. Leave the endpoint blank for AWS S3, or give `https://host[:port]` for another provider, like Cloudflare R2, MinIO, or RustFS. The bucket must support conditional writes (`If-None-Match`), which keep two machines from overwriting each other's backups, and conditional deletes (`If-Match`), which garbage collection needs. AWS S3 and RustFS support both; Garage (2.1) supports neither.

### What setup checks

Before it saves anything, setup tries each thing Hutch does on a test object under `probe/`: list, write, a second write that must be refused, read, a delete with the wrong `If-Match` that must be refused, and a delete with the right one. If one fails, the message names the missing permission or feature.

The bucket must be empty, apart from `probe/`, because garbage collection deletes what this machine doesn't use. On a bucket with Object Lock, deleted records of earlier backups under `heads/` count too.

Setup then writes the machine's keys and a first backup of its state. Only after that does the machine start using the bucket. If setup stops before then, the machine has no bucket: run it again with the same passphrase, and it carries on.

Several machines need a bucket: workers write their boxes' backups to it.

### The recovery passphrase

The form also asks for a recovery passphrase. Everything in the bucket is encrypted under keys derived from the machine's master key, and the passphrase is what unlocks that key from the bucket on a new machine. Without the passphrase, the bucket can't be read by anyone, including you.

Save it somewhere you can reach without the machine and without this computer, like a password manager.

Hutch also saves the bucket's details on this computer, sealed with the passphrase, in `~/.config/hutch/recovery.json`, so a restore asks only for the passphrase. On another computer, a restore asks for the bucket's details too. To save them on a computer that doesn't have them, run `hutch machine bucket` there.

A restore tries the details on the bucket before it installs or changes anything. The saved copy can be old, for example after you replaced the access key from another computer. Then the restore says what failed: the saved file didn't open, the bucket refused the key, the passphrase didn't open the bucket, or the bucket couldn't be reached. It then asks for the bucket's current details, filled in with what it knows except the secrets, and saves what works.

To change the passphrase, or to make sure the one you stored is right:

```sh
hutch machine bucket --passphrase
hutch machine bucket --check-passphrase
```

Changing it doesn't ask for the old one. The machine locks its key in the bucket with the new one, and nothing else is encrypted again. On this computer, give the old passphrase when asked and the saved details are locked with the new one; otherwise run `hutch machine bucket` to save them again. Three things still know the old one:

- Details saved on other computers open with it: run `hutch machine bucket` there.
- If the old one leaked, replace the access key too, with `hutch machine bucket --key`: that stops whoever has it from reading the bucket.
- With versioning on, older versions of `server/master` keep the key locked with it.

The console's **Backups** tab has **Change passphrase**, **Check passphrase** and **Replace key**. The same is on `/v1`: see [Key Endpoints](api-and-mcp.md#key-endpoints).

## Change or disconnect the bucket

```sh
hutch machine bucket --change
hutch machine bucket --disconnect
```

The console's **Backups** tab does both too: see [Backups in the console](console.md#backups).

`--change` asks for the new bucket's details and a passphrase for it, which can be a new one. The new bucket must be empty, as when you add one. `--disconnect` asks for the old bucket's name, and leaves the machine without backups. Either way `hutchd` restarts, and running boxes keep running. Nothing is deleted from the old bucket, and Hutch never reads it again.

Both are refused, with a list of what is in the way and what to do about each, while:

- a machine is offline;
- an operation, a move, a clean-up of the bucket or a handover runs, or something else isn't finished;
- a box, snapshot or template version is only in the bucket because its machine was lost. Use it once to bring it back, or delete it. Deleting works also when the bucket no longer answers.

Disconnecting also needs a single machine and no unused join token.

After a change, every box is uploaded again. Until then, `hutch machine bucket --status` and `hutch doctor` say how many are left: keep the old bucket until they say nothing. History isn't copied, so the new bucket only has backups made from the change on. It can end up bigger than the old one: boxes that shared a default template's data there upload it under their own keys.

The details saved on this computer are replaced with the new bucket's after `--change`. Run `hutch machine bucket` on your other computers. After `--disconnect` they are left, and still open the old bucket. A restore from a bucket you left says when it was left, and asks before it goes on.

## What's backed up, and when

| What | When | Kept |
| --- | --- | --- |
| Awake, active boxes | Every `checkpoint.interval` (15 minutes), and first after `checkpoint.first_after` (2 minutes) active | `retention.box_checkpoints` (3) per box |
| A box going to sleep | As it sleeps | As above |
| The lead's state: environments, boxes, logins, settings | Every `backup.interval` (1 minute), when it changed | `retention.backups` (30 days), thinning to one per hour, then one per day |
| Template versions | When they're made | As long as the version |
| [Snapshots](boxes.md#snapshots) | When they're saved | Until you delete the snapshot |

A box's backups are sealed with its environment's key; a box outside an environment has a key of its own. Backups are split into chunks, so unchanged data is uploaded once. Boxes outside an environment start from their machine's default template, the base image with the agents installed: the bucket holds that once per build, under a key of its own, and each box stores only what it changed since, under the box's key. The template's data stays for as long as any box or its backups use it, also after the template is rebuilt. The most work that losing a machine can lose is the time since a box's last checkpoint.

## Knowing backups work

`hutch machine bucket --status`, `hutch doctor` and the console's **Backups** tab say how many boxes, snapshots and template versions have their newest saved state in the bucket. After you add a bucket, the count goes up as they upload. A running box always has newer work than its last checkpoint, and one that was never saved yet isn't counted as backed up.

When the bucket has taken no write for `backup.warn_after` (5 minutes), for example because its key expired, you're told once, and once more when it takes one again. That goes to [`notify.command`](configuration.md#notifications) and to the [devices subscribed in the console](console.md#notifications-on-your-phone), even when no box is in use. The lead writes to the bucket every 30 seconds to check. `hutch doctor` also warns when the lead's changes have waited that long to be backed up.

Some keys can't read a bucket's versioning and Object Lock settings, such as Cloudflare R2's keys for objects only. The status and `hutch doctor` then warn that the key can't see whether the bucket keeps old versions. Backups work all the same.

### Garbage collection

Every `gc.interval` (24 hours), the machine deletes old backups and the chunks nothing uses any more. Chunks younger than `gc.grace` (24 hours) are never deleted, so a sweep can't race an upload. A cleanup that falls due also runs a few minutes after `hutchd` starts, and one already overdue by more than that runs as it starts, so a machine that restarts often still gets one, and `hutch doctor` warns after three intervals without a finished one. To run it now:

```sh
hutch machine gc
```

It says how far it's got and shows in `hutch operations`. Ctrl-C stops following it, not the cleanup; `hutch operations cancel <id>` stops it, and says how much it had deleted.

Only the lead holds the bucket's key. Other machines read and write through URLs the lead signs for them, one object at a time, and only for the boxes they run: they can add chunks and their boxes' backups, and send a box's newest backup again after an interrupted upload, but never change an older one or a template version, or delete anything. Machines that ran an older Hutch kept the key on disk; upgrading removes it, but a copy taken before then still works until you replace the key. Create a new key at your provider, give it to the machine with `hutch machine bucket --key`, then revoke the old one. Do the same whenever a key may have leaked. The lead itself can still delete everything, so turn on your provider's object versioning or retention if you need to recover from a compromised lead.

A restore never goes back to an older backup of a box when newer ones are missing from the bucket: the lead records each box's newest backup, and refuses. On a bucket created with Object Lock, the lead also writes a small locked head for each backup, kept for `retention.box_heads` (30 days), which nobody can delete, so the check holds even after the lead itself is restored from an older backup. Garbage collection removes heads no restore needs once their lock ends.

## A lost machine

For a single machine that's gone, set up a new one from the bucket:

```sh
hutch machine restore <new-ssh-host>
```

The new machine must be fresh. Restore asks for the passphrase, installs Hutch, restores the lead's newest backup, and makes the new machine yours. Boxes come back from their newest backups the first time you use each one, so the restore itself is quick. Work since a box's last checkpoint is lost, and so are changes since the last state backup, at most `backup.interval`.

If you put a machine's disk back to an earlier state, its boxes can reuse backup numbers the bucket already has, and `hutch doctor` warns about the boxes whose new work isn't being backed up. Run `hutch fork <box>` for each: the copy has its own backup numbers, so once it's backed up you can remove the original.

## A lost worker

When a worker stays unreachable for `machines.lost_notify_after` (5 minutes), you're notified. Hutch never moves its boxes on its own, since an unreachable machine might still be running them. When you know it's gone:

```sh
hutch machine rm --lost <machine>
```

This first fences the machine over SSH, restarting its `hutchd` with every box asleep, so it can't keep running its copies. Then its boxes come back on the other machines from their newest backups.

If the machine can't be reached over SSH, add `--down`, but only if you know it's off or cut off from the bucket and the other machines: otherwise two copies of each of its boxes would keep working. Every machine writes a heartbeat to the bucket, and `--down` is refused while the machine's heartbeat is recent.

A lost machine that comes back and is added again keeps its old copies asleep as `<box>-returned`, for you to look through or remove. Boxes, snapshots and template versions you deleted meanwhile are removed from it, and so is its copy of a snapshot that came back elsewhere, since a snapshot never changes.

## A lost lead

With several machines, the boxes on workers keep running when the lead is unreachable. Pointed at a worker, with `HUTCH_MACHINE=<worker>`, the CLI can list, attach to, exec in, forward ports of, sleep, and wake that worker's boxes. Anything else waits for a lead.

If the lead is gone, promote a worker from the backup:

```sh
hutch machine lead <worker-ssh-host> --from-backup
```

This asks for the passphrase, fences the old lead over SSH (or, with `--down`, takes your word that it's off), restores the lead's newest backup on the worker, and makes it the lead. Changes since the last state backup, at most `backup.interval`, are lost; boxes made or moved in that window are recovered from the workers' reports, or from the bucket if the machine they moved to is lost. A template version published in it comes back as a sleeping box, for you to remove: publish again to have it as a version again. The old lead's boxes come back elsewhere when used.

Leads are numbered by term in a signed record in the bucket. An old lead that comes back and finds a newer term stops leading, and keeps its old state aside. Once you've checked the new lead, delete that state with `hutch machine forget-stale <ssh-host>`, and add the machine back as a worker with `hutch machine add`.

## Check your backups

```sh
hutch doctor
```

Doctor checks the bucket from each machine, that it supports conditional writes, and when the last state backup was. Garbage collection checks conditional deletes itself, before each sweep. A real test is the only proof: restore onto a spare machine with `hutch machine restore`, wake a box, and check its files, then remove the spare machine. Do that before you depend on it.
