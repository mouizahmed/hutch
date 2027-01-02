---
title: "Ports, SSH, and editors"
description: "Reach a box's ports and shell, open it in your editor, and limit what it can reach."
---

Boxes have no public address. You reach a box's services and shell through Hutch, over the same SSH connection the CLI uses, so nothing is exposed to the internet. This page covers forwarding ports, SSH and editors, and what boxes themselves can reach.

## Forward a port

For a dev server on port 3000 in a box:

```sh
hutch forward <box> 3000          # localhost:3000 on your computer
hutch forward <box> 3000:8080     # localhost:8080 instead
hutch forward <box>               # every port it listens on, as each one starts
```

Each forward is a listener on your computer's loopback, and lasts until you press Ctrl-C. If a local port is taken, that forward fails; give another with `<port>:<local port>`. With no ports, Hutch watches the box and forwards each new port at the same number, trying again when a local port frees up.

The Listening ports card on a box's page in the web console lists what the box listens on, with a preview link for each port, and a share link for someone else (see [Share a port](#share-a-port)).

Run `hutch preview <box> 3000` for a one-time link for your own browser. Open it within two minutes. If the preview listener is on the remote machine's loopback, run the SSH tunnel printed by the command before opening the link.

### Preview addresses

Each box port you preview has an address of its own, where its app is at `/`, as on your own computer. So a page from one box can't read another's, and several previews can be open side by side.

