# Spec, code and review across three boxes

One command runs three agents in turn, each in its own box, each starting from the one before it:

1. A **spec** agent reads the code and writes `SPEC.md`.
2. A **coding** agent starts from the spec box's work, implements `SPEC.md` and commits. The project's `verify.sh` has to pass.
3. A **review** agent starts from the coding box's work, reviews the branch against `SPEC.md` and writes `REVIEW.md`.

Hutch has no chain feature. The script composes three primitives: `hutch new` starts an agent, `--work-from` starts a box from another box's branch and uncommitted files, and `hutch events --json` reports when an agent's task has `finished`, along with how verify went.

## Run it

You need a Hutch project with a built template (see [projects and templates](../../docs/templates.md)), a `.hutch/verify.sh` that tests the project, and `jq`. From the project's checkout:

```sh
path/to/hutch/examples/chain/chain.sh "Add a --shout flag that uppercases the greeting"
```

It prints each step as it goes, then the review:

```text
==> chain-3fa1-spec
    waiting for chain-3fa1-spec to finish (hutch attach chain-3fa1-spec/1 to watch)
    chain-3fa1-spec finished, verify: passed
==> chain-3fa1-code
    ...
==> chain-3fa1-review: REVIEW.md
Verdict: approve
...
```

`CHAIN_AGENT=codex` runs another agent than your `default_agent`. `CHAIN_TTL=1d` removes the boxes after a day. The boxes stay until then, so you can read their work (`hutch diff chain-3fa1-code`), open a pull request from the coding box (`hutch pr chain-3fa1-code`), or remove them with the `hutch rm` line the script prints at the end.

You can watch an agent with `hutch attach`, but detach before its turn ends. While someone is attached, verify doesn't run, so the coding agent finishes with `"verify": "none"` and the chain stops. The agents need to run with full autonomy (the default): for an agent that asks before acting, only its exit counts as finished.

## What each step does

**Before the first box**, the script starts `hutch events --json` and keeps its output in a temporary file. It picks the three box names up front (`chain-<4 hex digits>-spec`, `-code` and `-review`), so every event it waits for is already being recorded before the box that sends it exists.

**Spec.** `hutch new --name chain-…-spec "<prompts/spec.md>"` starts the default agent in a new box of the current project. The prompt asks it to write `SPEC.md` and leave it uncommitted. The script then waits for a `finished` event for that box. An agent's task is finished when it ends a turn and the verify loop settles, or when it exits. The script polls its event file every five seconds.

**Code.** `hutch new --work-from chain-…-spec --name chain-…-code "<prompts/code.md>"`. The new box gets the spec box's branch, commits and uncommitted files, `SPEC.md` included. Once the box has started, the script runs `hutch sleep` on the spec box: it isn't needed any more, and a sleeping box holds no memory. When the coding agent's turn ends, the box runs `.hutch/verify.sh`. If it fails, the failures go back to the agent to fix, up to `verify.attempts` times. The `finished` event carries the outcome. The chain goes on only on `"verify": "passed"`. `failed`, `none` (nothing was checked) and `pending` (CI still running at `verify.ci_timeout`) all stop it and print the box to look at.

**Review.** `hutch new --work-from chain-…-code --name chain-…-review "<prompts/review.md>"`, then the script sleeps the coding box. The reviewer reads the branch's changes against `SPEC.md`, runs the tests and writes `REVIEW.md`, leaving the code unchanged. After its `finished` event, the script prints the file with `hutch exec`.

Each prompt in `prompts/` has a `{{TASK}}` placeholder that the script fills in with your task. The prompts tell the agents that nobody will answer questions. An agent that stops to ask one still finishes its turn, and the chain moves on without an answer.

## Change it for another workflow

- **Different roles.** Edit the prompts, or add a file to `prompts/` and a `start` / `finished` pair to `chain.sh`. Handing work on through files in the repository (`SPEC.md`, `REVIEW.md`) works because `--work-from` carries uncommitted and untracked files that Git doesn't ignore.
- **A different gate.** The `if [ "$verify" != passed ]` check after the coding step is the only gate. Drop it to review failed work too, or add a check after another step. Each `finished` event also carries `"attempts"`, the number of times the checks ran.
- **Fan out.** Start several boxes `--work-from` the same source, for example two coders trying different approaches from one spec, and wait for each one's `finished` before reviewing.
- **Different agents per step.** Pass `--agent` or `--model` in `start` for one step, such as a stronger model for the spec and the review.
- **Ship the result.** Replace the last step with `hutch pr chain-…-code` to open a pull request once the review approves (`head -n1 REVIEW.md`).
- **No shell.** The same chain works over the API: create boxes with `POST /v1/boxes` (`work_from` starts one from another box) and read `finished` from `GET /v1/events`. An agent with Hutch's MCP server can do it with `hutch_create_box` and `hutch_wait`, which also sees a finish that happened before it started waiting. See [API and MCP](../../docs/api-and-mcp.md).
