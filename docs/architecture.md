---
title: "Architecture"
description: "How Hutch's parts talk to each other, and where each lives in the code."
---

This page is for contributors: how Hutch's parts talk to each other, and where each lives in the code. For building and testing, see [contributing](https://github.com/mouizahmed/hutch/blob/main/CONTRIBUTING.md); for the user's view of the same pieces, see [how Hutch works](concepts.md).

## The pieces

```text
 computer                  lead machine                         worker machine
┌───────────┐  SSH  ┌──────────────────────────────┐  link  ┌──────────────────────┐
│ hutch     │ ────▶ │ hutchd                       │ ◀───── │ hutchd               │
│    CLI    │       │  server: state, placement,   │  mTLS  │  agent + worker      │
└───────────┘       │    login signing, backups    │  7443  │  keys proxy          │
                    │  agent + worker: its boxes   │        │                      │
                    │  keys proxy                  │        │  ┌────────┐ ┌──────┐ │
                    │  ┌────────┐ ┌────────┐       │        │  │  box   │ │ box  │ │
                    │  │  box   │ │  box   │ ...   │        │  │ guest  │ │guest │ │
                    │  │ guest  │ │ guest  │       │        │  └────────┘ └──────┘ │
                    │  └────────┘ └────────┘       │        └──────────┬───────────┘
                    └──────────────┬───────────────┘                   │
                                   └──────── bucket (S3) ──────────────┘
```

Three binaries:

- **`hutch`** (`cmd/hutch`), on your computer: the CLI. It keeps no state beyond your config and its SSH key.
- **`hutchd`** (`cmd/hutchd`), on every machine, as a systemd service. On the lead it is the **server**, which keeps the state and answers the CLI. On every machine it is also an **agent** and a **worker**, which run that machine's boxes. A lead's server talks to its own agent in memory, and to other machines' agents over the link.
- **`hutch-guest`** (`cmd/hutch-guest`), PID 1 in every box.

## Connections

**Interfaces.** The same lead answers every way of driving Hutch: the CLI over SSH (below), and the HTTP API at `/v1` (`internal/server/httpapi*.go`), which serves the web console (`web/`), MCP over Streamable HTTP at `/mcp` (`internal/mcpserver`), and any script. `hutch mcp` serves MCP over stdio through the CLI's connection. The console uses only `/v1`, the same routes any other client gets. See [HTTP API and MCP](api-and-mcp.md).

**CLI to lead.** The CLI runs `ssh <machine>` and speaks to `hutchd`'s Unix socket at `/run/hutch/api.sock` through it (`internal/client`). Calls are framed JSON over yamux streams (`internal/rpc`, `internal/wire`): each call opens a stream, so a long one, like a template build streaming its output, doesn't block the rest. Access to that socket is administrative access to everything: see the [security model](security.md).

**Lead to workers.** A worker dials the lead on `machine.link_port` with mutual TLS, from a certificate it got by enrolling with a one-time token (`internal/link`, `internal/pki`). The same RPC runs over that link, in both directions.

**Worker to box.** With Firecracker, the worker reaches `hutch-guest` over vsock; with gVisor, over TCP inside the sandbox's network namespace, with a token (`internal/guestproto`). Frames from a guest are untrusted and bounded. A box's worker records the guest protocol (`guestproto.Version`) its guest gives at each start. A fork of an environment's template version whose snapshot holds an older one cold boots with the machine's guest, as every cold start does, so bump `guestproto.Version` when a guest change must reach boxes forked from existing templates.

