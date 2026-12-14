# Sandbox benchmarks and soak

The benchmark times create through the first successful exec and measures how many idle boxes Hutch admits on one worker. The soak repeats create, exec and remove 100 times and checks that the host returns to its starting resource counts.

## Run the measurements

Use a quiet Linux worker and a small project with no recipe hooks, services or secrets. Build a fresh [template version](templates.md#build-and-snapshot) on the worker with the size you want to measure. The benchmark workload uses 1 vCPU, 1 GiB RAM, an 8 GiB virtual disk and a 45-minute idle timeout. Use the same checkout and size across runtimes.

For a disposable project, clone `https://github.com/octocat/Hello-World.git` at `7fd1a60b01f91b314f59955a4e4d4e80d8edf11d`. In the clone, set `credentials = []`, `size = { cpu = 1, memory = "1G" }`, and `disk.size = "8G"` in `.hutch/hutch.toml`, then register and build the checkpoint.

```sh
hutch init
rm .hutch/SETUP_PROMPT.md
hutch exec hello-world-template -- mkdir -p /workspace/.hutch
hutch template snapshot --yes --cpu 1 --memory 1G --disk 8G --idle 45m
```

The empty guest recipe directory lets the CLI stage recipe changes in this fixture.

Run the script on the worker so the density guard reads that worker's available memory. For the soak, run as root on a standalone lead to inspect its process file descriptors and network namespaces. Set `HUTCH_API_URL` to the [API origin](api-and-mcp.md#1-http-api--scoped-tokens) and `HUTCH_API_TOKEN` to a short-lived token. Benchmarking requires `boxes:read,boxes:write,exec` with no box or project restriction. The soak also requires `admin` for `GET /v1/doctor`. Revoke the token after use.

```sh
scripts/sandbox-bench.py benchmark --worker my-worker --project github.com/octocat/Hello-World
sudo --preserve-env=HUTCH_API_URL,HUTCH_API_TOKEN \
  scripts/sandbox-bench.py soak --worker my-worker
```

Each run does one untimed create, exec and remove before measuring. The benchmark takes 20 sequential latency samples using a monotonic clock and reports min, nearest-rank p50 and p95, and max in milliseconds. Timing includes the project fork's Git fetch from the public origin. These boxes allow egress to the Git origin for checkout. It then starts one box at a time and keeps each box running. Before each create it asks the placement planner if the next box fits on that worker. It checks that all admitted boxes are still running at the end. The density reflects the worker's placement settings and workload at the time of the run. The script fails if it reaches the box cap or host memory guard before reaching the placement limit.

The soak forks the worker's default checkpoint with egress disabled, so its counters measure box lifecycle without project Git traffic. It samples Firecracker and runsc processes, named Hutch network namespaces and their `tap0` links, host TAP devices, mounts visible to `hutchd`, `hutchd` file descriptors, and goroutines reported by `GET /v1/doctor`. gVisor uses a veth named `tap0` in place of a VM TAP. Both the baseline and return to baseline must agree across three consecutive samples. An HTTP, exec, or delete failure ends the run. The script emits JSON Lines and exits nonzero if a check fails.

Both modes verify the exec exit code and exact output. Each box has a run-specific `bench-*` ID, receives no login grants and expires after one hour as a fallback. The script deletes its own boxes on success or failure. Remove the benchmark project separately if you created it for the run.
