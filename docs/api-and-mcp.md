---
title: "HTTP API, headless runs and MCP server"
sidebarTitle: "HTTP API and MCP"
description: "Drive boxes from scripts, CI and other agents, without a terminal."
---

Hutch exposes three layered integration surfaces so external ADEs, coding agents, CI pipelines, and scripts can drive isolated Firecracker/gVisor boxes without a terminal:

1. **HTTP/JSON + SSE Control Plane (`/v1/...`)** with scoped bearer tokens and OpenAPI 3.1.
2. **Headless Structured Agent Runner (`hutch run`, `POST /v1/boxes/{id}/run`)** normalizing Claude Code, Codex, and OpenCode JSON streams.
3. **MCP Server (`hutch mcp` stdio and `POST /mcp` Streamable HTTP)** exposing sandbox, template, machine and agent tools.

---

## 1. HTTP API and Scoped Tokens

See [Sandbox benchmarks and soak](sandbox-benchmarks.md) for create-to-first-exec timings, placement density, and lifecycle leak checks.

The HTTP API is disabled by default. Enable it on loopback (or a Tailscale/WireGuard interface):

```bash
hutch config set --machine api.listen 127.0.0.1:7420
# restart hutchd (running boxes keep running)
```

With several machines, the lead serves the API. An address only one machine has, like its Tailscale IP, goes in that machine's own config, so a machine that takes over the lead doesn't try to listen on another's address:

```bash
hutch config set --on homelab api.listen 100.90.31.22:7420
```

Set one on each machine that may lead. A machine that doesn't have its `api.listen` or `api.preview_listen` address listens on `127.0.0.1` at that port instead, and `hutch doctor` says so.

