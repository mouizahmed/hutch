---
title: "Sandbox benchmarks and soak"
description: "Measure box start times, density and cleanup on a machine."
---

The benchmark times create through the first successful exec and measures how many idle boxes Hutch admits on one worker. The soak repeats create, exec and remove 100 times and checks that the host returns to its starting resource counts.

## Run the measurements

Use a quiet Linux worker and a small repository with no recipe hooks, services or secrets. Build a fresh [template version](templates.md#build-and-snapshot) on the worker with the size you want to measure. The benchmark uses 1 vCPU, an 8 GiB virtual disk and a 45-minute idle timeout. The checkpoint sets the box's memory limit. Use the same checkout and size across runs when comparing them directly.

For a disposable environment, use `https://github.com/octocat/Hello-World.git` at `7fd1a60b01f91b314f59955a4e4d4e80d8edf11d`, with this `hutch.toml`:

```toml
version = 1
credentials = []
size = { cpu = 1, memory = "1G" }
disk.size = "8G"
idle_timeout = "45m"
```

```sh
hutch env create hello-world --repo https://github.com/octocat/Hello-World.git@7fd1a60b01f91b314f59955a4e4d4e80d8edf11d
hutch env recipe set hello-world hutch.toml hutch.toml
hutch template snapshot --env hello-world
```

Run the script on the worker so the density guard reads that worker's available memory. For the soak, run as root on a standalone lead to inspect its process file descriptors and network namespaces. Set `HUTCH_API_URL` to the [API origin](api-and-mcp.md#1-http-api-and-scoped-tokens) and `HUTCH_API_TOKEN` to a short-lived token. Benchmarking requires `boxes:read,boxes:write,exec` with no box or environment restriction. The soak also requires `admin` for `GET /v1/doctor`. Revoke the token after use.

```sh
scripts/sandbox-bench.py benchmark --worker my-worker --environment hello-world
sudo --preserve-env=HUTCH_API_URL,HUTCH_API_TOKEN \
  scripts/sandbox-bench.py soak --worker my-worker
```

Each run does one untimed create, exec and remove before measuring. The benchmark takes 20 sequential latency samples using a monotonic clock and reports min, nearest-rank p50 and p95, and max in milliseconds. Timing includes the template fork's Git fetch from the public origin. These boxes allow egress to the Git origin for checkout. It then starts one box at a time and keeps each box running. Before each create it asks the placement planner if the next box fits on that worker. It checks that all admitted boxes are still running at the end. The density reflects the worker's placement settings and workload at the time of the run. The script fails if it reaches the box cap or host memory guard before reaching the placement limit.

The soak forks the worker's default checkpoint with egress disabled, so its counters measure box lifecycle without repository Git traffic. It samples Firecracker and runsc processes, named Hutch network namespaces and their `tap0` links, host TAP devices, mounts visible to `hutchd`, `hutchd` file descriptors, and goroutines reported by `GET /v1/doctor`. gVisor uses a veth named `tap0` in place of a VM TAP. Both the baseline and return to baseline must agree across three consecutive samples. An HTTP, exec, or delete failure ends the run. The script emits JSON Lines and exits nonzero if a check fails.

Both modes verify the exec exit code and exact output. Each box has a run-specific `bench-*` ID, receives no login grants and expires after one hour as a fallback. The script deletes its own boxes on success or failure. Remove the benchmark environment separately if you created it for the run.

## Test machines

Measurements were taken on December 14, 2026. Both machines ran Ubuntu 26.04.1 LTS on x86-64.

| Machine | CPU | RAM reported by Linux | Storage | Kernel |
| --- | --- | --- | --- | --- |
| Azure [Standard_F4alds_v7](https://learn.microsoft.com/en-us/azure/virtual-machines/sizes/compute-optimized/faldsv7-series), East US 2 | 4 vCPUs, AMD EPYC 9V45 | 7,931 MiB (8 GiB SKU), no swap | 96 GiB Premium SSD OS disk, 48 GiB XFS reflink loop image for Hutch | `7.0.0-1024-azure` |
| homelab | 4 cores, Intel Core i5-6500T at 2.50 GHz | 15,365 MiB, 4 GiB swap | Lexar 250 GB SSD, 80 GiB XFS reflink loop image for Hutch | `7.0.0-43-generic` |

Azure ran the same `hutchd` build (`485851459f39`, based on `dd91ec3165a0`) in both modes on the same VM. Firecracker v1.17.0 used nested KVM. For the gVisor run, the daemon was restarted without `/dev/kvm` and a new checkpoint was built with runsc release `20261012.0`. Homelab ran Firecracker v1.17.0 and `hutchd v0.2.6-0.20261214055016-dd91ec3165a0`.

Azure used the Hello-World fixture above. Homelab used `github.com/caioeverest/bench-test` at `004277ca2f9e06a314f769bfbfed7ac34be40615` so its template and checkout boxes carried a benchmark prefix. Both were small public repositories with no Hutch build or runtime hooks. The existing homelab box was asleep at the start of the run. Latency includes the Git fetch and can vary with network round trips to GitHub.

## Create-to-first-exec and density

Each row uses 20 latency samples. Boxes used 1 vCPU, an 8 GiB virtual disk, and the memory size shown in the table. Density counts simultaneously running benchmark boxes.

The initial 1 GiB gVisor template build hit its sandbox memory limit during agent installation. The measured gVisor checkpoint was built at 2 GiB. The Azure gVisor run raised `limits.awake_boxes` to 256 so memory-based admission could determine the result. Its `machine.memory_high` remained 80%, and `machine.sandbox_start` remained 1 GiB.

| Machine and runtime | Box RAM | Min (ms) | p50 (ms) | p95 (ms) | Max (ms) | Awake boxes | Placement limit |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| Azure, Firecracker | 1 GiB | 802.056 | 828.532 | 963.505 | 979.513 | 6 | 993 MiB of placement RAM left |
| Azure, gVisor | 2 GiB | 597.810 | 647.185 | 692.996 | 741.465 | 126 | 834 MiB of placement RAM left, below the 1 GiB startup budget |
| homelab, Firecracker | 1 GiB | 2373.790 | 2541.044 | 3015.894 | 3040.810 | 8 | Default `limits.awake_boxes = 8` |

## Azure Firecracker soak

All 100 cycles completed with zero failures. The soak used the machine's default 2 vCPU, 4 GiB checkpoint. The after sample matched the baseline for three consecutive readings. There were no remaining boxes with the run's prefix.

| Counter | Before | First box running | After |
| --- | ---: | ---: | ---: |
| Firecracker processes | 0 | 1 | 0 |
| gVisor processes | 0 | 0 | 0 |
| TAP links | 0 | 1 | 0 |
| Hutch network namespaces | 0 | 1 | 0 |
| Mounts visible to `hutchd` | 32 | 34 | 32 |
| `hutchd` open file descriptors | 13 | 15 | 13 |
| `hutchd` goroutines | 37 | 39 | 37 |
