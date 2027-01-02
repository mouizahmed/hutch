---
title: "Security model"
description: "What Hutch protects, what it trusts, and the limits to know about."
---

Hutch is early software and has not completed independent security review. Use a machine and development accounts whose access you intend to give the workloads you run. Report vulnerabilities through the [security policy](https://github.com/mouizahmed/hutch/blob/main/SECURITY.md).

## Boundaries

The Linux machine and `hutchd` are trusted. Access to its SSH account, the API socket's group, root, or its master key permits controlling boxes and their credentials. The SSH API is an administrative interface, not a multi-user authorization boundary.

Any other process on the lead can reach the API over HTTP, but needs a token or a console session. That holds with `api.tailscale_allow` set too: a request from the lead's own machine is never signed in as its Tailscale owner.

Revoking a key, signing out, expiry and no longer being in `api.tailscale_allow` also end what that caller has open: terminals, the serial console, event and log streams, forwarded ports through `/v1`, and calls that wait, including a run or command that lasts only as long as its request. A revoke or an allowlist change does this at once; expiry and changes made in Tailscale within about 35 seconds. If hutchd can't check for 30 seconds, because Tailscale or its database doesn't answer, it ends them too. Work already started goes on (detached runs, commands and operations), and so do phones signed up for notifications, webhooks and share links, which belong to the machine: remove those yourself.

Firecracker boxes use KVM and a jailer. Machines without KVM use gVisor, which has a different isolation boundary and does not support every VM workload. Root inside a box controls that box; it should not provide access to the machine or another box. Terminals within one box intentionally share its files and processes.

Because root in a box can replace anything in it, the machine limits what it takes from one: a command whose output hutchd holds in memory (such as `POST /v1/boxes/{id}/exec`) fails past 64 MiB; the console log keeps its last 1 MiB once it passes 32 MiB; a box holds at most 512 connections to its keys proxy; and status text loses its control characters. `hutch local` brings back only agent session files of the box's checkout.

Outbound public internet access is enabled. Private networks are blocked apart from explicitly granted `network.allow` targets. The keys proxy refuses machine addresses, loopback, metadata/link-local addresses, Azure's platform address `168.63.129.16`, and the box slot networks even when named as allowed targets. With `network.egress = "allowlist"`, direct outbound traffic is dropped and the HTTPS proxy allows only `network.domains`, granted login hosts, and `network.allow`; `deny` allows only the last two. A connection to an allowed domain must be [TLS for that domain, or SSH](networking.md#what-a-box-can-reach). "Granted login hosts" are those of the logins granted to that box; a box created with `credentials: []` has none. Open egress, the default, allows exfiltration of data the box can read. Tightening a running box's policy applies to connections it already has open, in both directions: what the new policy doesn't allow is no longer sent or received.

A limited policy says which hosts a box connects to, not where data ends up. These limits remain:

- Connections to allowed domains aren't decrypted. A service that hosts many sites, such as a CDN, and picks one by the `Host` header inside TLS or by Encrypted Client Hello can still serve a site you didn't allow. SSH is recognised by its opening line only.
- An allowed domain includes its subdomains, and whoever runs its DNS sees the names a box asks for. Other names aren't looked up.
- A `network.allow` target takes any protocol, and whatever else answers at that address and port.
- A granted login's host stays reachable in every mode, and a box can use it with another account's credentials that it brought itself.

With `deny`, no `network.allow` and `credentials: []`, none of these apply.

The machine exposes SSH. Forwarding a box service uses a listener on your own computer and that SSH connection. [Share links](networking.md#share-a-port) open one box port to anyone who has the link. [Previews](networking.md#preview-addresses) and share links give each box port an address of its own, so one box's page can't read another's. Cookies ignore ports, so Hutch drops the headers by which a box app could set them, clear them or keep its host on HTTPS, and a cookie a box page sets itself can't sign you out of the console. Signing out of the console also forgets the commands you ran in boxes from it.

## Credentials

For supported current templates, provider credentials and GitHub logins are replaced with placeholders. A host-side HTTPS proxy exchanges them for real credentials only toward provider and sign-in hosts and according to that box's credential grants. A box can still use the granted account through that proxy while it runs. A box is granted only its environment's [GitHub account](agents.md#github-accounts), or without an environment the one you chose for it, else the main one, so another account's placeholder does nothing in it. This limits credential extraction; it does not limit what the provider lets the account do. The proxy swaps placeholders only in auth headers, filters known credential values and the auth headers it sent from decoded HTTP responses and trailers, refreshes logins only at each adapter's declared token URL, and never writes real logins into a box, including boxes from templates older than the proxy. Response filtering cannot recognize arbitrary transformations of a secret by a provider; granted hosts remain trusted with the real credentials they receive.

The machine's proxy CA is trusted inside boxes. Traffic for credential hosts and opted-in identity hosts is decrypted on the machine; other HTTPS traffic is tunnelled. A client that ignores the proxy reaches an upstream service with placeholders that do not authenticate. Certificate-pinned clients may reject interception.

Important exceptions:

- Signing in happens on the machine: it exchanges the provider's code for tokens and keeps them, so real tokens exist there and in its backups, never in a box.
- Old guest protocols and templates may retain real credentials. Rebuild templates and replace affected boxes; upgrading the daemon alone does not scrub old saves and backups.
- MCP OAuth sign-ins (`hutch mcp login`) keep access and refresh tokens on `hutchd`. The keys proxy injects `Authorization: Bearer` unconditionally for granted `mcp/<name>` boxes against the server's RFC 9728 resource URL (exact host only, whole-segment path boundaries), scrubs real tokens from responses, and refreshes tokens on the lead only. Under `network.egress = "deny"`, a granted `mcp/<name>` host remains reachable like any other granted login host.
- MCP key substitution depends on declared secret fields, recognized token values, known destination hosts, and HTTPS header use. Unsupported credentials (and MCP servers requiring DPoP or stdio logins) remain real in boxes.
- Environment secret uploads, such as development `.env` files, remain real in boxes and their backups. New boxes get the [current ones](templates.md#files-outside-git), but old values stay in earlier template versions, backups and whatever a build made from them: revoke a leaked key at its provider.

## Running untrusted code

A box made through `/v1` or token-authenticated MCP gets no logins by default when its token lacks `admin` or is limited to some boxes (`--boxes`). A token limited to some boxes can't name any when it makes or forks one, whatever its scopes, so it can't replace its box with one that holds more. For any other token to grant some, it needs `logins` and must explicitly list `credentials` (or `["*"]` for all); a nonempty list without that scope returns `403` naming `logins`. So does changing the GitHub account of a box without an environment, and anything else that would give a box a login: a thread or run with a custom `provider` the box isn't granted yet, and making, building or publishing an environment's template box, unless its `credentials` setting grants none. hutchd checks the scope again when it records the box's logins. Admin tokens, console sessions and the direct CLI give by default what the `credentials` setting allows, every login unless you or the environment narrow it (forks keep their source's), and `egress: "deny"` still lets it reach the hosts of the logins it is granted: code in it can call GitHub, Anthropic or OpenAI as the account. To run code you don't trust, create the box with `"credentials": []` as well as `"egress": "deny"` (the same fields on `POST /v1/run` and `hutch_run_once`). The box then has no logins, the proxy has nothing to exchange, and `deny` reaches no host. `examples/code-runner/` does this. Give `logins` only to services you trust with those accounts, and limit the token to the credential profiles they need (`hutch api token create --profiles`): hutchd checks the list against the profile the box really gets, again when it records the box's logins, so changing an environment's or the default profile doesn't widen it. A token whose last profile is deleted can use none, and a new profile with the same name isn't on its list. The list doesn't limit what the token does in a box that already has logins: use `--boxes` or `--env` for that. A fork can't be granted a login its source lacks. Non-admin omission on a fork requests none; if its source had logins, the fork fails with `403` rather than inheriting them.

A token limited to some boxes gets only those boxes' events, besides the machines', and sees the names of an environment's secret files only when one of them is in that environment.

Forks cannot reduce the credential grants of their source box: raw credentials may still be inherited in its files or process memory. Build and publish a template with the intended grants first. This is deliberately conservative even for a box believed to hold only placeholders; the current metadata does not establish that all real credentials are absent.

Credential grants and a host restriction are not authorization for arbitrary downstream operations. Review the permissions of each account. The optional signed box identity also names the caller; the receiving service must authorize it and validate all token claims.

### Isolated environments

For third-party code you'll work in repeatedly, make its [environment isolated](templates.md#isolated-environments) instead of repeating those flags. Its boxes and template builds get no logins, GitHub account, credential profile or synced user config and MCP servers, and egress is `deny` unless the recipe's `hutch.toml` or an `admin` request for the box says otherwise. Read that file before you build: it can open the network. Otherwise a build is online only for its image, whose Dockerfile steps reach the internet but not your private network and hold none of your files, and for Hutch's own setup of the box, before its secret files are written or any of the recipe's scripts run. A box made from its template is never online for setup: Hutch [fetches its repositories outside it](networking.md#git-in-a-limited-box). Its code can read the secret files you add to it, so add none you wouldn't give that code. A box or template from before the environment was isolated may hold your files, so Hutch refuses to make boxes from it.

### The desktop

What's on a box's [desktop](templates.md#a-desktop) is untrusted input to an agent that uses it, [in the box](agents.md#the-desktop-server) or [from outside](api-and-mcp.md#use-a-desktop): a web page, a document or a program's window can hold text written to instruct the agent, as a file or a command's output can. The agent can also use whatever you signed in to there. Limit what it could do with that through the box's logins and network, as above.

## Box identity

A box can prove to your own services which box and environment a request comes from. For each exact HTTPS host you name, Hutch adds an `X-Hutch-Identity` header outside the box: a JWT signed by the machine, lasting five minutes.

```sh
hutch config set keys.identity_hosts service.example.com
hutch machine identity > hutch-identity.json
```

Give the output's issuer and public JWKS to your service. Verify EdDSA signatures and `kid`, pin the issuer, require an exact `aud` matching the service host, validate `exp`/`nbf`, and authorize the `sub` (box) and `environment` (the environment's `env_` ID) claims. Tokens have unique `jti` values; a service requiring stronger replay protection must enforce it itself.

The [independent Node verifier example](https://github.com/mouizahmed/hutch/blob/main/examples/identity/README.md) implements these checks with the standard library and an explicit authorization callback.

Hutch replaces a spoofed header, adds it only for exact configured hosts over HTTPS on port 443, and preserves the service's normal `Authorization`. No extra public machine port is opened. The signing key derives separately from the machine master key and is never written into boxes. Removing a host stops new tokens; already issued tokens remain valid until expiry. Identity proves which box made a request, not that its code or intent is trustworthy.

## Storage and updates

Local disks, saved memory, and the trusted machine can contain source code and secrets. The command lines the CLI runs in boxes are sealed with the machine's key in the lead's database. Bucket chunks and manifests are encrypted under keys derived from the machine's master key: one per environment, and one per box outside an environment. A machine gets the keys of what it runs only. Boxes outside an environment made from the same default template also share that template's key, for the data they haven't changed since: the base image, the agents' CLIs and whatever your `user-setup.sh` and Claude plugin records put there, which every one of those boxes holds anyway. It has no logins, secret files or agent config, and nothing can wake it to add any. A machine that runs one of those boxes can read that template as it was built, and nothing of another box. Save the recovery passphrase independently; losing the machine without a bucket loses its boxes.

The installer verifies the release's checksums over HTTPS; setup verifies the machine bundle against the SHA-256 built into the CLI. Release workflows generate signed build attestations, which can be verified separately; the shell installer does not perform Sigstore verification. See [release preparation](releases.md).

Keep the machine's Linux kernel updated, and reboot into the update: gVisor runs on that kernel and Firecracker on its KVM, so every box depends on it. Hutch doesn't update it for you.

CI runs Go vulnerability checks and reviews changed dependencies. Each week it also checks the versions of Firecracker, gVisor, BuildKit, the guest kernel and the default image's main tools against published advisories and newer releases. These do not establish isolation correctness, replace runtime testing, or amount to a complete security audit. Current release gates include both backends, credential boundaries, recovery, and prolonged idle notification checks.