Every request needs an API token or the console's session cookie. A cookie request is refused (`origin_forbidden`) unless it comes from the console's own origin. Over a tailnet, `api.tailscale_allow` lets listed Tailscale logins and tags in with no token, and refuses every other tailnet caller even with one. A script with no bearer token, signing in by the cookie or by Tailscale, sends the header `X-Hutch-Request: 1` on a `GET` over plain HTTP; over HTTPS it needs nothing. See [Sign in with Tailscale](console.md#sign-in-with-tailscale). The API, console and previews answer to IP addresses and `localhost`. To reach them by a name, such as a Tailscale MagicDNS name, add it to `api.hosts`:

```bash
hutch config set --machine api.hosts homelab.tailnet.ts.net
```

Any other name is refused (`host_forbidden`). This stops a web page whose own name resolves to your machine (DNS rebinding) from reaching the API from your browser.

A lead behind NAT doesn't need Tailscale installed to be reached from your tailnet: `hutch machine tailnet up` makes it join as its own node and serve `/v1`, the console and previews there too. Its MagicDNS name is allowed automatically. See [Reach the lead over your tailnet](networking.md#reach-the-lead-over-your-tailnet).

Check status and mint a scoped token:

```bash
hutch api status
hutch api token create ci-runner --scopes boxes:read,boxes:write,exec,run,events --ttl 720h
```

Scopes: `admin`, `boxes:read`, `boxes:write`, `exec`, `run`, `events`, `logins`. `admin` implies every scope. A token without `admin` must have `logins` and explicitly list `credentials` to grant box logins; `logins` alone does not change the default. It also needs `logins` for what gives a box logins without listing them: a thread or run with a `provider` the box isn't granted yet (a `thread` on `POST /v1/boxes` too), and making, building or publishing an environment's template box, including the `template_box` and `publish` modes of `POST /v1/environments`. Without it they return `403` naming `logins`, and change nothing. A provider the box already has needs only `boxes:write` (a thread) or `run`, and a template box whose `credentials` setting grants no login needs only `boxes:write`. An environment's first template build starts from a box made with the machine's `credentials` setting, before it can read the repository's own. Add `--boxes <id1>,<id2>` to restrict a token to specific boxes (it can't make environments or change their templates, and even with `admin` it can't manage the machine, environments, secrets or tokens; the boxes it makes and forks get no logins, admin or not; it gets only those boxes' events, besides the machines', and no upgrade's; and an environment shows it the names of its secret files only when one of those boxes is in it), or `--env <e>` (an environment's ID, slug, or the `host/owner/repo` only it has at `/workspace`; `environment` on `POST /v1/tokens`) to restrict a token to one environment's boxes and events; an environment-scoped token cannot create boxes outside that environment, reach other environments' or scratch boxes, or call machine endpoints (`/v1/workers`, `/v1/config`, `/v1/auth`, `/v1/providers`, `/v1/models`, `/v1/agents`, `/v1/user`, `/v1/tokens`, `/v1/webhooks`).

A token or console sign-in that has expired is refused, and then deleted.

Add `--profiles <p1>,<p2>` (`profiles` on `POST /v1/tokens`) to limit a token to some [credential profiles](agents.md#credential-profiles). It's then refused with `403`, naming the profile, anything that would give a box logins from another one, however that profile was chosen: named in the request, or taken from a fork's source, the environment, its GitHub account or the default. That covers every way to make a box, dry runs, template builds, and a thread or run whose `provider` the box isn't granted yet. A box with no logins can be made whatever the list says. `hutch_list_profiles` leaves out the profiles the token can't use, and `GET /v1/models`, `GET /v1/agents` and `hutch_list_models` refuse them, the default one too when no `profile` is given. Renaming a profile renames it on the lists, and deleting one takes it off. `GET /v1/tokens` gives no `profiles` for a token that can use them all, and `[]` for one that can use none. An `admin` token can't have a list, since it can change the profiles.

### Delete previews

`DELETE /v1/boxes/{id}`, `DELETE /v1/snapshots/{name}`, `DELETE /v1/environments/{id}/templates/{version}`, and `DELETE /v1/environments/{id}` accept `?dry_run=true`. The response has `goes` (what is deleted), `lost` (work or capabilities that cannot be recovered after deletion), and `blocked` (why deletion cannot proceed, or an empty string). A real delete recalculates these effects. If there is a blocker or a loss that requires confirmation, it returns HTTP 409 with the same response. Pass `?force=true` to accept the losses. Blockers still apply.

The MCP tools `hutch_remove_box`, `hutch_remove_snapshot`, `hutch_remove_template_version`, and `hutch_remove_environment` accept `dry_run: true` and return the same preview. A refusal includes the plan in the tool error.

### Key Endpoints

- `GET /v1/health` — liveness & version (unauthenticated)
- `GET /v1/bucket` — the backup bucket and its health, never its credentials (admin). `PUT /v1/bucket` adds one (`bucket`: `name`, `region`, `endpoint`, `access_key`, `secret_key`; and `passphrase`), refused with `409` when there is one already, unless `replace` is `true`, which [changes to it](backups.md#change-or-disconnect-the-bucket); `DELETE /v1/bucket` disconnects. A change or disconnect that something is in the way of answers `409` with `blockers`, each with `kind`, `name` and `reason`. Until `hutchd` has restarted, `GET /v1/bucket` has `restarting`. After a change, `keep_old` counts what only the old bucket has a backup of. `PUT /v1/bucket/key` (`access_key`, `secret_key`) replaces the access key and `PUT /v1/bucket/passphrase` (`passphrase`) changes the recovery passphrase; both answer with the bucket, as `PUT /v1/bucket` does. `POST /v1/bucket/passphrase/check` (`passphrase`) answers `{"ok": true}` or `{"ok": false}`, one at a time (`429` for another). All need an `admin` token not limited to an environment or boxes; MCP has no bucket tools, since the bucket belongs to the machine
- `GET /v1/doctor` — machine and box diagnostics, including the lead daemon's goroutine count (admin)
- `GET /v1/openapi.json` — OpenAPI 3.1 specification (unauthenticated); lists every `/v1` route with its query parameters, request body and response schemas, and a test fails if a route is registered without an entry. The schemas are generated from the Go types the handlers read and write, so SDK generators such as `openapi-typescript` and `openapi-python-client` can build typed clients from it. Server-sent event responses name their event types in `x-events` and the data's schema in `x-event-data`
- A request that can't be done as asked is refused with `400`, naming the field, and nothing is made or changed. That covers a field the route doesn't have (the error suggests the name you probably meant, or lists the ones there are) and one that doesn't apply to what's being made: `vcpus`, `mem_mib`, `disk_bytes` or `image` for a box of an environment, `branch` for a box booted from an image, `command` with `argv`, or a terminal's `cmd` with `agent`. MCP tools refuse unknown arguments the same way.
- A box made, but not wholly, has `warnings` (a failed `on-create.sh`, an agent that wasn't installed), in the create's answer and on the box from then on: see [setup problems](boxes.md#setup-problems). `POST /v1/run` and `hutch_run_once` answer with them too. A dry run's `warnings` also say when the template lacks the agent the terminal asks for.
- `GET /v1/workers`, `GET /v1/environments`; see [Environments](#environments)
- `GET /v1/boxes`, `POST /v1/boxes`, `GET /v1/boxes/{id}`, `DELETE /v1/boxes/{id}` (see [Delete previews](#delete-previews); `pending` says what is still to be freed when its machine or the bucket is away)
- `POST /v1/boxes` takes an optional `ttl` (a duration like `"1h"` or `"2d"`, as for a token's `--ttl`). The lead removes the box when it passes, running or asleep, with its backups, as `DELETE /v1/boxes/{id}?force=true` would, so work not pushed is lost. The box's `expires` (an RFC 3339 time) says when; it survives a lead restart and handover. `hutch_create_box` takes the same `ttl`. `POST /v1/boxes/{id}/fork` and `hutch_fork_box` take `ttl` too, for the new box; a fork never takes its source's.
- `PATCH /v1/boxes/{id}` changes the box itself and answers with it; a field left out changes nothing. `ttl` sets its deletion time, counted from now, and `""` removes it, without waking the box (see [change when a box is deleted](boxes.md#change-when-a-box-is-deleted)). It needs `boxes:write`, and returns `409` for a snapshot, template box or template version, for a box still being created, and once the old time has passed. `keep_awake` (a duration like `"4h"`, `"on"`, or `""` to turn it off) [keeps the box awake](boxes.md#keep-a-box-awake), which holds its memory; setting it follows the usual wake rule for a sleeping box (`wake=1`). The box's `keep_awake` then says `on` or until when, and `asleep_why` why one was put to sleep all the same. `github` changes the [GitHub account](agents.md#github-accounts) of a box without an environment: a username, `"none"`, or `""` to follow the main account again. It never wakes the box. It needs the `logins` scope too, and is refused for a box of an environment, and for an account that can't see a repository in a running box.
- `POST /v1/boxes`, `POST /v1/run` and `POST /v1/boxes/{id}/fork` take an optional `credentials`: the logins the box is granted, like `["gh"]` (`hutch auth` lists them). Left out, a token without `admin` grants no logins, including on a fork. Explicit nonempty lists (including `["*"]` for all) require the `logins` scope; otherwise the request returns `403` naming `logins`. Admin tokens, console sessions and direct CLI RPC give by default what your `credentials` setting and the environment's allow, which is every login unless one of them narrows it (a fork keeps its source's). `[]` grants none, and with `egress: "deny"` the box then reaches no host at all, which is how to run untrusted code (see [Security](security.md#running-untrusted-code)). A fork can't be granted a login its source lacks (`400`), and can't be granted fewer than its source has, since its memory or disk may still hold them: to get a no-login fork, fork a box made with `credentials: []`. A non-admin token omitting `credentials` on a source with logins gets `403` rather than inheriting them. A token limited to some boxes is held to this too, whatever its scopes, and a nonempty list from it is `403`, as is a `thread` whose `provider` would need a grant: else it could delete its box and make it again with every login. `hutch_create_box`, `hutch_run_once` and `hutch_fork_box` take the same field.
- The server works out every [setting](configuration.md#where-they-apply) from your config and the box's environment, so send only what you choose. `autonomy` and `agent` left out of a thread or run are your `autonomy` setting and the environment's, and its `default_agent` or the credential profile's. An environment box's `idle_timeout` and `base` need no field. `POST /v1/boxes` and `POST /v1/run`, `hutch_create_box` and `hutch_run_once` answer with `withheld` when the environment's `hutch.toml` asks for more than you've [granted](configuration.md#grants) it: each entry has `key`, the `value` the box got, and `withheld`, what it didn't. A dry run has it too, with the `autonomy` and `default_agent` a terminal there would take.
- The same endpoints, `hutch_create_box`, `hutch_run_once` and `hutch_fork_box` take an optional `profile`: the [credential profile](agents.md#credential-profiles) the grants are in, and whose default agent, model and reasoning effort a `thread` runs with none given. Left out, a fork keeps its source's, an environment's box takes its environment's, else the default profile. A box takes one profile; the box's `profile` field says which.
- `POST /v1/boxes`, `POST /v1/boxes/batch` and `POST /v1/run` take an optional `github`: the [GitHub account](agents.md#github-accounts) of a box without an environment, or `"none"`. Left out, the box uses the main account, also when another becomes the main one. Naming an account needs the `logins` scope, and `credentials` that include `gh`. It's refused with `environment` and `work_from`, whose boxes use the environment's account, and with `from`, which keeps its source's. No MCP tool takes it: which of your accounts a box gets is your decision.
- `POST /v1/boxes/batch` takes `POST /v1/boxes`'s body plus `count` (1 to 20) and makes that many boxes from one source, one at a time, as one [operation](#long-operations) of kind `create_boxes` whose `progress` says how many are made. `id` is a prefix (`fix` makes `fix-1`, `fix-2`, ...); every name is checked before the first box is made. Each box is held to what a single create holds it to. A `200` lists every box in order: `{"boxes": [{"name": "fix-1", "box": {...}, "thread": {...}}, {"name": "fix-2", "error": "..."}]}`, with `thread_error` when only the terminal failed. Canceling the operation keeps the boxes made and says the rest weren't. Its `Idempotency-Key` covers the whole batch: a retry never makes a second one, and after a stop of `hutchd` half way it says which boxes were made. `dry_run` isn't taken. A token limited to some boxes or one environment can make a batch within its limits, but can't list or cancel its operation. `hutch_create_boxes` does the same.
- `POST /v1/boxes` and `POST /v1/boxes/{id}/fork` take an optional `Idempotency-Key` header (printable ASCII, at most 255 characters), so a client can retry after a timeout without making a second box. A repeat with the same key and body within 24 hours returns the first result with `Idempotent-Replayed: true`; the same key with a different body gets 422 (`code: idempotency_mismatch`). Keys belong to the token that sent them, are kept only for calls that succeeded, and survive a lead restart and handover. `hutch_create_box` and `hutch_fork_box` take the same key as `idempotency_key`.
- `GET /v1/snapshots`, `POST /v1/snapshots`, `GET /v1/snapshots/{name}`, `DELETE /v1/snapshots/{name}`; see [Snapshots](#snapshots)
- `POST /v1/boxes/{id}/wake` (succeeds for a box that's already awake), `POST /v1/boxes/{id}/sleep`
- `POST /v1/boxes/{id}/exec` — run command, returns `{exit_code, stdout, stderr, timed_out}`; see [Running commands](#running-commands)
- `GET /v1/boxes/{id}/commands/{cid}` — a detached command's status and output
- `POST /v1/run` — run a command in a new box with files copied in, then remove the box; see [Running in a throwaway box](#running-in-a-throwaway-box)
- `POST /v1/boxes/{id}/run` — headless structured agent run (JSON summary, or SSE stream with `"stream": true` / `Accept: text/event-stream`; `"model"` and `"reasoning_effort"` are as `hutch run`'s; `"provider"` names a custom provider, as `hutch run --provider`; one the box isn't granted yet needs the `logins` scope; `"attachments"` [names files](#attach-files) for the agent to read)
- `GET /v1/boxes/{id}/files?path=...`, `PUT /v1/boxes/{id}/files` — read/list/write files in `/workspace`; see [Uploading files](#uploading-files)
- `GET /v1/boxes/{id}/workspace/download?path=...` — download a `/workspace` file as `application/octet-stream` (up to 32 MiB)
- `GET /v1/boxes/{id}/threads`, `POST /v1/boxes/{id}/threads`
- `GET /v1/boxes/{id}/attach` — WebSocket PTY attach (native v4 thread or `?shell=true`, binary stdin/stdout frames + JSON `resize`/`visibility`/`exit` control frames; supports `Authorization: Bearer` or `?token=` for browsers)
- `ANY /v1/boxes/{id}/ports/{port}/{rest...}` — HTTP & WebSocket reverse-proxy to a port inside the box. Needs `boxes:write`, preview links too, since what listens there may act on a request (auto-wakes asleep boxes; strips Hutch auth tokens before forwarding; sets `X-Forwarded-Prefix`)
- `POST /v1/boxes/{id}/fork` — copy a box, running or asleep, as it is now
- `GET /v1/boxes/{id}/git/{status,diff,branches,log,stashes,...}`, `POST /v1/boxes/{id}/git/{op}`, `POST /v1/boxes/{id}/git/apply` — read a box's git state and stage, commit, branch, fetch, pull (fast-forward only) and push (never forced); also `git/worktrees`, `git/blame`, `git/compare`, `git/commits/{sha}`, `git/pr` and `git/pr-draft`; `?repo=<path>` picks one of [several repositories](#repositories-of-a-box)
- `POST /v1/boxes/{id}/repos` — [clone a repository into a running box](#repositories-of-a-box) (`exec`)
- `POST /v1/boxes/{id}/pr` — push the box's branch and open a pull request (`base`, `title`, `body`, `draft`, `repo`)
- `GET/PATCH /v1/boxes/{id}/network`, `GET /v1/boxes/{id}/ports/{port}/link`, `PATCH/DELETE /v1/boxes/{id}/threads/{n}`, `POST /v1/boxes/{id}/threads/{n}/resume`, `GET /v1/boxes/{id}/workspace/stat` — egress and inbound settings, preview links (on [the box's own address](networking.md#preview-addresses); `note` says when a box's preview moved ports), thread rename/delete/resume, and a file's size and revision. A network change to a sleeping box, or to one whose machine is offline, answers `applied: "on_wake"` and is in force before the box next runs
- `GET /v1/boxes/{id}/desktop/link` — a preview link that opens the box's desktop in a browser, for a box whose `desktop` is `true`. It's always HTTPS or `<port>.<box>.localhost`, as browsers run a desktop nowhere else; with no such address it fails with `409` and the code `needs_https`, and for a box without a desktop with `no_desktop`. See [Open a desktop](networking.md#open-a-desktop)
- `POST /v1/boxes/{id}/desktop` — [see and use the box's desktop](#use-a-desktop) (`exec`), and `GET /v1/boxes/{id}/desktop/screenshot` — a PNG of its whole screen (`boxes:read`)
- `POST /v1/boxes/{id}/desktop/install` — [add a desktop](boxes.md#add-a-desktop) to a box without one, as an [operation](#long-operations). It runs commands as root in the box, so it needs the `exec` scope. A box that has a desktop is left as it is
- `POST /v1/boxes/{id}/ports/{port}/shares`, `GET /v1/boxes/{id}/shares`, `DELETE /v1/boxes/{id}/shares/{share}` — revocable, expiring links that open one box port for anyone who has them; see [Share a port](networking.md#share-a-port)
- `/v1/environments/*` — create, change, delete, repositories, recipe, template build/publish/doctor (SSE), apply config and secret files; see [Environments](#environments). A template box that gets logins needs the `logins` scope
- `DELETE /v1/environments/{id}/templates/{version}` — remove a template version (`2` or `v2`). Requires `boxes:write` and a token without a box allowlist. The version in use is protected. Use `force=true` to remove a base version that boxes still use.
- `POST /v1/environments/{id}/templates/{version}/use` — [start new boxes from a kept version](templates.md#go-back-to-an-earlier-version) until the next publish. Requires `boxes:write` and a token without a box allowlist. The answer has the `version` now in use and, when it was built from another recipe, `recipe_differs` and the `recipe_revision` that made it (absent when none is kept). `{"restore_recipe": true}` restores that revision too, which needs an admin token not limited to one environment. The environment list and detail report `version_in_use`. MCP: `hutch_use_template_version`
- `GET /v1/user`, `GET /v1/user/file`, `GET /v1/agents`, `/v1/session` — read-only view of the synced user layer (updated from a workstation via `hutch user sync`), agent adapters and the console session. Agents include the profile's default providers and models.
- `GET /v1/providers` lists built-in and custom providers, credential status and supported agents without secrets. `POST /v1/providers` adds a custom provider; `DELETE /v1/providers/{provider}` removes one. `PUT /v1/providers/{provider}/key` adds an API key and makes it the one in use, `PUT /v1/providers/{provider}/key/active` selects another by the hint (its last four characters) and `DELETE /v1/providers/{provider}/key` removes one by `hint` or, without it, the one in use; each provider lists its keys by hint, and `POST /v1/providers/{provider}/oauth` starts a sign-in. Complete or cancel the session through `/v1/auth/oauth/{id}` and `/v1/auth/oauth/{id}/complete`. `PUT /v1/providers/{provider}/sign-ins/active` selects an account, and `DELETE /v1/providers/{provider}/sign-ins` removes one. `PUT /v1/agents/{agent}/provider` sets the agent's default provider and accepts `credential` (`sign-in` or `key`). These operations require `admin` and accept a profile.
- `reasoning_effort` goes beside `model` in the `thread` of `POST /v1/boxes` (and its dry run), `POST /v1/boxes/{id}/threads` and `POST /v1/boxes/{id}/run`. A profile saves one per agent in `reasoning_efforts`, and `GET /v1/models` gives each model's `reasoning_efforts` by agent; none listed means unknown. A level the model is known not to take is a `400` before anything starts (see [reasoning effort](agents.md#reasoning-effort)).
- `/v1/credential-profiles` lists and creates profiles (`copy_from` copies keys, custom providers and defaults, never OAuth sign-ins); `PATCH`/`DELETE /v1/credential-profiles/{name}` updates or deletes one, and `POST /v1/credential-profiles/{name}/default` makes it the default. `PATCH /v1/environments/{id}` with `profile` changes an environment's profile; `PUT /v1/boxes/{id}/profile` moves a box. MCP lists profiles but cannot change them.
- `GET /v1/github/repos`, `GET /v1/github/branches?repo=...` — what to pick before an environment exists (`boxes:read`): every account's repositories, each with its `account` and the environments that have it (`used_by`), and a repository's branches, the default first, and its tags
- `/v1/github/accounts` — list [GitHub accounts](agents.md#github-accounts), or sign in to one with a `token`. `POST /v1/github/oauth` signs in with a code instead, and its finished entry names the `account` and the environments it `linked`. `PATCH`/`DELETE /v1/github/accounts/{login}` set its `git_name` and `git_email`, or sign out; `POST .../{login}/main` makes it the main one. `POST /v1/environments` takes `github`, the main account without it, and refuses one that can't see every repository, naming those that can; `github_note` says when it can't push to one; `PATCH /v1/environments/{id}` changes it, an empty `github` leaving the environment without one, and refuses an account that can't see its repositories; `GET /v1/environments/{id}/github` says what each account can do with them: `push`, `read`, `none` or `unknown`, and with `read` or `none` names the `repos` it can't push to or can't see (all `admin`). Environments and boxes report theirs as `github`, in MCP's box tools too; no MCP tool changes accounts
- `/v1/workers/*`, `GET /v1/config/explain`, `POST /v1/config/validate` — enroll, drain, undrain and remove machines, hand the lead to one (`POST /v1/workers/{id}/lead`); inspect effective settings and their source layers (`?environment=...&machine=...`); check a config document (`admin`). Each setting of `explain` has a `schema`: its description, type, limits, default, layers and section, and whether it is internal or applies only after a restart. One that is set nowhere and has no default has a `null` `value`
- `PUT` and `DELETE /v1/config/user/{key}` and `/v1/config/machine/{key}` — set or remove one setting, keeping the file's comments; `PUT` takes `{"value": "..."}` as `hutch config set` writes it, and `?on=<machine>` changes one machine's own config (`admin`)
- `GET/POST/DELETE /v1/tailnet` — the lead's own Tailscale node: its state and console URL, joining (with `auth_key`, or without one by approving the returned `auth_url`; `control_url` for Headscale), and leaving (`admin`, never environment-scoped). The auth key is stored sealed and never returned
- `GET /v1/events` — SSE stream of box/thread/worker updates, an `operation` event each time a long operation starts or ends, and a `finished` event each time an agent's task ends: it ended a turn and the verify loop, if it checked the turn, settled, or it exited. `finished` carries the `thread` and `finished: {"verify": "passed" | "failed" | "pending" | "none", "attempts": n}`, where `pending` is CI still running at `verify.ci_timeout`, `none` is nothing checked, and `attempts` counts the times the checks ran
- `GET /v1/operations`, `GET /v1/operations/{id}`, `POST /v1/operations/{id}/cancel` — long box operations; see [Long operations](#long-operations)
- `GET/POST /v1/tokens`, `DELETE /v1/tokens/{id}` — API keys (`admin` scope). Revoking one also ends the console sessions signed in with it
- `GET /v1/sessions`, `DELETE /v1/sessions/{id}`, `DELETE /v1/sessions` — the browsers signed in to the console, on its [Access page](console.md#access): list them, sign out one, or all of them (`admin`, never environment-scoped; not offered over MCP). `POST /v1/session` with a pasted key makes a session with the key's limits, and one with a `hutch web` code from a caller `api.tailscale_allow` lets in makes none
- `GET/POST /v1/webhooks`, `DELETE /v1/webhooks/{id}`, `POST /v1/webhooks/{id}/test` — endpoints the lead sends events to; see [Webhooks](#webhooks)
- `POST /v1/notify/test` — send a test notification: runs `notify.command` when it's set, and sends a Web Push to every subscribed device. The result has the command's `exit_code`, `stdout` and `stderr` (`command: false` when it isn't set) and `push: {devices, sent, dropped, errors}`. Answers 400 when there's neither (`admin`, never environment-scoped)
- `GET /v1/push`, `POST /v1/push/devices`, `DELETE /v1/push/devices/{id}` — Web Push: the machine's VAPID public key and the subscribed devices, subscribing a browser's `PushSubscription` (its `toJSON()`, plus a `name`), and unsubscribing. Attention and finished alerts go to every device. A device's keys and endpoint are stored sealed and never returned. The endpoint must be a public `https` URL. A device is dropped when its push service answers 404 or 410 (`admin`, never environment-scoped). See [Notifications on your phone](console.md#notifications-on-your-phone)
- `POST /mcp` — authenticated Streamable HTTP MCP endpoint (enforces token scopes & box allowlists)

### Environments

An environment is what templates are built for and boxes start from: its repositories, recipe, secret files and settings. It has a permanent `id` (`env_` and 12 hex digits) and a `slug`, which names its boxes (`<slug>-template`). `{id}` in a route takes either, or the `host/owner/repo` at `/workspace` when only one environment has it (`409`, naming their slugs, when several do). Boxes and templates carry the ID as `environment`.

- `GET /v1/environments` lists them; `GET /v1/environments/{id}` reads one with its templates and boxes, and says whether it has [drifted](templates.md#after-a-change-to-an-environment).
- `POST /v1/environments` creates one (`boxes:write`): `slug`, `name`, `repos`, `recipe` (path to content), `refs` (by repository path), `isolated`, `github`, `profile`, and `mode`: `register` (the default), `template_box` or `publish`. Without a `slug` or `name`, it takes the repository's name, and a repository that already has an environment is a `409`: give a name or slug to add a second.
- `PATCH /v1/environments/{id}` changes `name`, `slug` (refused while it has boxes or snapshots), `isolated`, `github` or `profile`; `DELETE` stops what runs in it and removes it, refused while it has boxes or snapshots (both `admin`).
- `repos` is a list of `{"repo": "host/owner/name", "path": ".", "ref": ""}`, empty for none. `PUT /v1/environments/{id}/repos` replaces it, `POST` adds one (without a `path`: `.` when there is none, else a directory named after it) and `DELETE ?path=` removes one (all `admin`). See [repositories](templates.md#repositories).
- The [recipe](templates.md#the-recipe) (`admin`): `GET /v1/environments/{id}/recipe` gives its newest `revision` and `files`. `GET`, `PUT` and `DELETE /v1/environments/{id}/recipe/file` (`?path=` for `GET` and `DELETE`, `path` in the body of `PUT`) read, save and delete one file; `GET` takes a `revision` too. A save sends the `sha` the file was read with, and is a `409` if it changed since.
- `GET /v1/environments/{id}/recipe/revisions` lists its revisions, and `POST .../recipe/restore` with a `revision` uses one again (`admin`).
- `POST /v1/environments/{id}/recipe/import` (`admin`) copies files into the recipe: from `repo`'s `.hutch/` folder on GitHub at `ref`, from the template box (`template_box`), or from `contents`, path to base64. `paths` picks some of them. `preview` says which are `new`, `changed` or `same` and saves nothing.
- `POST /v1/environments/{id}/template-box`, `/template-build`, `/template-publish` (`boxes:write`) and `/doctor` (`admin`) take `ref` or `refs` by path. Each also takes `vcpus`, `mem_mib`, `disk_gb` and `image` for that build alone, which `/template-box` refuses when the box is there already, and `/template-publish` when it publishes what's in the box. `POST /v1/environments` with those four saves them in the environment's `hutch.toml`.
- `POST /v1/environments/{id}/apply-config` (`admin`) updates running boxes; `boxes` names which, else every one with older config.
- `GET`, `PUT /v1/environments/{id}/secrets` and `POST`, `DELETE .../secrets/file` (`admin`).

### Repositories of a box

On a box with several repositories, every `git` route and `POST /v1/boxes/{id}/pr` take `?repo=<path>`. Without it they act on the repository at `/workspace`, else the first. `git/status` lists the box's checkouts in `repos`: the one at `/workspace`, its environment's, and any other clone one directory below `/workspace`, at most 50. Git worktrees and submodules aren't listed.

`POST /v1/boxes/{id}/repos` with `repo`, and optionally `path` and `ref`, [adds one to a running box](git.md#add-a-repository-to-a-box). It needs the `exec` scope, as Git operations do, and answers with the `repo` added and its `path`. `add_to_environment` adds it to the box's environment too, and needs an `admin` token that isn't limited to boxes or an environment. `github` gives a box without an environment that [GitHub account](agents.md#github-accounts), or `"none"`, and clones as it; it needs the `logins` scope, and if the repository can't be added the box's account is as it was. It is a [long operation](#long-operations).

### Snapshots

A [snapshot](boxes.md#snapshots) is a copy of a box, kept under a name until it's deleted.

- `POST /v1/snapshots` with `box` and `name` saves one, and takes an `Idempotency-Key` as creating a box does. It answers when the snapshot is on the machine's disk.
- `GET /v1/snapshots` lists them, limited by `box` or `environment`, and `GET /v1/snapshots/{name}` gets one: `name`, `box` (the one it was saved from), `environment`, `created`, `size_bytes`, `vcpus`, `mem_mib`, `machine` and `in_bucket`. `GET /v1/boxes` doesn't list them, and the routes of a box refuse one with a `409`.
- `DELETE /v1/snapshots/{name}` deletes one, and answers as deleting a box does.
- Start a box from one with its name as `from` in `POST /v1/boxes` or `POST /v1/run`, or with `POST /v1/boxes/{name}/fork`. A box never has another's name, so a name always means one of the two.

Saving needs what forking the box needs: `boxes:write`, and for a box with logins, the `logins` scope and its credential profile. To a token, a snapshot's name is a box's: one restricted to boxes saves, sees and deletes only the names it lists, and one restricted to an environment only that environment's. A token restricted to boxes can't start a box from an environment's snapshot, since the new box gets the environment's secret files as they are now.

### Long operations

A move, a resize, adding a repository or a desktop to a box, a template build or publish, an environment's setup, creating or forking a box and saving a snapshot run on `hutchd`'s own lifetime, not their caller's: a closed tab, a dropped connection or Ctrl-C stops following the operation, and it carries on. Each is recorded with an `id`, its `kind`, its `box` if it has one, its `state` (`running`, `done`, `failed`, `canceled`, or `interrupted` when `hutchd` stopped before it finished), `started`, `ended`, `error`, and its `result` once done. A batch of boxes (`create_boxes`) has `progress` while it runs, and a `result` when canceled too.

- A streamed operation's first event is `{"type":"operation","id":"op-..."}`, then `log` events, then `done` or `error`. A JSON response has the same `id` in its `operation` field.
- A call waits for its operation unless it asks not to; see [Starting without waiting](#starting-without-waiting).
- `GET /v1/operations` lists the running ones, or with `?all=1` the ended ones still kept too. They're kept for 24 hours. An environment's template work (setup, template box, build, publish, doctor) is kept by number instead, the newest 20 per environment; `?environment=<id>` lists only that. `GET /v1/operations/{id}` reads one. With `Accept: text/event-stream` it follows one again: the last 256 KiB of its output, then what it prints, then `done` with its result or `error`. Each `log` event has the time (`at`) it was printed. An environment's template work keeps its output across a `hutchd` restart, sealed in the database with the user key; other operations' output is lost then.
- `POST /v1/operations/{id}/cancel` cancels a running one through its own cancel path, as the stop does, and answers with it once it has stopped (409 if it isn't running).
- Reading needs `boxes:read` and cancelling `boxes:write`. A token restricted to boxes or an environment sees the operations it started and those on what it can reach.
- `hutchd` stopping (a restart, `hutch machine upgrade`) refuses new operations with 503 `unavailable` ("hutchd is restarting; try again in a moment"), waits up to 5 minutes for the running ones, then cancels the rest and gives them 30 seconds to stop. `hutch machine upgrade` waits for running operations first.
- The CLI has `hutch operations`, `hutch operations --env <environment>`, `hutch operations <id>` (`--log` for its output) and `hutch operations cancel <id>`; MCP has `hutch_list_operations` and `hutch_get_operation`.

#### Starting without waiting

- **`/v1`**: send `Prefer: respond-async` (RFC 7240) to any route that runs an operation. It answers `202` with `{"operation": "op-..."}` (and `environment` when it registered one) and `Preference-Applied: respond-async`. Follow it with `GET /v1/operations/{id}`: once done, its `result` is what the waiting call would have answered, including a box's `thread_error` and `withheld`.
- **MCP**: `wait: false` on `hutch_create_box`, `hutch_create_boxes`, `hutch_fork_box` and `hutch_save_snapshot`, then `hutch_get_operation`. The other tools that run an operation never wait.
- **CLI**: `--detach` on `hutch new`, `fork`, `move`, `resize`, `snapshot save`, `template build` and `template publish` prints the operation's ID alone on stdout and exits once it has begun. Follow it with `hutch operations <id> --log`.

```bash
curl -sX POST $HUTCH_API_URL/v1/boxes -H "Authorization: Bearer $HUTCH_API_TOKEN" \
  -H "Prefer: respond-async" -d '{"environment": "web"}'
# {"operation": "op-9f2c..."}
```

A create, fork, batch or snapshot is refused at once, with the status a waiting call gets, for anything found before the box has its place on a machine: a missing scope, a bad or taken name, no template, no machine big enough. A batch checks every name before the first box; what fails one box is in the result, as when waiting. What fails later fails the operation. Resizes, moves and template work check the request, the token, and that the box or environment exists before they answer; the rest, such as a move's target machine, fails the operation.

With an `Idempotency-Key`, a repeat while the work runs answers with the same operation. After it succeeded, a repeat answers with a new operation that is already done, with the first call's result and `Idempotent-Replayed: true`. After it failed, a repeat tries again. Either way only one box is made.

### Running commands

`POST /v1/boxes/{id}/exec` takes `command` (run with `sh -lc`) or `argv`, plus:

- `dir` and `user` (default `dev`).
- `timeout`: seconds, default **300**, at most **3600**. When it passes, the command and every process it started are killed, except one already detached from it (such as a server whose parent has exited), and the response has `"timed_out": true` and `exit_code` 124 (as `timeout(1)`), with the output so far. A value outside 1–3600 is `invalid`. Waking an asleep box doesn't count against it.
- `env`: a map of variables set for this command only.
- `stdin`: a string sent as the command's input.
- `detach`: `true` returns `202` with a command at once, instead of holding the request.

`env` and `stdin` reach the process and nothing else: they are not stored, put in an event, or logged, and a detached command keeps neither. Anything the command prints is output like any other.

```bash
curl -sX POST $HUTCH_API_URL/v1/boxes/misty-owl/exec -H "Authorization: Bearer $HUTCH_API_TOKEN" \
  -d '{"command": "make test", "env": {"CI": "1"}, "timeout": 600, "detach": true}'
# {"id": "cmd_9f2c...", "box": "misty-owl", "status": "running", ...}
curl -s $HUTCH_API_URL/v1/boxes/misty-owl/commands/cmd_9f2c... -H "Authorization: Bearer $HUTCH_API_TOKEN"
```

`GET /v1/boxes/{id}/commands/{cid}` returns `status` (`running`, `exited`, `timed_out`, or `failed` with `error`), `exit_code`, `stdout`, `stderr`, `started` and `finished`. It needs the `exec` scope on the box and works after the command ends. Each output stream keeps its **first 1 MiB**; `truncated` is `true` once more was dropped. A command carries on through a save or a sleep of its box, and shows `failed` if the box cold boots; see [what a save or a sleep does to a command](boxes.md#what-a-save-or-a-sleep-does-to-a-command). hutchd keeps detached commands in memory: the newest 256 are kept, at most 64 run at once (`conflict` beyond that), and a restart loses them. A detached command has the same timeout default and maximum as any other, so pass `timeout` for a job that runs longer than 5 minutes.

`hutch exec <box> --timeout 30s -e KEY=VALUE -- cmd` and `--detach` do the same from the CLI (piped input is the stdin; `hutch exec` has no default timeout and no maximum); `hutch command <box> <id>` reads a detached command. The console's "Run a command" drawer has timeout, environment and detach fields, and lists the detached runs it started so a reopened drawer shows their output.

### Running in a throwaway box

`POST /v1/run` does in one call what `POST /v1/boxes`, a file upload, `exec` and `DELETE` do in four: it creates a box, copies files into `/workspace`, runs the command there and removes the box. It needs the `boxes:write` and `exec` scopes. It takes:

- `command` (run with `sh -lc`) or `argv`, with `dir` (a folder under `/workspace`, the default), `env` and `timeout` as for `exec`. The command runs as `dev`.
- `archive`: a tar or gzipped tar, base64 in the JSON, unpacked into `/workspace`.
- `files`: text files by path under `/workspace`, written after the archive.
- `keep`: `true` leaves the box; the response names it either way.
- The box to make: `from` (copy a box) or `image`, `vcpus`, `mem_mib`, `disk_bytes`, `worker`, `egress`, `domains` and `credentials`. An image other than the default one boots at your `size.cpu` and `size.memory` (4 vCPU and 8 GB if you set none) and a 50 GB disk unless you name a size. Without `from` or `image` it is a fork of the machine's default template. The template is 2 vCPU and 4 GB (smaller on a small machine), and the box has that size unless you name another or set `size.cpu` or `size.memory` in your config; a box asked at another size is placed, and reserves memory, at that size, but the template's saved memory only restores at its own size, so it forks, then sleeps and cold boots at the size you asked for. That adds a boot's time to the first start; ask for the template's size to skip it.

The response is `{box, kept, exit_code, stdout, stderr, timed_out}`. The box is removed when the command ends, times out or the caller disconnects. As a backstop it is created with a `ttl` of the timeout plus 15 minutes, so the lead removes it even if hutchd restarts mid-run. The request is at most 16 MiB of JSON, so keep the archive under about 12 MiB; for a bigger folder use `hutch run --push`, which streams.

```bash
curl -sX POST $HUTCH_API_URL/v1/run -H "Authorization: Bearer $HUTCH_API_TOKEN" \
  -d "{\"command\": \"make test\", \"archive\": \"$(git archive HEAD | base64 -w0)\"}"
# {"box": "quiet-fox", "kept": false, "exit_code": 0, "stdout": "...", "stderr": "", "timed_out": false}
```

`hutch_run_once` is the MCP tool. From the CLI, `hutch run --push <dir> -- <command>` creates the box, streams a tar of the folder in (in a Git checkout, the files `.gitignore` keeps; elsewhere everything but `.git`), streams the command's output, exits with its exit code and removes the box, on Ctrl-C too. It has no timeout; `--keep` leaves the box.

### Uploading files

`PUT /v1/boxes/{id}/files` writes a file anywhere in the box. Send JSON, `{"path": "notes.txt", "content": "text"}`, for text. For anything else, send the file's bytes as the body with `Content-Type: application/octet-stream` and the path in the query:

```bash
curl -X PUT -H "Authorization: Bearer $HUTCH_API_TOKEN" -H "Content-Type: application/octet-stream" \
  --data-binary @data.tar.gz "http://127.0.0.1:7420/v1/boxes/misty-owl/files?path=data/data.tar.gz"
```

A relative path is under `/workspace`; missing folders are created and an existing file is replaced. `PUT /v1/boxes/{id}/workspace/file` (the console's editor route) takes the same raw body, with `path`, `base_revision` and `overwrite` as query parameters; without `overwrite=1` it refuses to replace an existing file (`409`). A raw upload may be up to 32 MiB, the same as a download; a larger body is refused with `413` (`too_large`) and nothing is written. The JSON form stops at 16 MiB, and the workspace route's JSON form at 8 MiB. `hutch cp` has no limit.

### Webhooks

A webhook sends box events to a URL, for a service that can't hold `/v1/events` open. Each delivery is a `POST` whose body is one line of `hutch events --json` (`"v": 1`), with these headers:

- `Hutch-Event`: the event it is: `created`, `asleep`, `awake`, `removed` (a box), `failed` (a box failed or crashed), `attention` or `finished`; `test` from a test.
- `Hutch-Delivery`: an ID, the same on each retry of a delivery.
- `Hutch-Signature`: `t=<unix time>,v1=<hex HMAC-SHA256 of t + "." + body>`, keyed with the endpoint's secret.

`POST /v1/webhooks` takes `url`, `events` (default: all) and `secret` (default: a new one), and returns the endpoint with its `secret`, the only time it's shown; the lead keeps it sealed. `GET /v1/webhooks` lists the endpoints with their last delivery attempt (`last_at`, `last_status`, `last_error`); `POST /v1/webhooks/{id}/test` sends a `test` event now, once, and returns how it went. These routes need an `admin` token without a box allowlist, since an endpoint gets every box's events. The CLI is `hutch webhook add|ls|rm|test`, and the console's Webhooks page lists them. MCP doesn't manage webhooks: like tokens, they're the operator's setup, not an agent's tool.

Deliveries are sent as events happen and never hold them up. One that doesn't get a `2xx` answer within 10 seconds is tried again, 5 times in all over about 7 minutes, then given up on. They're queued in memory: a `hutchd` restart drops those still waiting, and events while it's down aren't sent. Deliveries can arrive out of order; use `time`.

Check the signature against the raw body, and refuse old timestamps so a captured delivery can't be replayed. A receiver in Python:

```python
import hashlib, hmac, os, time
from http.server import BaseHTTPRequestHandler, HTTPServer

SECRET = os.environ["HUTCH_WEBHOOK_SECRET"].encode()

def verify(header: str, body: bytes, tolerance: int = 300) -> bool:
    parts = dict(p.split("=", 1) for p in header.split(",") if "=" in p)
    t, sig = parts.get("t", ""), parts.get("v1", "")
    if not t.isdigit() or abs(time.time() - int(t)) > tolerance:
        return False
    want = hmac.new(SECRET, t.encode() + b"." + body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(want, sig)

class Receiver(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        ok = verify(self.headers.get("Hutch-Signature", ""), body)
        print(self.headers.get("Hutch-Event"), "verified" if ok else "REJECTED", body.decode(), flush=True)
        self.send_response(204 if ok else 401)
        self.end_headers()

HTTPServer(("0.0.0.0", 8080), Receiver).serve_forever()
```

```bash
hutch webhook add http://receiver.example:8080/ --events created,removed,finished
```

### Errors

Every error is JSON, `{"error": "<message>", "code": "<code>"}`. The code names the status (`invalid`, `unauthorized`, `forbidden`, `not_found`, `conflict`, `too_large`, `rate_limited`, `unavailable`, `internal`), or is more specific where a client can act on it: `box_asleep`, `inbound_locked`, `no_desktop`, `needs_https`, `thread_exited`, `not_an_agent`, `git_failed`, `stale`, `origin_forbidden`, `host_forbidden`, `repository_unreachable` (`409`: a box's repository refused Hutch for want of a login, or the box's [network keeps it from being fetched](networking.md#git-in-a-limited-box)).

### Domain-Restricted Egress (`network.egress = "allowlist"`)

Set `network.egress = "allowlist"` and `network.domains = ["proxy.golang.org", "*.npmjs.org"]` in config (or pass `"egress": "allowlist", "domains": [...]` to `POST /v1/boxes` or `hutch_create_box`):
- The box's netns firewall drops all direct outbound `FORWARD` traffic (other than explicit `network.allow` targets), preventing raw TCP/UDP/IP bypasses.
- The box's `keys.Proxy` permits `CONNECT` only to `network.domains` (and subdomains), hosts belonging to logins granted to the box, and explicit `network.allow` targets — returning `403 Forbidden` for everything else.

### A new box's network

The server works it out, however the box is made. A box of an environment gets what the environment's `hutch.toml` asks for, as far as your settings and [grants](configuration.md#grants) allow, else your settings'; an isolated environment's is `deny` unless its file says otherwise. A request's `egress` or `domains` changes that: any token may ask for a stricter policy, and only `admin` for a looser one (`403` otherwise). `PATCH /v1/boxes/{id}/network` follows the same rule, against the policy the box has. `domains` without the `allowlist` mode is refused, since it would limit nothing. For copies, see [what a new box gets](how-boxes-are-made.md).

---

## 2. Headless Agent Execution (No Terminal)

Run Claude Code, Codex, or OpenCode inside a box without a terminal:

```bash
# Stream readable text + tool calls
hutch run misty-owl "run go test ./... and fix any failures"

# Emit normalized JSONL events (for scripts / ADEs)
hutch run misty-owl "summarize git diff" --json

# Resume a previous session headlessly (or interactively later via hutch attach)
hutch run misty-owl "now open a PR" --resume <session-id>

# Attach a screenshot and a log
hutch run misty-owl "fix this" --attach shot.png --attach app.log
```

Every run is kept with its events, however it was started, until its box is removed: the newest 100 of each box, up to 1 MiB of events each, with a tool's input and output cut at 16 KiB. `truncated` says when something was dropped. The prompts and events are encrypted in the lead's database. A run that continues another's session has the same `conversation`.

- `GET /v1/boxes/{id}/runs` lists them, newest first; the box may be asleep. `GET /v1/boxes/{id}/runs/{run}` has one with its events, or follows it with `Accept: text/event-stream`. `POST /v1/boxes/{id}/runs/{run}/stop` ends one and the commands it is running. All three need the `run` scope.
- A run ends when its caller goes away. With `"detach": true`, `POST /v1/boxes/{id}/run` returns `202` and the run at once, and it goes on by itself. A hutchd restart ends the runs under way; they are kept as `failed`.
- The CLI has `hutch run --detach`, `hutch runs <box>`, `hutch runs <box> <run>` to read or follow one, and `--stop`. MCP has `detach` on `hutch_run_agent`, `hutch_list_runs`, `hutch_get_run` and `hutch_stop_run`.

### Attach files

`attachments` on `POST /v1/boxes/{id}/run` and on `hutch_run_agent` is a list of up to 10 paths of files in the box. Write them there first, with [`PUT /v1/boxes/{id}/files`](#uploading-files) or `hutch_write_file`. The agent's prompt then ends with the paths and asks it to read them; the run keeps the prompt as you sent it, and its `attachments`. A path that isn't in the box, or isn't a file, is refused with `400` before the agent starts. Checking them wakes a sleeping box.

`hutch run --attach` and the console upload the files themselves, up to 32 MiB each, to a folder of their own under `/home/dev/.hutch/attachments`, outside your repository. They stay until the box is deleted, so that a resumed session can read them again. You can delete them sooner.

Built-in adapters declare `headless`, `headless_resume`, and `headless_format`:
- **Antigravity CLI:** `agy --output-format json --print=<prompt>` (`agy-json`)
- **Claude Code:** `claude -p --output-format stream-json --verbose` (`claude-stream-json`)
- **Codex:** `codex exec --json` (`codex-jsonl`)
- **OpenCode:** `opencode run --format json` (`opencode-json`)
- **pi:** `pi --mode json` (`pi-json`)

Normalized event types: `session`, `text`, `thinking`, `tool_use`, `tool_result`, `result`, `error`, `stderr`, `exit`.

---

## Use a desktop

An agent or a script outside a box can use its [desktop](templates.md#a-desktop) as [an agent in it does](agents.md#the-desktop-server). `POST /v1/boxes/{id}/desktop` passes a call to [CUA's driver](https://github.com/trycua/cua/tree/main/libs/cua-driver) 0.91.1 in the box, and returns its answer as it is: `tool` is `apps` or `computer`, and `arguments` are the driver's own. MCP's tool is `hutch_desktop`.

```bash
desktop() { curl -s "$HUTCH_URL/v1/boxes/my-box/desktop" -H "Authorization: Bearer $HUTCH_TOKEN" -d "$1"; }
desktop '{"tool": "apps"}'                                   # the programs with a window
desktop '{"tool": "apps", "arguments": {"select": 1981}}'    # choose one, by its pid
desktop '{"tool": "computer"}'                               # its picture, its controls and a view
desktop '{"tool": "computer", "session": "897d683b5cd8d293", "arguments":
  {"view": 1, "actions": [{"click": {"row": 2}}, {"insert": "hello"}, {"shortcut": "save"}]}}'
```

The answer has `content`, a list of texts (`{"type": "text", "text"}`) and pictures (`{"type": "image", "data", "mimeType"}`, in base64, PNG or JPEG), `is_error` when the driver refused or an action failed, and the `session`.

- **Actions need the last view.** Each answer of `computer` names a view (`Current view 1`). Send its number, and the `session` it came with, along with the actions. On any other view nothing is sent to the desktop: the answer has `is_error`, or is a `409` when the session has ended. Look again then.
- **A session** is one run of the driver. It ends 10 minutes after its last call, when the box sleeps, when `hutchd` restarts, or when a call fails. The next call starts another, in which you choose the program again.
- **Callers outside share one session per box** and take turns. Once another has looked or acted, your view is no longer the last. Agents in the box have sessions of their own: they and you don't end each other's views, though you all share one screen, pointer and keyboard.
- **A person goes first.** While someone uses the pointer or keyboard in the desktop's page, and for 5 seconds after, a call that would act has `is_error` and a text that someone is using the desktop. Nothing was done: wait, look again, and go on.
- **A dialog may take no keys.** When a GTK program's dialog, such as Save As, was opened by `row`, `name` or `menu`, the driver refuses to type in it (`app_running_element_action`), and waiting doesn't help. The answer says how to go on: click its Cancel by `point`, then open it with a shortcut, or by clicking the menu and its item by `point`.
- **A call is use of the box**, which wakes it and keeps it awake like any other. One that takes over a minute is stopped and answers `503`, and its actions may be done in part.
- **It needs the `exec` scope**, since typing on a desktop can open a terminal.

`GET /v1/boxes/{id}/desktop/screenshot` is the whole screen as a PNG, and `max_size` limits its longer side, in pixels. It needs `boxes:read`, never wakes the box (`409` with `box_asleep`), and isn't use of it: a page can ask every few seconds and the box still goes to sleep. From the CLI, `hutch desktop <box> --screenshot <file>`.

What's on the screen is untrusted: a web page or a document can hold text written to [instruct the agent that reads it](security.md#the-desktop). Hutch keeps neither the pictures nor the texts.

## 3. MCP Server (`hutch mcp`)

`hutch mcp` runs a standard JSON-RPC 2.0 MCP server (`protocolVersion: 2025-03-26`) exposing 58 tools (`hutch_list_environments`, `hutch_get_environment`, `hutch_create_environment`, `hutch_update_environment_repos`, `hutch_apply_environment_config`, `hutch_list_machines`, `hutch_list_models`, `hutch_list_profiles`, `hutch_list_providers`, `hutch_list_mcp_sign_ins`, `hutch_list_mcp_servers`, `hutch_drain_machine`, `hutch_undrain_machine`, `hutch_list_boxes`, `hutch_get_box`, `hutch_list_operations`, `hutch_get_operation`, `hutch_create_box`, `hutch_create_boxes`, `hutch_exec`, `hutch_run_once`, `hutch_get_command`, `hutch_run_agent`, `hutch_read_file`, `hutch_write_file`, `hutch_git_diff`, `hutch_wake_box`, `hutch_sleep_box`, `hutch_remove_box`, `hutch_save_snapshot`, `hutch_list_snapshots`, `hutch_remove_snapshot`, `hutch_use_template_version`, `hutch_remove_template_version`, `hutch_read_recipe_file`, `hutch_write_recipe_file`, `hutch_import_recipe`, `hutch_restore_recipe`, `hutch_fork_box`, `hutch_wait`, `hutch_update_environment`, `hutch_remove_environment`, `hutch_environment_secrets`, `hutch_recipe_files`, `hutch_template`, `hutch_resize_box`, `hutch_move_box`, `hutch_update_box`, `hutch_box_network`, `hutch_box_ports`, `hutch_desktop`, `hutch_terminal`, `hutch_git`, `hutch_add_repo`, `hutch_cancel_operation`) and resources (`hutch://boxes`, `hutch://boxes/{id}`).

Every tool but `hutch_wait`, `hutch_git_diff` and `hutch_list_profiles` is a `/v1` route: the route answers the call, so a token is refused what the route refuses, with the route's words, and the answer is the route's. Some answers are cut to keep an agent's context small: the box tools give a box's name, state, place, size, branch, unsaved work, expiry, keep-awake setting and warnings, not the route's whole record; `hutch_run_agent` leaves out the run's `events` and `usage`; and `hutch_list_machines` is described below. A list is also in `structuredContent`, under its name. A tool whose route starts long work returns an `operation` to follow with `hutch_get_operation`; `hutch_create_box`, `hutch_create_boxes`, `hutch_fork_box` and `hutch_save_snapshot` wait for the result instead.

- `hutch_list_environments` and `hutch_get_environment` read [environments](#environments); `hutch_create_environment` makes one, `hutch_update_environment_repos` changes its repositories, `hutch_read_recipe_file`, `hutch_write_recipe_file`, `hutch_import_recipe` and `hutch_restore_recipe` work with its recipe, and `hutch_apply_environment_config` updates its running boxes.
- `hutch_list_machines` requires `boxes:read` and excludes removed machines. Each entry gives the ID, name, online, lead and draining flags, runtime, CPU count, free memory in MiB and free disk in bytes. Free memory estimates capacity from awake boxes' reservations, using reported usage for gVisor when available. Placement also applies the machine’s configured limits. Pass the name of an online, non-draining machine with a compatible runtime and sufficient capacity as `worker` to `hutch_fork_box`.
- `hutch_list_profiles` requires `boxes:read` and returns the credential profiles a box can take: each one's name, whether it's the default, and its default agent, models and reasoning efforts. It doesn't say which logins a profile has.
- `hutch_list_providers` requires `admin` and lists provider status (including custom `protocol: http` APIs) and usable agents without returning credentials.
- `hutch_list_models` requires `boxes:read` and returns what `GET /v1/models` does: for each provider, its `models` with the `agents` that can run each, the `reasoning_efforts` each agent takes it at, and `source`, where the list came from (`agent`, `catalog`, `provider` or `adapter`, with a `note` saying why). The machine fetches a provider's list with the sealed key; only model IDs come back. See [which models](agents.md#which-models).
- `hutch_drain_machine` and `hutch_undrain_machine` require `admin` and take a machine `id`. Draining stops new placements. Undraining allows them again.
- `hutch_list_operations` (`all` includes those that ended in the last 24 hours) and `hutch_get_operation` (`id`) require `boxes:read` and read long operations, as `GET /v1/operations` does.
- `hutch_create_box` takes the same fields as `POST /v1/boxes`: `id`, `environment`, `image`, `branch`, `worker`, `vcpus`, `mem_mib`, `disk_bytes`, `from` (copy a box, running or asleep, as `hutch_fork_box` does, or start from a snapshot), `work_from` with `from_worktree` (start with a box's Git work), `profile`, `ttl`, `idempotency_key`, `egress` (`open`, `allowlist` or `deny`) with `domains`, `credentials` (the logins to grant; `[]` grants none), and `thread`, a terminal to start once the box exists: `{"agent": "codex", "prompt": "...", "model": "...", "reasoning_effort": "...", "provider": "..."}` or `{"cmd": "..."}` (`cmd` can't be combined with the others). It returns the box and the started `thread`; if the terminal fails to start, the box stays and `thread_error` says why. `dry_run: true` (with an `environment`) returns the placement plan and creates nothing.
- `hutch_create_boxes` takes `hutch_create_box`'s fields, without `dry_run`, plus `count`: see `POST /v1/boxes/batch` above.
- Every tool that acts on a box takes it as `box`.
- `hutch_exec` takes `env`, `stdin`, `timeout` (default 300, at most 3600 seconds) and `detach`, as `POST /v1/boxes/{id}/exec` does, and returns `timed_out`. A detached run returns a command; `hutch_get_command` (`box`, `id`) reads its status and output.
- `hutch_run_once` runs a command in a new box and removes it, as `POST /v1/run` does: `command` or `argv`, `files` (text by path under `/workspace`), `dir`, `env`, `timeout`, `from` or `image`, `egress` with `domains`, `credentials`, `profile`, and `keep`. It returns `box`, `kept`, `exit_code`, `stdout`, `stderr` and `timed_out`.
- `hutch_write_file` takes `content` as text, or as base64 with `"encoding": "base64"` to write binary files. The MCP request body is JSON, so keep base64 content under about 12 MiB; `PUT /v1/boxes/{id}/files` with a raw body goes up to 32 MiB. It returns the `path` written and its size in `bytes`.
- `hutch_fork_box` copies a box into a new one: its disk and, if it is running, its memory as they are now (`POST /v1/boxes/{id}/fork`), with `branch`, `vcpus`, `mem_mib`, `egress`, `domains`, `ttl`, `worker`, `profile`, `credentials` and `idempotency_key` as the fork route takes them.
- `hutch_update_box` (`box`, `ttl`, `keep_awake`) is `PATCH /v1/boxes/{id}`.
- `hutch_save_snapshot` (`box`, `name`, `idempotency_key`), `hutch_list_snapshots` (`box`, `environment`) and `hutch_remove_snapshot` (`name`) are the [`/v1/snapshots`](#snapshots) routes.
- `hutch_wait` blocks until a box or one of its threads reaches a state: `idle` (the default: the thread, or every agent thread, has stopped working), `finished` (its task ended, after the verify loop settled, since a message was last sent to it; each such thread carries `finished` with `verify` and `attempts`, and a wait that starts after the event still sees it, including after a `hutchd` restart), `exited`, `asleep` or `awake`. It returns the box and its threads with `met`, or `timed_out` after `timeout_seconds` (default 300, at most 3600). Over stdio, `hutch mcp` handles requests concurrently, so a wait doesn't hold up other calls, and `notifications/cancelled` ends one.

- The rest are named for their routes:
  - `hutch_update_environment` (`PATCH /v1/environments/{id}`) and `hutch_remove_environment` change and delete an environment.
  - `hutch_environment_secrets` (`operation`: `list`, `set`, `delete`) works with its secret files. No tool returns a secret's contents.
  - `hutch_recipe_files` (`list`, `delete`) lists and deletes recipe files.
  - `hutch_template` (`box`, `build`, `publish`, `doctor`) starts the template box, builds, publishes and checks a template.
  - `hutch_resize_box` and `hutch_move_box` resize and move a box.
  - `hutch_box_network` reads a box's network limits, or changes the ones passed.
  - `hutch_desktop` [uses a box's desktop](#use-a-desktop): `tool` and `arguments` are the driver's, and the pictures come as MCP images. With `screenshot` it returns the whole screen instead, `max_size` pixels at most.
  - `hutch_box_ports` gives a box's status with its listening ports, or with `port` a preview link, or with `desktop` a link that opens its desktop. With `add_desktop` it adds one to a box without, and returns the operation.
  - `hutch_terminal` (`list`, `start`, `send`, `resume`, `rename`, `close`) works with a box's terminals.
  - `hutch_git` does the `git/*` routes and `pr`: `status`, `diff`, `log`, `show`, `branches`, `stashes`, `stash-show`, `worktrees`, `pr` (the pull request now), `open-pr`, `worktree-add`, `worktree-remove`, and each `git/{op}` (`commit`, `push`, `pull`, `stash` and the rest). `repo` and `worktree` pick the checkout.
  - `hutch_add_repo` (`box`, `repo`, `path`, `ref`, `add_to_environment`) clones a repository into a running box.
  - `hutch_cancel_operation` cancels an operation, or with `give_up` one still waiting for room.

Over its default local/SSH connection, `hutch mcp` also serves two tools itself, since they work on the checkout where it runs: `hutch_move_to_box` is `hutch cloud` (the checkout's work and newest agent session into a new box) and `hutch_bring_back` is `hutch local` (a box's branch and sessions into the checkout; the box sleeps). Both take a `dir`, defaulting to where `hutch mcp` runs. `hutchd`'s own `/mcp` endpoint and `hutch mcp --url` don't have them.

- **Zero-config local/SSH mode (default):** `hutch mcp` reuses your configured Hutch machine over SSH/Unix RPC.
- **HTTP API mode:** set `HUTCH_API_URL` and `HUTCH_API_TOKEN` (or pass `--url` / `--token`).
- **Streamable HTTP mode:** `hutch mcp --http 127.0.0.1:7422`, whose clients send `Authorization: Bearer <token>` with the token it prints (or `HUTCH_MCP_TOKEN`); browsers are refused. Or point MCP clients directly at `hutchd`'s `POST http://<host>:7420/mcp` with `Authorization: Bearer ht_...`.

### Routes without a tool

Every other `/v1` route on boxes, environments, snapshots, templates and operations has a tool. These are left out on purpose, and a test fails when a route is added without one or a line here.

| Route | Why it has no tool |
| --- | --- |
| `GET /v1/boxes/{id}/attach`, `GET /v1/boxes/{id}/serial` | Interactive terminals over a WebSocket. `hutch_terminal` and `hutch_exec` drive a box. |
| `GET /v1/boxes/{id}/console` | The VM's serial log, for a person debugging a guest that won't answer. |
| `/v1/boxes/{id}/ports/{port}`, `/v1/boxes/{id}/ports/{port}/{rest...}` | A proxy for a browser. `hutch_box_ports` gives the link, and `hutch_exec` reaches the port inside the box. |
| `POST /v1/boxes/{id}/ports/{port}/shares`, `GET /v1/boxes/{id}/shares`, `DELETE /v1/boxes/{id}/shares/{share}` | Handing a port to outside people is your decision, not an agent's. |
| `PUT /v1/boxes/{id}/profile` | Which logins a box holds is your decision. |
| `GET /v1/environments/{id}/github` | GitHub accounts are yours to manage; a refused account names one that works. |
| `PUT /v1/environments/{id}/secrets` | It replaces every secret file, including ones an agent can't read. `hutch_environment_secrets` sets and deletes them one at a time. |
| `GET /v1/boxes/{id}/workspace/list`, `GET /v1/boxes/{id}/workspace/file`, `GET /v1/boxes/{id}/workspace/stat`, `GET /v1/boxes/{id}/workspace/download`, `PUT /v1/boxes/{id}/workspace/file`, `DELETE /v1/boxes/{id}/workspace/file`, `POST /v1/boxes/{id}/workspace/mkdir`, `POST /v1/boxes/{id}/workspace/rename` | The console's file browser. `hutch_read_file`, `hutch_write_file` and `hutch_exec` do the same. |
| `GET /v1/boxes/{id}/git/blob`, `GET /v1/boxes/{id}/git/text`, `GET /v1/boxes/{id}/git/compare`, `GET /v1/boxes/{id}/git/blame`, `GET /v1/boxes/{id}/git/pr-draft`, `POST /v1/boxes/{id}/git/apply` | The console's diff viewer and pull request form. `hutch_git` and `hutch_exec` cover them. |

