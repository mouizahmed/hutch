#!/usr/bin/env python3
"""Compare delete previews on a disposable Hutch machine.

Use an agent-browser session signed in to the console and a hutch command
configured for the same machine. Supply a dirty box, a snapshot, an unused old
template version, and an empty environment. The CLI deletes the snapshot and
template version. The box and environment must require confirmation.
"""

import argparse
import json
import subprocess
from urllib.parse import quote


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("url", "session", "box", "snapshot", "template-env", "version", "environment"):
        parser.add_argument(f"--{name}", required=True)
    parser.add_argument("--hutch", default="hutch")
    args = parser.parse_args()

    def browser(*command, js=None):
        return subprocess.run(
            ["agent-browser", "--session", args.session, *command],
            input=js, text=True, capture_output=True, check=True, timeout=40,
        ).stdout

    def evaluate(js):
        return json.loads(browser("eval", "--stdin", js=js))

    box = quote(args.box, safe="")
    snapshot = quote(args.snapshot, safe="")
    template = quote(args.template_env, safe="")
    environment = quote(args.environment, safe="")
    cases = [
        ("box", f"/boxes/{box}", "Delete permanently...", f"/v1/boxes/{box}",
         ["rm", args.box], False, ("hutch_remove_box", {"id": args.box})),
        ("snapshot", "/snapshots", f"Delete snapshot {args.snapshot}", f"/v1/snapshots/{snapshot}",
         ["snapshot", "rm", args.snapshot], True, ("hutch_remove_snapshot", {"name": args.snapshot})),
        ("template version", f"/environments/{template}?tab=overview", f"Remove template v{args.version}",
         f"/v1/environments/{template}/templates/{args.version}",
         ["template", "rm", args.version, "--env", args.template_env], True,
         ("hutch_remove_template_version", {"environment": args.template_env, "version": int(args.version)})),
        ("environment", f"/environments/{environment}?tab=settings", "Delete...", f"/v1/environments/{environment}",
         ["env", "rm", args.environment], False, None),
    ]

    for name, page, button, endpoint, command, deleted, mcp in cases:
        browser("set", "viewport", "1280", "720")
        browser("open", args.url.rstrip("/") + page)
        plan = evaluate(f"""(async () => {{
            const response = await fetch({json.dumps(endpoint + '?dry_run=true')}, {{method:'DELETE'}});
            if (response.status !== 200) throw Error(await response.text());
            return response.json();
        }})()""")
        lines = plan["goes"] + plan["lost"] + ([plan["blocked"]] if plan["blocked"] else [])
        assert lines and not plan["blocked"], (name, plan)
        assert name != "box" or plan["lost"], ("box must contain uncommitted files or unpushed commits", plan)

        if mcp:
            tool, params = mcp
            request = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                       "params": {"name": tool, "arguments": {**params, "dry_run": True}}}
            result = evaluate(f"""(async () => {{
                const response = await fetch('/mcp', {{method:'POST', headers:{{'Content-Type':'application/json'}},
                    body:JSON.stringify({json.dumps(request)})}});
                return response.json();
            }})()""")
            assert result["result"]["structuredContent"] == plan, (name, result, plan)

        browser("find", "role", "button", "click", "--name", button, "--exact")
        browser("wait", "--text", lines[-1])
        for width in (1280, 390):
            browser("set", "viewport", str(width), "720")
            dialog = evaluate("""(() => {
                const d = document.querySelector('[role=dialog]');
                const r = d.getBoundingClientRect();
                return {
                    lines: Array.from(d.querySelectorAll('form p'), p => p.textContent),
                    fits: r.x >= 0 && r.y >= 0 && r.right <= innerWidth && r.bottom <= innerHeight
                        && ![d.parentElement, d, ...d.querySelectorAll('*')].some(e => e.clientHeight > 0
                            && e.scrollHeight > e.clientHeight + 1 && /auto|scroll/.test(getComputedStyle(e).overflowY)),
                };
            })()""")
            assert dialog == {"lines": lines, "fits": True}, (name, width, dialog, plan)

        cli = subprocess.run([args.hutch, *command], stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=40)
        assert (cli.returncode == 0) == deleted, (name, cli.stdout, cli.stderr)
        assert cli.stderr.splitlines()[:len(lines)] == lines, (name, cli.stderr, lines)
        print(f"{name}: CLI, /v1, console{', MCP' if mcp else ''} agree; dialog fits at 1280 and 390 px")


if __name__ == "__main__":
    main()
