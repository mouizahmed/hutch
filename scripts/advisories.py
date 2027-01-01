#!/usr/bin/env python3
"""Fails when a program Hutch installs has a known advisory or is far behind.

Each version is read from where it's pinned. A source or a pin that can't be read
fails too. GH_TOKEN raises GitHub's rate limit.
"""
import datetime
import json
import os
import pathlib
import re
import sys
import urllib.request

ROOT = pathlib.Path(__file__).resolve().parent.parent
# Behind the newest release. Firecracker patches each minor release for 6 months.
MAX_DAYS = 180
MAX_KERNEL_RELEASES = 8  # behind the newest of its long-term line, about two months
MAX_CHROME_MAJORS = 1  # behind stable, which gets one about every four weeks

INSTALL = "cmd/hutch/install.go"
TOOLS = "internal/agents/tools.sh"
DESKTOP = "internal/agents/desktop.sh"
DOCKERFILE = "internal/image/default.Dockerfile"


def pin(file, pattern):
    found = re.search(pattern, (ROOT / file).read_text(), re.M)
    if not found:
        raise RuntimeError(f"no version matching {pattern} in {file}")
    return found[1]


def request(url, body=None):
    headers = {"User-Agent": "advisory-check"}
    if url.startswith("https://api.github.com/") and os.environ.get("GH_TOKEN"):
        headers["Authorization"] = "Bearer " + os.environ["GH_TOKEN"]
    data = None if body is None else json.dumps(body).encode()
    with urllib.request.urlopen(urllib.request.Request(url, data, headers), timeout=60) as r:
        return json.load(r), r.headers.get("Link", "")


def fetch(url):
    return request(url)[0]


def numbers(version):
    return tuple(int(n) for n in version.split("."))


def affected(version, vulnerability):
    """Whether version precedes the fix, on its own minor line if that has one."""
    v = numbers(version)
    fixed = [numbers(f) for f in re.findall(r"\d+\.\d+\.\d+", vulnerability["patched_versions"] or "")]
    if fixed:
        return v < min([f for f in fixed if f[:2] == v[:2]] or fixed)
    last = re.findall(r"<=?\s*v?(\d+\.\d+\.\d+)", vulnerability["vulnerable_version_range"] or "")
    return not last or v <= max(map(numbers, last))


def advisories(repo, version):
    url = f"https://api.github.com/repos/{repo}/security-advisories?state=published&per_page=100"
    while url:
        page, link = request(url)
        for a in page:
            if not a["withdrawn_at"] and any(affected(version, v) for v in a["vulnerabilities"]):
                yield f"{a['ghsa_id']} ({a['severity']}) {a['summary']} {a['html_url']}"
        more = re.search(r'<([^>]+)>; rel="next"', link)
        url = more and more[1]


def behind(repo, tag):
    releases = f"https://api.github.com/repos/{repo}/releases"
    newest = fetch(releases + "/latest")
    ours, theirs = (datetime.datetime.fromisoformat(r["published_at"].replace("Z", "+00:00"))
                    for r in (fetch(f"{releases}/tags/{tag}"), newest))
    if (theirs - ours).days > MAX_DAYS:
        yield f"{newest['tag_name']} is {(theirs - ours).days} days newer"


def released(repo, file, pattern, tag="v{}"):
    version = pin(file, pattern)
    yield from advisories(repo, version)
    yield from behind(repo, tag.format(version))


def gvisor():
    # gVisor publishes CVEs but no GitHub advisories, so ask OSV about the release's commit.
    tag = "release-" + pin(INSTALL, r'^const gvisorVersion = "([\d.]+)"')
    commit = fetch(f"https://api.github.com/repos/google/gvisor/commits/{tag}")["sha"]
    for v in request("https://api.osv.dev/v1/query", {"commit": commit})[0].get("vulns", []):
        yield f"{v['id']} {v.get('summary', '')} https://osv.dev/{v['id']}"
    # A release is named after its day, and old ones drop off GitHub's list.
    newest = fetch("https://api.github.com/repos/google/gvisor/releases/latest")["tag_name"]
    ours, theirs = (datetime.datetime.strptime(t.split("-")[1].split(".")[0], "%Y%m%d") for t in (tag, newest))
    if (theirs - ours).days > MAX_DAYS:
        yield f"{newest} is {(theirs - ours).days} days newer"


def kernel():
    version = pin("images/kernel/build.sh", r"^v=([\d.]+)$")
    line = numbers(version)[:2]
    newest = [r["version"] for r in fetch("https://www.kernel.org/releases.json")["releases"]
              if r["moniker"] == "longterm" and numbers(r["version"])[:2] == line]
    if not newest:
        yield f"kernel.org no longer maintains {line[0]}.{line[1]}"
    elif numbers(newest[0])[2] - numbers(version)[2] > MAX_KERNEL_RELEASES:
        yield f"{newest[0]} has the fixes since {version}"


def node():
    version = numbers(pin(DOCKERFILE, r"nodejs\.org/dist/v([\d.]+)/"))
    releases = {numbers(r["version"][1:]): r["security"] for r in fetch("https://nodejs.org/dist/index.json")
                if "-" not in r["version"]}
    if version not in releases:
        raise RuntimeError("nodejs.org doesn't list the pinned version")
    for v, security in releases.items():
        if security and v[0] == version[0] and v > version:
            yield "security release " + ".".join(map(str, v))


def chrome():
    version = pin(TOOLS, r"chrome-for-testing-public/([\d.]+)/")
    stable = fetch("https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions.json")
    stable = stable["channels"]["Stable"]["version"]
    if numbers(stable)[0] - numbers(version)[0] > MAX_CHROME_MAJORS:
        yield f"Stable is {stable}"


CHECKS = {
    "Firecracker": lambda: released("firecracker-microvm/firecracker", INSTALL, r'^const fcVersion = "v([\d.]+)"'),
    "gVisor": gvisor,
    "BuildKit": lambda: released("moby/buildkit", INSTALL, r'^const buildkitVersion = "v([\d.]+)"'),
    "guest kernel": kernel,
    "gh": lambda: released("cli/cli", TOOLS, r"cli/cli/releases/download/v([\d.]+)/"),
    "agent-browser": lambda: released("vercel-labs/agent-browser", TOOLS, r" agent-browser@([\d.]+)"),
    "tuistory": lambda: released("remorses/tuistory", TOOLS, r" tuistory@([\d.]+)", "tuistory@{}"),
    "Chrome for Testing": chrome,
    "Selkies": lambda: released("selkies-project/selkies", DESKTOP, r"selkies/releases/download/([\d.]+)/", "{}"),
    "Node.js": node,
    "uv": lambda: released("astral-sh/uv", DOCKERFILE, r"astral-sh/uv/releases/download/([\d.]+)/", "{}"),
}


def main():
    failed = False
    for name, check in CHECKS.items():
        found = []
        try:
            found.extend(check())  # keeps what was found before an error
        except Exception as e:  # anything unread fails the run, after the other checks
            found.append(f"could not check: {e}")
        failed = failed or bool(found)
        print("\n  ".join([f"{'FAIL' if found else 'ok  '} {name}", *found]), flush=True)
    sys.exit(failed)


if __name__ == "__main__":
    main()