- **Through an SSH tunnel**, or on the lead itself (`localhost` or a loopback address), the address is `http://<port>.<box>.localhost:<preview port>`, on the preview listener (`api.preview_listen`), so there is one port to forward.
- **By a name or another address**, each box port previewed gets a port from `api.preview_ports` (`7500-7999` by default), on the preview listener's host and on the lead's [tailnet node](#reach-the-lead-over-your-tailnet). A firewall or reverse proxy has to let that range through. A proxy that ends TLS has to pass `Host` on and send `X-Forwarded-Proto: https`.

A preview keeps its port across a `hutchd` restart and a lead handover, so open tabs and bookmarks last, until the box is removed. If its port can't be listened on any more, the next preview link moves it to another and says so, and `hutch doctor` reports it. With no port free in the range, making a link fails.

Opening a link gives that browser a grant to that box port, for 12 hours. It ends sooner, closing what it holds open, when the box is removed, its inbound is locked, or the sign-in that made the link ends: the token or console session is revoked or expires, or `api.tailscale_allow` stops letting the caller in. A link made by the CLI stands by itself. Previews and shared links refuse requests whose `Origin` is another page's, and don't run service workers. The app gets `Host: localhost:<port>`, and a WebSocket from the preview's or link's own page gets an `Origin` that matches it, so an app that checks one against the other accepts it. The paths `/_hutch_preview`, `/_hutch_share` and `/_hutch_wake/` are Hutch's own on a preview.

Two ports of one box are two origins, and neither's page can call the other. For a page that calls an API on another port of its box, send the calls through the dev server's proxy (`server.proxy` in Vite), or use [`hutch forward`](#forward-a-port).

### Open a desktop

A box with [a desktop](templates.md#a-desktop) opens it from the **Desktop** button on its page in the console, or with a link for your own browser:

```sh
hutch desktop <box>
```

For a box without one, `--add` [installs it first](boxes.md#add-a-desktop). The link is a preview link, and works like one: open it within two minutes, for a grant of 12 hours. Opening it wakes the box. Browsers run a desktop's page only over HTTPS or on localhost, so the link is always at one of these:

- **The lead's [tailnet](#reach-the-lead-over-your-tailnet) name**, when the tailnet gives it an HTTPS certificate. `hutch desktop` prefers it, as it needs no tunnel, and the console offers it when you opened the console over plain HTTP.
- **An HTTPS reverse proxy**, for a console opened through one that passes [the preview ports](#preview-addresses) on. `hutch desktop` doesn't know of the proxy, so use the console's button.
- **`http://6080.<box>.localhost:<preview port>`**, through an SSH tunnel to a preview listener on the lead's loopback. `hutch desktop` prints the tunnel's command. Use Chrome, Edge or Firefox: whether Safari accepts such a name over HTTP depends on its version.

With none of them, making the link fails with the code `needs_https`. The quickest fix is `hutch machine tailnet up`, on a tailnet with MagicDNS and HTTPS certificates on.

You and the agents share the desktop's one pointer and keyboard. **To take over**, move the pointer, click or type: until 5 seconds after you last did, an agent's clicks and typing are refused, and it's told that someone is using the desktop. It can still look, and a call it had already begun goes on to its end. **To hand back**, stop. Watching with the page open doesn't hold an agent up.

While you watch, a blue arrow tagged **Agent** shows where an agent last clicked or hovered. It goes about 15 seconds after the agent's last action, or as soon as you take over. What an agent does without the pointer, such as typing, choosing from a menu or pressing some buttons, doesn't move it. It's on the desktop itself, so a [screenshot](api-and-mcp.md) of the whole screen has it too; an agent's own pictures of a window don't.

### Sleeping boxes

A forward to a named port keeps working while the box sleeps. The first connection wakes it, and waits up to `ports.wake_wait` (30 seconds) for it. An open connection keeps the box awake.

A preview wakes its box only when you ask. Opening a new preview link wakes it. After that, nothing the previewed app requests does, so a tab left open doesn't keep the box running: loading the page shows that the box is asleep, with a button to wake it, and other requests get `409` with the code `box_asleep`.

After a warm wake, the service is still running. After a cold boot, it starts again only if it's in the recipe's [`services`](templates.md#the-recipe); a dev server you started by hand needs starting again, and your client may need to retry while it comes up.

## Share a port

To let someone else open what a box serves, such as a reviewer looking at a running app, give them a share link:

```sh
hutch share <box> 3000                 # a link that works for 24 hours
hutch share <box> 3000 --expires 7d    # up to 30d
hutch share ls <box>                   # the box's live links: port, created, expires, last used
hutch share rm <box> <share>           # revoke one
```

In the console, it's the Share button beside each port in the Listening ports card, with the box's live links and a Revoke button for each listed under it. Over the API, it's `POST /v1/boxes/{id}/ports/{port}/shares`, `GET /v1/boxes/{id}/shares` and `DELETE /v1/boxes/{id}/shares/{share}`. MCP has no share tool: handing a port to outside people is your decision, not an agent's.

Like a [preview](#preview-addresses), each shared port has an address of its own, with its app at `/`. It's on a port of the lead from `api.preview_ports`, which `hutch share`, `hutch share ls` and the console name. It stays the same for as long as the share lasts, through a `hutchd` restart and a lead handover. If something else has that port, the link doesn't open until it's free: `hutch share ls`, the console and `hutch doctor` say so. A request through a link wakes the box if it sleeps, as a forward to a named port does.

Whoever opens the link has to be able to reach that port. Making it reachable from outside your network is up to you. Point a tunnel or proxy at it, one for each app you share, and add the public name to `api.hosts`. Then put the tunnel's address in the link, keeping `/_hutch_share?key=…`. For an app on the lead's port 7501:

- **Tailscale Funnel:** run `tailscale funnel --bg --https=443 7501` on the lead. Funnel serves only ports 443, 8443 and 10000 of one name, so at most three apps at once. It needs the machine's own Tailscale: the [embedded node](#reach-the-lead-over-your-tailnet) doesn't do Funnel.
- **Cloudflare Tunnel:** give each app a hostname of its own, with the service `http://localhost:7501`.
- **Your own proxy:** give each app a name or a port of its own. It has to pass `Host` and WebSockets on, and send `X-Forwarded-Proto: https` if it ends TLS.

If `api.preview_listen` is on one address that isn't loopback, use that address as the target. A link opened through a tunnel to the wrong port says which one to use.

How a share is kept safe:

- **One box port, nothing else.** Opening the link gives that browser a grant: an `HttpOnly` cookie for that box port. It opens that port and no other, on no other box. The address serves no `/v1` and no console, and neither accepts the grant or the link's key as a session or token.
- **Secrets are shown once and kept hashed.** The link's key is returned only when the share is created. The lead's database keeps a SHA-256 hash of it, and of each grant, never the secrets themselves.
- **Revoking is immediate.** `hutch share rm`, or the link expiring, refuses the link and every grant it made, and closes the WebSockets they hold open. Removing the box removes its shares.
- **Shares survive restarts.** They're in the lead's database, so they last through a `hutchd` restart and a lead handover.
- **Boxes shared to one browser stay apart.** Each shared port is an origin of its own, so a page can't read another's, or what it keeps in `localStorage`. Cookies that pages set themselves ignore ports: shares on one host name can see each other's, and a name for each keeps them apart.
- **Locked boxes can't be shared.** While a box's inbound is `locked`, a share can't be made, and existing links and grants are refused until it's set back to `proxy`.
- **The box can't reach the visitor's cookies.** Hutch sends the box no cookies and drops any cookie the box tries to set.
- **Bounded.** A share lasts at most 30 days, and one link keeps at most its newest 100 browser grants.

Anyone holding the link can open the port, so share it as you would a password. Shares have no per-person identity; that waits for multi-user support.

## Reach the lead over your tailnet

A lead behind home NAT or CGNAT can join your tailnet itself, without `tailscaled` installed: `hutchd` runs an embedded Tailscale node. The console, `/v1` and box previews are then reachable from any device on the tailnet, your phone included. They are also still served on `api.listen`.

```sh
hutch machine tailnet up                   # prints a link to approve the node in your browser
hutch machine tailnet up --auth-key -      # or join with an auth key, read from stdin
hutch machine tailnet up --control-url https://headscale.example.com   # Headscale (checked with 0.29)
hutch machine tailnet                      # its state, MagicDNS name, addresses and console URL
hutch web                                  # a sign-in link, including one on the tailnet
```

The **Tailscale** tab of the console's Machines page does the same for admins: connect by approval link or auth key, see the state and the URL to open on a phone, and disconnect.

- **Name.** The node joins as `hutch-<machine>`. The console is at `http://hutch-<machine>.<tailnet>.ts.net:7420/` (the port of `api.listen`, 7420 when it isn't set). Previews and share links have ports of their own (see [Preview addresses](#preview-addresses)). The node's MagicDNS name and short name pass the host check without adding them to `api.hosts`.
- **HTTPS.** If your tailnet has MagicDNS and HTTPS certificates on (Tailscale admin console, DNS page), the node also serves the console and `/v1` at `https://hutch-<machine>.<tailnet>.ts.net/`, on port 443, with a certificate the tailnet issues. `hutch machine tailnet`, `hutch web` and the Tailscale panel then show that URL. Phones need it to install the console and get [push notifications](console.md#notifications-on-your-phone). The HTTP port keeps working. Preview ports answer HTTP and HTTPS alike, so a console opened over HTTPS gets HTTPS previews. Without certificates, as on most Headscale servers, the node serves HTTP only, and starts HTTPS within a minute of them being turned on. The certificate's name is published in the public Certificate Transparency logs.
- **Still signed in.** Reaching the node doesn't sign you in. The console needs a `hutch web` code or a token, and the Origin and CSRF checks for cookie requests stay on. Your tailnet's ACLs decide which devices reach the node at all. To have Tailscale sign you in, and refuse everyone else on the tailnet even with a token, list your login or tags in `api.tailscale_allow`: see [Sign in with Tailscale](console.md#sign-in-with-tailscale).
- **Secrets.** The auth key and the node's own keys are kept sealed in the lead's database. No API, CLI or log prints them. `hutchd` sends no logs to Tailscale.
- **Handover.** The node's state moves with the database in `hutch machine lead` (and `--from-backup`), so the new lead comes up as the same node under the same name and address.
- **Off.** `hutch machine tailnet down` logs the node out, so it leaves the tailnet, closes its listeners, and deletes its state and key. A disconnect requested over the tailnet itself is answered first, since it cuts that connection.
- **Doctor.** `hutch doctor` reports the node's state under `machine / tailnet`, with the approval link when it's waiting for one.

The CLI keeps reaching machines over SSH. Tailscale Funnel (public exposure) isn't supported.

## SSH

```sh
hutch ssh-config
```

This adds one entry to `~/.ssh/config` for every box, now and later:

```text
Host *.hutch
  User dev
  ProxyCommand "/path/to/hutch" ssh-proxy %h
  ...
```

Then `ssh <box>.hutch` opens a shell in the box as `dev`, waking it if it sleeps; `scp` and `rsync` work the same way. Connections go through Hutch to the box, authenticated with Hutch's own key, so you don't manage keys or host keys for boxes. `--print` shows the entry without writing it.

## Editors

Editors that connect over SSH use the same entry: in VS Code's or Cursor's Remote-SSH or Zed's remote projects, connect to `<box>.hutch` and open `/workspace`. The editor's server runs inside the box, on its CPU and memory; the box downloads it on the first connection (VS Code's is about 570 MB, in `~/.vscode-server`). An open editor keeps the box awake. Once you close it, the box sleeps about one idle timeout later, even though VS Code's and Cursor's servers stay running inside it; opening the editor again wakes the box.

Checked against a box: VS Code 1.150 with Remote-SSH 0.128, Cursor 3.33 with its Remote SSH 1.1, and Zed 1.32 each open `/workspace`, keep the box awake while connected, and let it sleep about one idle timeout after closing (2 minutes 21 seconds with a 2-minute timeout). A bare `ssh -N <box>.hutch` held open past the timeout does the same, so a connection with no traffic keeps the box awake.

## What a box can reach

- **The internet:** outbound connections to public addresses are open, so agents can install packages and call APIs. A box can also send out anything it can read.
- **Private networks:** blocked, including the machine itself, other boxes, and cloud metadata addresses (Azure's `168.63.129.16` too), except `host:port` targets you allow with `network.allow`. An environment can ask for targets in its `hutch.toml`, which you grant; see [grants](configuration.md#grants).
- **Inbound:** nothing, except through forwards, SSH, previews and share links. The machine refuses connections into a box from other machines and other boxes. Inside the box, they arrive from its gateway, `169.254.0.21`, so their answers come back even when the box sends everything else through a VPN.

Hutch reaches a box's ports through TCP port 1024 in the box, which is Hutch's own: don't run a service there, and let it in if you run a firewall in the box.

To restrict outbound traffic to a list of domains, set `network.egress = "allowlist"` and list them in `network.domains`: direct outbound traffic is dropped, and the HTTPS proxy allows only those domains, the hosts of granted logins, and `network.allow`. `network.egress = "deny"` allows only granted login hosts and `network.allow`. A template build is the one time such a box is online: see [the network during a build](templates.md#the-network-during-a-build).

Under `allowlist`, a connection to one of `network.domains` carries only TLS that asks for the same name, or SSH; the proxy closes it otherwise, and `hutchd`'s log says why. Plain HTTP, other protocols and TLS without a server name need a `network.allow` entry for the `host:port`. Both modes drop direct TCP, UDP (DNS and QUIC included) and ICMP, and boxes have no IPv6 route. The [security model](security.md) lists what these rules don't stop.

Run `hutch network <box>` to see an existing box's policy, or change it as you would in the box's Network tab in the console. For example, `hutch network <box> --egress allowlist --domains example.com,github.com --inbound locked` allows those outbound domains and turns off inbound port access. The command prints the applied policy and whether it takes effect live or on wake or reconnect.

### Git in a limited box

A box made from the template starts on origin's latest commits, so Hutch fetches its repositories while setting it up. A box whose network reaches the repository's host (an allowlist that names it, or a granted login for it, such as your GitHub account) fetches them itself. For any other box, the lead fetches into its own copy and hands the box only the commits it lacks, so neither the box nor the programs restored with the template's memory go online.

The lead uses no login for this: a private repository needs the box to have the environment's GitHub account, or the create fails with `repository_unreachable` and names the host. It fetches over HTTPS from public addresses only, redirects included; a repository on a private network is fetched by the box, so list its `host:port` in `network.allow`. A fetch that stalls is given up, and none starts while the lead's disk is below `machine.disk_reserve`. Git LFS files a new commit adds aren't fetched this way; allow their host if checkouts need them. Later `git fetch` and `git pull` run in the box, under its network.
