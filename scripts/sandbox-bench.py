#!/usr/bin/env python3
"""Measure short-lived boxes through Hutch's HTTP API."""
import argparse
import http.client
import json
import math
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import time
from urllib.parse import urlsplit
from uuid import uuid4


class APIError(RuntimeError):
    def __init__(self, method, path, status, body):
        super().__init__(f"{method} {path}: HTTP {status}: {body}")
        self.status = status


class Run:
    def __init__(self, args):
        self.args = args
        self.url = urlsplit(os.environ["HUTCH_API_URL"])
        self.token = os.environ["HUTCH_API_TOKEN"]
        if (self.url.scheme not in ("http", "https") or not self.url.hostname
                or self.url.path not in ("", "/") or self.url.username
                or self.url.query or self.url.fragment or not self.token):
            raise ValueError("set HUTCH_API_URL to an HTTP(S) origin and HUTCH_API_TOKEN to its bearer token")
        self.prefix = f"bench-{uuid4().hex[:12]}-"
        self.boxes = set()
        self.pending = set()
        self.sequence = 0

    def api(self, method, path, body=None):
        connect = http.client.HTTPSConnection if self.url.scheme == "https" else http.client.HTTPConnection
        connection = connect(self.url.hostname, self.url.port, timeout=self.args.timeout)
        try:
            connection.request(method, "/v1" + path, json.dumps(body) if body is not None else None,
                               {"Authorization": "Bearer " + self.token, "Content-Type": "application/json"})
            with connection.getresponse() as response:
                data = response.read()
                if response.status >= 300:
                    raise APIError(method, path, response.status, data.decode(errors="replace"))
                return json.loads(data) if data else None
        finally:
            connection.close()

    def params(self):
        params = {"worker": self.args.worker, "credentials": [], "egress": "deny", "ttl": "1h"}
        if self.args.mode == "benchmark":
            params.update(project=self.args.project, egress="allowlist", domains=self.args.git_domain)
        return params

    def create_and_exec(self):
        self.sequence += 1
        box_id = f"{self.prefix}{self.sequence}"
        self.pending.add(box_id)
        started = time.monotonic_ns()
        try:
            box = self.api("POST", "/boxes", dict(self.params(), id=box_id))
        except APIError as exc:
            if exc.status == 409:
                self.pending.remove(box_id)
            raise
        self.pending.remove(box_id)
        self.boxes.add(box_id)
        if box["id"] != box_id or box["worker"] != self.worker["id"]:
            raise RuntimeError(f"unexpected placement for {box_id}: {box}")
        result = self.api("POST", f"/boxes/{box_id}/exec",
                          {"argv": ["printf", "%s", box_id], "timeout": 30})
        finished = time.monotonic_ns()
        if result["exit_code"] != 0 or result["timed_out"] or result["stdout"] != box_id:
            raise RuntimeError(f"exec failed for {box_id}: {result}")
        return box, (finished - started) / 1_000_000

    def remove(self, box_id, missing_ok=False):
        try:
            self.api("DELETE", f"/boxes/{box_id}?force=true")
        except APIError as exc:
            if exc.status != 404 or not missing_ok:
                raise
        self.boxes.discard(box_id)

    def cleanup(self):
        # A create whose HTTP request disconnected can still be running in hutchd.
        failures = []
        if self.pending:
            try:
                for op in self.api("GET", "/operations"):
                    if op.get("box") in self.pending:
                        try:
                            self.api("POST", f"/operations/{op['id']}/cancel")
                        except APIError as exc:
                            if exc.status not in (404, 409):
                                failures.append(str(exc))
            except (OSError, RuntimeError, http.client.HTTPException) as exc:
                failures.append(str(exc))
        self.boxes.update(self.pending)
        for box_id in sorted(self.boxes):
            try:
                self.remove(box_id, missing_ok=True)
            except (OSError, RuntimeError, http.client.HTTPException) as exc:
                failures.append(str(exc))
        remaining = [box["id"] for box in self.api("GET", "/boxes") or []
                     if box["id"].startswith(self.prefix)]
        if failures or remaining:
            raise RuntimeError(f"cleanup failed for {self.prefix}: {failures}, remaining={remaining}")
        report("cleanup", prefix=self.prefix, remaining=remaining)

    def counters(self, pid):
        if daemon_pid() != pid:
            raise RuntimeError("hutchd restarted during the soak")
        proc = Path("/proc")
        processes = dict(firecracker=0, runsc=0)
        for path in proc.glob("[0-9]*/comm"):
            try:
                name = path.read_text().strip()
                if name == "gvisor_sentry":
                    name = "runsc"
                if name == "exe":
                    argv0 = path.with_name("cmdline").read_bytes().split(b"\0", 1)[0]
                    if argv0 == b"runsc-gofer":
                        name = "runsc"
            except (FileNotFoundError, ProcessLookupError):
                continue
            if name in processes:
                processes[name] += 1
        namespaces = [line.split()[0] for line in command("ip", "netns", "list").splitlines()
                      if re.match(r"^hutch[0-9]+b?(?:\s|$)", line)]
        taps = sum("tap" in link["flags"] for link in json.loads(command("ip", "-j", "tuntap", "show")))
        for namespace in namespaces:
            links = json.loads(command("ip", "-n", namespace, "-j", "link", "show"))
            taps += sum(link["ifname"] == "tap0" for link in links)
        daemon = proc / str(pid)
        fds = len(list((daemon / "fd").iterdir()))
        mounts = len((daemon / "mountinfo").read_text().splitlines())
        goroutines = self.api("GET", "/doctor")["goroutines"]
        return dict(**processes, taps=taps, netns=len(namespaces), mounts=mounts,
                    fds=fds, goroutines=goroutines)

    def soak(self):
        pid = daemon_pid()
        baseline = self.settled_counters(pid)
        report("before", **baseline)
        for iteration in range(self.args.iterations):
            box, _ = self.create_and_exec()
            if iteration == 0:
                report("active", **self.counters(pid))
            self.remove(box["id"])
        report("soak", completed=self.args.iterations, failures=0)
        deadline = time.monotonic() + self.args.settle
        consecutive = 0
        while True:
            current = self.counters(pid)
            consecutive = consecutive + 1 if current == baseline else 0
            if consecutive == 3 or time.monotonic() >= deadline:
                report("after", **current)
                report("delta", **{key: current[key] - base for key, base in baseline.items()})
                if consecutive < 3:
                    raise RuntimeError("counters did not settle back to baseline")
                return
            time.sleep(2)

    def settled_counters(self, pid):
        deadline = time.monotonic() + self.args.settle
        previous, consecutive = None, 0
        while time.monotonic() < deadline:
            current = self.counters(pid)
            consecutive = consecutive + 1 if current == previous else 1
            if consecutive == 3:
                return current
            previous = current
            time.sleep(2)
        raise RuntimeError(f"baseline counters did not stabilize: {previous}")

    def benchmark(self):
        samples = []
        for _ in range(self.args.iterations):
            box, elapsed = self.create_and_exec()
            self.remove(box["id"])
            samples.append(elapsed)
        samples.sort()
        report("latency_ms", samples=len(samples), min=round(samples[0], 3),
               p50=round(samples[math.ceil(len(samples) * 0.50) - 1], 3),
               p95=round(samples[math.ceil(len(samples) * 0.95) - 1], 3), max=round(samples[-1], 3))

        reason, placement_limit = "safety box cap", False
        for _ in range(self.args.max_boxes):
            plan = self.plan()
            if plan.get("worker") != self.worker["name"]:
                reason = plan["why"]
                placement_limit = reason.startswith("queued: limits.") or (
                    reason.startswith("queued until there is room: no room for ")
                    and re.search(r" (?:free|reached|disk below machine\.disk_reserve)\)$", reason) is not None
                )
                if not placement_limit:
                    raise RuntimeError(f"unexpected placement result: {plan}")
                break
            available = int(re.search(r"^MemAvailable:\s+(\d+)", Path("/proc/meminfo").read_text(),
                                      re.MULTILINE)[1]) // 1024
            if available < self.args.min_available_mib:
                reason = f"host memory guard ({available} MiB available)"
                break
            self.create_and_exec()
        states = {box["id"]: box["state"] for box in self.api("GET", "/boxes") or []}
        if any(states.get(box_id) != "running" for box_id in self.boxes):
            raise RuntimeError("a density box stopped running before the final count")
        report("density", boxes=len(self.boxes), placement_limit=placement_limit, reason=reason)
        if not placement_limit:
            raise RuntimeError("density stopped before reaching the placement limit")

    def plan(self):
        return self.api("POST", "/boxes", dict(self.params(), dry_run=True))

    def execute(self):
        workers = self.api("GET", "/workers")
        self.worker = next((worker for worker in workers
                            if self.args.worker in (worker["id"], worker["name"])), None)
        if not self.worker or not self.worker["online"] or self.worker.get("draining") or self.worker.get("no_boxes"):
            raise RuntimeError(f"worker {self.args.worker!r} is unavailable for boxes")
        if self.args.mode == "soak" and not self.worker.get("lead"):
            raise RuntimeError("soak must run on the lead that creates the boxes")
        if self.worker["version"] != command("hutchd", "version").split()[-1]:
            raise RuntimeError("run the script on the target hutchd host")
        template = "machine default"
        if self.args.mode == "benchmark":
            plan = self.plan()
            if plan.get("worker") != self.worker["name"] or plan.get("class") != self.worker["class"]:
                raise RuntimeError(f"prepare a checkpoint of the worker's current runtime class: {plan}")
            template = plan["template"]
        report("target", worker=self.worker["name"], runtime_class=self.worker["class"],
               hutchd=self.worker["version"], template=template, prefix=self.prefix)
        try:
            box, _ = self.create_and_exec()
            self.remove(box["id"])
            report("box_size", vcpus=box["vcpus"], mem_mib=box["mem_mib"])
            if self.args.mode == "soak":
                self.soak()
            else:
                self.benchmark()
        finally:
            self.cleanup()