**Box to the internet.** A box's traffic leaves through its own network namespace. HTTPS goes through the **keys proxy** on the box's machine (`internal/keys`, started by each machine's agent), which swaps login placeholders for real credentials toward each agent's declared hosts and adds box identity headers. Signing certificates and identity tokens, and refreshing logins, happen on the lead, which every proxy asks. Private addresses are blocked except granted `network.allow` targets.

## Running a box

The worker (`internal/worker`) runs each box with the machine's runtime. Both start the same disk, `rootfs.ext4`, so a box's files are the same on either.

**Firecracker** (`vm.go`, `internal/firecracker`). Each box is a Firecracker process started by the jailer, in a chroot with hard links to the box's files, its own cgroup, and an unprivileged user. Hutch's guest kernel boots the disk, and the guest is reached over vsock. Every VM is given a CPU template, Hutch's copies of Firecracker's T2A (AMD) and T2CL (Intel) in `internal/firecracker/templates`, so the CPU a guest sees is the same on every machine of a vendor, and memory snapshots move between them. The snapshot class is the vendor, the template, and the Firecracker version.

**gVisor** (`gvisor.go`). Each box is a `runsc` sandbox whose root is the same disk, loop-mounted on the machine while it runs, and the guest is reached over TCP with a token. Its flags (`runscFlags`) must agree on every call for a box: a checkpoint restores only into the sandbox spec it was taken in, so a change to them bumps `specVersion`, which makes a new snapshot class. The class also names the gVisor version, and a restore checks the CPU features the snapshot recorded (`restoresWarm`).

**Networking** (`net.go`). Each box gets a slot: a network namespace with a tap device, NAT for its outbound traffic, and rules that drop private ranges, link-local addresses including cloud metadata, other slots, and the machine itself, except granted `network.allow` targets. Every box sees the same guest addresses, so a restored snapshot's ARP cache stays valid. gVisor's network stack takes over every interface in its namespace, so a gVisor box sits in a second namespace behind its slot's.

**Disks and memory** (`store.go`, `mem.go`, `memory.go`). A fork reflinks the source's disk and shares its memory file copy-on-write, so many boxes start from one template cheaply. A Firecracker snapshot is a diff, applied into a reflink of the box's last memory file: each 64 KiB block holding a changed page is rewritten whole, so the file stays in about as many pieces as it has blocks however often the box is saved, and no save copies all of it. A wake or a fork reads none of the memory file ahead: the VM loads each page when the box first touches it. gVisor has no diffs: each of its saves writes all of the sandbox's memory, while it's paused. The sandbox writes its image itself, so for that long it's moved out of the box's cgroup into one without a limit: the image's page cache would otherwise count against the box's size, and a box with little room left was killed by its own save. A gVisor wake doesn't wait for that memory: `runsc` loads all of it in the background. On a machine with memory overcommit, a running VM's balloon reclaims what its guest doesn't use.

## What happens on `hutch new`

1. **CLI** (`cmd/hutch/box.go`): connects over SSH, asks about grants the environment requests, and calls `BoxFork` with the environment and what your flags chose. The server works out the box's settings (`internal/server/boxsettings.go`).
2. **Server** (`internal/server/templates.go`, `forkEnvironment`): takes the environment's newest template version, checks the grants against the version's logins, and picks a machine for it (`scheduler.go`), fetching the version from the bucket if that machine doesn't have it.
3. **Worker**: forks the version's snapshot, reflinking its disk and sharing its memory, and restores it warm. The services are already running.
4. **Server**: links the box's checkout to your path, writes your user layer (agent config, placeholders for logins), checks out `hutch/<box>` from the base, and runs `on-create.sh`. A box that fails before it's on its branch is removed.
5. **CLI**: starts the first terminal (`ThreadNew`), which `hutch-guest` runs in a terminal it keeps, with the agent's command from its adapter.

Most commands follow the same path: the CLI resolves settings and calls one method, the server decides and records, and the worker that holds the box does the work.

## Sleep, checkpoints, and uploads

Each machine's agent (`internal/agent/idle.go`) checks its awake boxes every `idle.check_interval`: CPU use, attached terminals, open forwarded connections. A box idle for its timeout sleeps: the worker snapshots it, memory included, and stops it. An active box is checkpointed every `checkpoint.interval` instead: snapshotted in place, and left running.

Either way, a new generation exists on the machine's disk, and the uploader sends it to the bucket (`store.go`, `Upload`). It reads only the blocks that changed since the last upload, comparing against a reflinked reference copy, and stores them as encrypted, content-addressed chunks (`internal/durable`) named by a manifest per generation. Chunks shared with earlier generations, or with other boxes under the same key, are stored once. A box outside an environment has a key of its own, and shares only the default template it was made from: the template is uploaded like a box, under a namespace of its own, and the box's manifest lists which of its chunks are the template's. Changed chunks are never stored under the template's key.

Garbage collection (`internal/durable/gc.go`) runs on the lead every `gc.interval`. It lists chunks before reading manifests, so a chunk uploaded for a manifest not written yet is young and spared, never deletes chunks younger than `gc.grace`, and deletes with `If-Match` on the listed ETag, so a chunk an upload refreshed meanwhile survives.

## State

The lead's state is a SQLite database under `/var/lib/hutch/state`, with the machine's master key beside it (`internal/server/store.go`). Secrets in it are sealed with keys derived from the master key.

Boxes live on each machine's XFS disk under `/var/lib/hutch/boxes`: a root filesystem cloned with reflink from its template, plus snapshots. Reflink makes a new box a cheap copy. `hutchd` closes `/var/lib/hutch` to the machine's other users at every start, since a box's disk and memory hold its secrets.

The bucket holds everything durable (`internal/bucket`, `internal/durable`): box snapshots and the lead's database, split into encrypted, content-addressed chunks, with manifests naming them. Conditional writes keep two machines from writing the same manifest; conditional deletes keep garbage collection from deleting a chunk an upload just refreshed.

## Packages

| Package | |
| --- | --- |
| `cmd/hutch` | The CLI: commands and forms |
| `cmd/hutchd` | The daemon: `run`, and the steps setup and restore call on the machine |
| `cmd/hutch-guest` | The guest's init and server |
| `internal/server` | The lead: state, scheduling and placement, templates, moves, leads and handovers, the keys proxy's server side, doctor, backups |
| `internal/agent` | A machine's side of the server's calls: idle checks, checkpoints, uploads, memory pressure |
| `internal/worker` | Running boxes: Firecracker VMs and gVisor sandboxes, networking, storage, snapshots |
| `internal/firecracker` | Firecracker's API, and its CPU templates |
| `internal/guest`, `internal/guestproto` | The guest, and the protocol to it |
| `internal/image` | Building images with BuildKit, and the layer Hutch adds to every image |
| `internal/keys` | The keys proxy: placeholders, swaps, refreshes, identity |
| `internal/agents` | Built-in agent adapters (`builtin/*.toml`) |
| `internal/config` | The settings schema, layers, and grants |
| `internal/boxgit` | The Git view's operations on a box's checkout |
| `internal/bucket`, `internal/durable`, `internal/sigv4` | The bucket, encrypted chunks and manifests, and S3 request signing |
| `internal/link`, `internal/pki` | The worker link and its CA |
| `internal/client`, `internal/rpc`, `internal/wire`, `internal/api` | Connecting, calls, framing, and the types shared by all three binaries |
| `internal/mcp` | Model-free MCP readiness checks for `doctor --template` |
| `internal/release`, `internal/version` | Downloading machine files for a release, and comparing versions |
| `internal/compat`, `internal/integration` | Guest protocol compatibility tests, and tests against real machines |
| `images/` | The guest kernel and the terminfo layer |

## Tests

| | Runs | Covers |
| --- | --- | --- |
| `make check` | Anywhere: `go vet`, `go test ./...`, and `govulncheck` | Everything that runs without a machine, including the docs' generated references |
| `make race`, `make fuzz` | Anywhere, and as the `race` and `fuzz` jobs in `ci` | The tests under the race detector, the server's in parts side by side; a short run (`FUZZTIME`, default 10s) of every fuzz target: guest frames, git output, the keys proxy's scrubber |
| `make compat` | In a privileged container | The current client against every guest version in `compat/guests.txt`: old boxes must keep working |
| `internal/integration` | Only in CI, on a disposable machine (`HUTCH_TEST_DISPOSABLE`) | Real boxes on each runtime: lifecycle, failures, credentials, upgrades |
| `runtime` workflow | On every push to `main` and pull request, and nightly | Both runtimes, snapshot export and import across Firecracker versions, and upgrades |
| `first-box` workflow | In the `release` workflow, on each tag | A fresh install from the release's artifacts, start to finish |

A change to the guest, snapshots, or networking needs the `runtime` workflow to pass; a change to the CLI, `make check`, and the `clients` job in `ci` for macOS and Windows.

## Where to start

- **A new command:** add it in `cmd/hutch`, with an API method in `internal/api` and its handler in `internal/server`. Run `go test ./cmd/hutch -run TestCLIReference -update` to update the [CLI reference](reference/cli.md).
- **A new setting:** add it to the schema in `internal/config/schema.go`, then `go test ./internal/config -run TestSettingsReference -update` for the [settings reference](reference/settings.md).
- **A new agent:** add a built-in TOML adapter under `internal/agents/builtin` (along with any provider or transcript handling it needs). For one-off CLIs, install them in `user-setup.sh` or an environment's recipe and start them with `--cmd`.
- **Guest changes:** keep old guests working: boxes and snapshots outlive releases. `make compat` runs the compatibility suite.