def daemon_pid():
    pid = int(command("systemctl", "show", "-p", "MainPID", "--value", "hutchd"))
    if not pid:
        raise RuntimeError("hutchd.service is not running")
    return pid


def command(*argv):
    return subprocess.check_output(argv, text=True, timeout=15)


def report(event, **fields):
    print(json.dumps(dict(event=event, **fields), sort_keys=True), flush=True)


def positive(value):
    number = int(value)
    if number < 1:
        raise argparse.ArgumentTypeError("must be positive")
    return number


def interrupted(sig, _frame):
    raise KeyboardInterrupt(f"received signal {sig}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("soak", "benchmark"))
    parser.add_argument("--worker", required=True, help="name or ID of the local worker")
    parser.add_argument("--project", help="benchmark project ID with a prepared template checkpoint")
    parser.add_argument("--git-domain", action="append", help="allowed Git origin hostname, defaults to the project ID host")
    parser.add_argument("--iterations", type=positive, help="defaults to 100 for soak or 20 for latency")
    parser.add_argument("--timeout", type=positive, default=180, help="HTTP timeout in seconds")
    parser.add_argument("--settle", type=positive, default=90, help="maximum seconds for each soak settle window")
    parser.add_argument("--max-boxes", type=positive, default=128, help="density safety cap")
    parser.add_argument("--min-available-mib", type=positive, default=1024,
                        help="stop filling when the host has less memory available")
    args = parser.parse_args()
    args.iterations = args.iterations or (100 if args.mode == "soak" else 20)
    if args.mode == "benchmark":
        if not args.project:
            parser.error("benchmark requires --project")
        if not args.git_domain:
            host, _, repo = args.project.partition("/")
            if "." not in host or "/" not in repo:
                parser.error("--project must be a canonical host/owner/repo ID or include --git-domain")
            args.git_domain = [host]
    elif args.project or args.git_domain:
        parser.error("soak uses the machine's default template")
    signal.signal(signal.SIGTERM, interrupted)
    try:
        Run(args).execute()
    except (KeyError, ValueError, OSError, RuntimeError, http.client.HTTPException,
            subprocess.SubprocessError, KeyboardInterrupt) as exc:
        print(f"sandbox benchmark: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
